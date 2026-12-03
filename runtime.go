package brewless

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// OutputLimit is where what a command printed is cut off, as the PHP package
// does: characters, with `...` behind.
const OutputLimit = 100_000

// keptBytes is how much of what a command prints is kept while it runs: no
// more than can be reported (four bytes a character at most).
const keptBytes = OutputLimit*4 + 4

// OpsTimeLimit is how long an ops request may take.
const OpsTimeLimit = 900 * time.Second

// NeverEnding are the commands that never end by themselves, so they never
// run over HTTP. An empty name is one too: the binary without a command
// serves HTTP.
var NeverEnding = []string{"", "tinker", "serve", "queue:work", "queue:listen", "schedule:work", "pail", "reverb:start", "horizon", "octane:start", "dev"}

// Destructive are the commands that throw data away, so they never run over
// HTTP.
var Destructive = []string{"db:wipe", "migrate:fresh", "migrate:refresh", "migrate:reset", "migrate:rollback"}

// ErrUnclosedQuote is a quote that never closes, or a backslash with
// nothing behind it.
var ErrUnclosedQuote = errors.New("brewless: the command has a quote that never closes")

// Ran is a command that ran: how it ended and what it printed, standard
// output and standard error in the order they were written.
type Ran struct {
	ExitCode int
	Output   string
}

// WithoutArtisan drops a leading `php artisan` or `artisan`: Brewless sends
// commands the way a Laravel PHP project writes them.
func WithoutArtisan(command string) string {
	command = strings.TrimSpace(command)
	for _, prefix := range []string{"php artisan", "./artisan", "artisan"} {
		if rest, found := strings.CutPrefix(command, prefix); found && (rest == "" || unicode.IsSpace([]rune(rest)[0])) {
			return strings.TrimLeftFunc(rest, unicode.IsSpace)
		}
	}

	return command
}

// Split splits a command line into arguments the way a shell would,
// without being one: single quotes keep everything, double quotes keep
// everything but `\"`, `\\`, `\$` and "\`", a backslash outside quotes keeps
// the next character. Nothing is expanded.
func Split(command string) ([]string, error) {
	var arguments []string
	var current strings.Builder
	started := false
	runes := []rune(command)

	for i := 0; i < len(runes); i++ {
		switch character := runes[i]; {
		case character == '\'':
			started = true
			for i++; ; i++ {
				if i >= len(runes) {
					return nil, ErrUnclosedQuote
				}
				if runes[i] == '\'' {
					break
				}
				current.WriteRune(runes[i])
			}
		case character == '"':
			started = true
			for i++; ; i++ {
				if i >= len(runes) {
					return nil, ErrUnclosedQuote
				}
				if runes[i] == '"' {
					break
				}
				if runes[i] == '\\' {
					i++
					if i >= len(runes) {
						return nil, ErrUnclosedQuote
					}
					if !strings.ContainsRune("\"\\$`", runes[i]) {
						current.WriteRune('\\')
					}
				}
				current.WriteRune(runes[i])
			}
		case character == '\\':
			started = true
			i++
			if i >= len(runes) {
				return nil, ErrUnclosedQuote
			}
			current.WriteRune(runes[i])
		case unicode.IsSpace(character):
			if started {
				arguments = append(arguments, current.String())
				current.Reset()
				started = false
			}
		default:
			started = true
			current.WriteRune(character)
		}
	}
	if started {
		arguments = append(arguments, current.String())
	}

	return arguments, nil
}

// GlobalOptions are the options every command of Laravel for Go takes,
// which may stand before the command's name.
var GlobalOptions = []string{"q", "quiet", "v", "vv", "vvv", "verbose", "n", "no-interaction", "h", "help"}

// Name is the name of a command as the console reads it: the first argument
// that is not an option, read past the options every command takes only.
// Help asked for first is help. Empty when the line names none, or when an
// option of another kind comes first: the binary then serves HTTP.
func Name(command string) (string, error) {
	arguments, err := Split(WithoutArtisan(command))
	if err != nil {
		return "", err
	}
	for _, argument := range arguments {
		if argument == "-h" || argument == "-help" || argument == "--help" {
			return "help", nil
		}
		if !strings.HasPrefix(argument, "-") {
			return argument, nil
		}
		option, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(argument, "-"), "-"), "=")
		if !contains(GlobalOptions, option) {
			return "", nil
		}
	}

	return "", nil
}

// NeverEnds says whether a command never ends by itself.
func NeverEnds(name string) bool {
	return contains(NeverEnding, name)
}

// Destroys says whether a command throws data away.
func Destroys(name string) bool {
	return contains(Destructive, name)
}

// Arguments are what the application's binary gets for a command. It never
// asks a question.
func Arguments(command string) ([]string, error) {
	arguments, err := Split(WithoutArtisan(command))
	if err != nil {
		return nil, err
	}
	if !contains(arguments, "--no-interaction") && !contains(arguments, "-n") {
		arguments = append(arguments, "--no-interaction")
	}

	return arguments, nil
}

// executable is the application's own binary; a test sets another.
var executable = os.Executable

// RunCommand runs one console command of the application, as a process of its own
// binary without a shell, and waits for it.
func RunCommand(ctx context.Context, command string) (Ran, error) {
	arguments, err := Arguments(command)
	if err != nil {
		return Ran{}, err
	}
	binary, err := executable()
	if err != nil {
		return Ran{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, OpsTimeLimit)
	defer cancel()

	printed := &capped{}
	process := exec.CommandContext(ctx, binary, arguments...)
	process.Stdout = printed
	process.Stderr = printed
	process.Stdin = nil

	err = process.Run()
	exit := 0
	var ended *exec.ExitError
	switch {
	case errors.As(err, &ended):
		// Ended by a signal: there is no code, and it did not end well.
		exit = ended.ExitCode()
	case err != nil:
		return Ran{}, err
	}
	if ctx.Err() != nil {
		return Ran{}, ctx.Err()
	}

	return Ran{ExitCode: exit, Output: Limit(printed.String())}, nil
}

// Limit cuts what was printed off at OutputLimit characters, with `...`
// behind it, as Laravel's Str::limit does.
func Limit(output string) string {
	if utf8.RuneCountInString(output) <= OutputLimit {
		return output
	}

	return strings.TrimRightFunc(string([]rune(output)[:OutputLimit]), unicode.IsSpace) + "..."
}

// Seconds are seconds with two decimals, as the PHP package reports them.
func Seconds(elapsed time.Duration) float64 {
	return math.Round(elapsed.Seconds()*100) / 100
}

// Now is this moment as ISO 8601 in UTC: 2026-12-01T20:15:00+00:00.
func Now() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05-07:00")
}

// capped keeps what a command prints up to keptBytes, from both streams.
type capped struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if room := keptBytes - c.buffer.Len(); room > 0 {
		c.buffer.Write(p[:min(len(p), room)])
	}

	return len(p), nil
}

func (c *capped) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return strings.ToValidUTF8(c.buffer.String(), "�")
}
