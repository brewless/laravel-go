package brewless

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/web"
)

// maxOpsBody is the most of a body an ops call is read for.
const maxOpsBody = 1 << 20

// fromOps marks a request that carried the ops secret and is passed on to
// the application: a route the package does not have.
type fromOps struct{}

// IsFromOps says whether a request carried the ops secret and was passed on.
func IsFromOps(r *web.Request) bool {
	return r.Context().Value(fromOps{}) != nil
}

// IsOpsPath says whether a path is /_ops or under it.
func IsOpsPath(path string) bool {
	return path == "/_ops" || strings.HasPrefix(path, "/_ops/")
}

// OpsRoutes is the global middleware that answers the calls of Brewless:
// the release commands, one command, and the status.
//
// It is a middleware and not routes of the application: it runs before the
// framework checks the host (Brewless calls the container on its own
// address, not on APP_URL), without a session, cookie or CSRF token, and
// outside a route's timeout. A request without the ops secret is passed on
// untouched, so it gets whatever the application answers there. Every
// answer is JSON with `ok`, in the shapes of the PHP package, and says
// `Cache-Control: no-store`.
type OpsRoutes struct {
	Config Config
}

// Handle implements web.Middleware.
func (m OpsRoutes) Handle(r *web.Request, next web.Next) *web.Response {
	if m.Config.OpsSecret == "" || !IsOpsPath(r.URL.Path) {
		return next(r)
	}

	given := r.Header.Get(OpsSecretHeader)
	var body map[string]any
	if r.Method == http.MethodPost && r.Body != nil {
		read, err := io.ReadAll(io.LimitReader(r.Body, maxOpsBody))
		if err != nil {
			return next(r)
		}
		r.Body = io.NopCloser(bytes.NewReader(read))
		_ = json.Unmarshal(read, &body)
		if given == "" {
			given, _ = body["secret"].(string)
		}
	}

	if !same(m.Config.OpsSecret, given) {
		return next(r)
	}

	switch path := strings.TrimRight(r.URL.Path, "/"); {
	case r.Method == http.MethodPost && path == "/_ops/migrate":
		return release(r.Context(), body)
	case r.Method == http.MethodPost && path == "/_ops/command":
		return command(r.Context(), body)
	case r.Method == http.MethodGet && path == "/_ops/status":
		return status(r.Context(), m.Config)
	}

	// A route the package does not have: the secret has done its job, the
	// application is told who asked and not shown the secret.
	r.Header.Del(OpsSecretHeader)

	return next(r.WithContext(context.WithValue(r.Context(), fromOps{}, true)))
}

// answer is an answer of the package itself: never kept by anything between
// Brewless and the container.
func answer(status int, body map[string]any) *web.Response {
	return web.JSON(body).WithStatus(status).WithHeader("Cache-Control", "no-store")
}

func failed(message string) *web.Response {
	return answer(http.StatusInternalServerError, map[string]any{"ok": false, "error": message})
}

// isLine says whether a command is one line, not empty and not too long.
func isLine(command string) bool {
	return strings.TrimSpace(command) != "" && len(command) <= 2000 && !strings.ContainsAny(command, "\r\n")
}

// release answers POST /_ops/migrate: the release commands. Brewless sends
// those of the project's brewless.yml as `commands`; without them the
// application's own migrations run (`migrate --force`).
func release(ctx context.Context, body map[string]any) *web.Response {
	started := time.Now()

	listed, named := body["commands"]
	if !named || listed == nil {
		ran, err := RunCommand(ctx, "migrate --force")
		switch {
		case err != nil:
			report(ctx, err)

			return failed(`Release command "migrate --force" failed.`)
		case ran.ExitCode != 0:
			return failed(`Release command "migrate --force" ended with exit code ` + strconv.Itoa(ran.ExitCode) + ".")
		}

		return answer(http.StatusOK, map[string]any{"ok": true, "migrate": ran.Output, "seconds": Seconds(time.Since(started))})
	}

	// A list of at most twenty commands, each one line. An empty list is a choice.
	items, isList := listed.([]any)
	lines := make([]string, 0, len(items))
	for _, item := range items {
		if line, isText := item.(string); isText && isLine(line) {
			lines = append(lines, line)
		}
	}
	if !isList || len(items) > 20 || len(lines) != len(items) {
		return answer(http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "Give the release commands as a list, one command per line."})
	}

	// One that never ends or throws data away is refused before any runs.
	for _, line := range lines {
		name, _ := Name(line)
		if NeverEnds(name) || Destroys(name) {
			return failed(`Release command "` + name + `" is refused: it never ends or throws data away.`)
		}
	}

	printed := map[string]any{}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		ran, err := RunCommand(ctx, line)
		if err != nil {
			// Named, not explained: the error may quote the data it failed on. It is reported in full.
			report(ctx, err)

			return failed(`Release command "` + line + `" failed.`)
		}
		printed[line] = ran.Output
		if ran.ExitCode != 0 {
			return failed(`Release command "` + line + `" ended with exit code ` + strconv.Itoa(ran.ExitCode) + ".")
		}
	}

	// PHP writes an empty list of commands as `[]`.
	var commands any = printed
	if len(printed) == 0 {
		commands = []any{}
	}

	return answer(http.StatusOK, map[string]any{"ok": true, "commands": commands, "seconds": Seconds(time.Since(started))})
}

// command answers POST /_ops/command: one console command. It never asks a
// question; one that never ends and one that throws data away are refused.
func command(ctx context.Context, body map[string]any) *web.Response {
	line, _ := body["command"].(string)
	if !isLine(line) {
		return answer(http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "Give one command on one line."})
	}

	started := time.Now()
	// Read the way the line is split when it runs, so a quote or a backslash hides no name.
	name, err := Name(line)
	if err != nil {
		return answer(http.StatusOK, doesNotSplit())
	}
	if NeverEnds(name) {
		return answer(http.StatusOK, map[string]any{"ok": true, "exit_code": 1, "output": "", "seconds": 0.0, "refused": true})
	}
	if Destroys(name) {
		return answer(http.StatusOK, map[string]any{
			"ok":        true,
			"exit_code": 1,
			"output":    `Command "` + name + `" throws data away and does not run over HTTP. Run it at the console, on purpose.`,
			"seconds":   0.0,
			"refused":   true,
		})
	}

	ran, err := RunCommand(ctx, line)
	switch {
	case errors.Is(err, ErrUnclosedQuote):
		return answer(http.StatusOK, doesNotSplit())
	case err != nil:
		report(ctx, err)

		return answer(http.StatusInternalServerError, map[string]any{"ok": false})
	}

	return answer(http.StatusOK, map[string]any{
		"ok":        true,
		"exit_code": ran.ExitCode,
		"output":    ran.Output,
		"seconds":   Seconds(time.Since(started)),
		"refused":   false,
	})
}

func doesNotSplit() map[string]any {
	return map[string]any{"ok": true, "exit_code": 1, "output": "The command has a quote that never closes.", "seconds": 0.0, "refused": false}
}

// status answers GET /_ops/status in the keys of the PHP package. In this
// version of the package nothing works the schedule or the queue yet
// (BL-453, BL-454): the heartbeats are null and no job is counted.
// `edge_secrets` says how many edge secrets the container holds, never which.
func status(ctx context.Context, config Config) *web.Response {
	var release any
	if config.Release != "" {
		release = config.Release
	}

	return answer(http.StatusOK, map[string]any{
		"ok":                 true,
		"release":            release,
		"schedule_heartbeat": nil,
		"queue_heartbeat":    nil,
		"jobs_waiting":       0,
		"jobs_failed":        0,
		"failed":             []any{},
		"signed_jobs":        false,
		"edge_secrets":       len(config.EdgeSecrets),
		"now":                Now(),
		"package":            Module,
		"package_version":    Version,
		"framework":          "laravel-go",
		"framework_version":  laravel.Version,
	})
}

// report writes an error to the application's log, not to the answer.
func report(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "brewless: an ops call failed", "error", err)
}
