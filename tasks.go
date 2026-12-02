package brewless

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"encoding/json"
	"go.laravel.com/config"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

// QueueSeconds is how long a worker started by Brewless may work, in
// seconds: the queue is looked at every minute.
const QueueSeconds = 45

// leftSeconds is how long the worker may take for what an earlier release
// left on the queue.
const leftSeconds = 10

// attempt answers what a task did, or that it failed without saying why: the
// error may quote the data it failed on, and is reported in full.
func attempt(ctx context.Context, result map[string]any, err error) *web.Response {
	if err != nil {
		report(ctx, err)

		return answer(http.StatusInternalServerError, map[string]any{"ok": false})
	}
	body := map[string]any{"ok": true}
	for key, value := range result {
		body[key] = value
	}

	return answer(http.StatusOK, body)
}

func storageOf(ctx context.Context) string {
	return config.From(ctx).App.StoragePath()
}

// runSchedule is one tick of the scheduler: what schedule:run does every
// minute on a server.
func runSchedule(ctx context.Context) (map[string]any, error) {
	started := time.Now()
	ran, err := RunCommand(ctx, "schedule:run")
	if err != nil {
		return nil, err
	}
	Beat(storageOf(ctx), HeartbeatSchedule)

	return map[string]any{"output": ran.Output, "seconds": Seconds(time.Since(started))}, nil
}

// workQueue works the queue until it is empty or the time is up: the named
// queues, the first first, or the application's default.
func workQueue(ctx context.Context, queues []string) (map[string]any, error) {
	started := time.Now()

	// The queue was looked at; that is the sign of life, whether or not there was work.
	Beat(storageOf(ctx), HeartbeatQueue)

	if !hasWork(ctx, queues) {
		return map[string]any{"output": "", "seconds": Seconds(time.Since(started))}, nil
	}

	ran, err := RunCommand(ctx, QueueWork(queues, QueueSeconds))
	if err != nil {
		return nil, err
	}

	return map[string]any{"output": ran.Output, "seconds": Seconds(time.Since(started))}, nil
}

// QueueWork is the worker's command line.
func QueueWork(queues []string, seconds int) string {
	command := "queue:work --stop-when-empty --max-time=" + strconv.Itoa(seconds)
	if len(queues) > 0 {
		command += " --queue=" + strings.Join(queues, ",")
	}

	return command
}

// defaultConnection is the queue connection jobs go to when they name none.
func defaultConnection(ctx context.Context) (string, config.QueueConnection) {
	settings := config.From(ctx).Queue
	connection := settings.Default

	return connection, settings.Connections[connection]
}

// hasWork says whether there is a job to run now. Only the database queue is
// asked: it answers from the table the worker would read anyway. With any
// other queue the worker is started and finds out.
func hasWork(ctx context.Context, queues []string) bool {
	connection, settings := defaultConnection(ctx)
	if settings.Driver != "database" {
		return true
	}
	if len(queues) == 0 {
		queues = []string{""}
	}
	for _, name := range queues {
		sizes, counted, err := queue.From(ctx).Sizes(ctx, connection, name)
		if err != nil || !counted || sizes.Pending > 0 {
			return true
		}
	}

	return false
}

// canCount says whether the default connection can be asked how many jobs it
// holds. A queue at Scaleway Queues cannot: it refuses the question, and
// every status would write that refusal to the log as an error. One at AWS
// itself answers it.
func canCount(settings config.QueueConnection) bool {
	switch settings.Driver {
	case "sync", "discard", "":
		return false
	case "sqs":
		if settings.SQS.Endpoint == "" {
			return true
		}
		parsed, err := url.Parse(settings.SQS.Endpoint)

		return err != nil || !strings.HasSuffix(strings.ToLower(parsed.Hostname()), ".scaleway.com")
	}

	return true
}

// jobsWaiting is how many jobs wait on the default queue: waiting, delayed
// and being worked. Zero when the queue cannot say.
func jobsWaiting(ctx context.Context) int64 {
	connection, settings := defaultConnection(ctx)
	if !canCount(settings) {
		return 0
	}
	sizes, counted, err := queue.From(ctx).Sizes(ctx, connection, "")
	if err != nil {
		report(ctx, err)

		return 0
	}
	if !counted {
		return 0
	}

	return sizes.Total()
}

// failedJobs are the jobs that failed for good, newest first. Which jobs, not
// why: an error can quote the data it failed on.
func failedJobs(ctx context.Context) []queue.FailedJob {
	store := queue.From(ctx).Failed()
	if store == nil {
		return nil
	}
	jobs, err := store.All(ctx)
	if err != nil {
		// No table for failed jobs is no failed job; anything else is said in the log.
		if !strings.Contains(strings.ToLower(err.Error()), "no such table") && !strings.Contains(err.Error(), "does not exist") {
			report(ctx, err)
		}

		return nil
	}

	return jobs
}

// failedJSON writes a failed job in the keys of the PHP package.
func failedJSON(job queue.FailedJob) map[string]any {
	var name any
	if label := strings.TrimPrefix(job.Name(), "app/"); label != "" {
		name = label
	}
	var failedAt any
	if !job.FailedAt.IsZero() {
		failedAt = job.FailedAt.UTC().Format("2006-01-02T15:04:05-07:00")
	}

	return map[string]any{"id": string(job.ID), "name": name, "queue": job.Queue, "failed_at": failedAt}
}

// retryFailed puts every failed job back on its queue.
func retryFailed(ctx context.Context) (map[string]any, error) {
	retried := 0
	for _, job := range failedJobs(ctx) {
		if err := queue.From(ctx).Retry(ctx, job); err != nil {
			return nil, fmt.Errorf("brewless: retrying job %s: %w", job.ID, err)
		}
		retried++
	}

	return map[string]any{"retried": retried}, nil
}

// ScheduledMoments are the moments the application's schedule has work, from
// what `schedule:list --json` printed: each task's cron expression, its time
// zone, and what it runs. ok is false when what was printed is not that list.
// The framework writes a console command as `app <command>`; the `app ` is
// dropped.
func ScheduledMoments(printed string) (moments []map[string]any, ok bool) {
	for line := range strings.Lines(printed) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[") {
			continue
		}
		var listed []map[string]any
		if json.Unmarshal([]byte(line), &listed) != nil {
			continue
		}
		moments = make([]map[string]any, 0, len(listed))
		for _, task := range listed {
			text := func(key string) string {
				value, _ := task[key].(string)

				return strings.TrimSpace(value)
			}
			if text("expression") == "" {
				return nil, false
			}
			name := text("description")
			if name == "" {
				name = strings.TrimPrefix(text("command"), "app ")
			}
			timezone := text("timezone")
			if timezone == "" {
				timezone = "UTC"
			}
			moments = append(moments, map[string]any{"expression": text("expression"), "timezone": timezone, "task": name})
		}

		return moments, true
	}

	return nil, false
}

// workedWhatWasLeft is set once a container that signs has worked what an
// earlier release left on the queue.
var workedWhatWasLeft atomic.Bool

// workWhatWasLeft works what waits on the queue, once per container: jobs a
// release that did not sign yet left there are not taken as jobs once the
// queue delivers them, because they carry no signature.
func workWhatWasLeft(ctx context.Context) {
	if workedWhatWasLeft.Swap(true) {
		return
	}
	if _, err := RunCommand(ctx, QueueWork(nil, leftSeconds)); err != nil {
		report(ctx, err)
	}
}

// triggerTask answers POST / with the secret in the body: a trigger of the
// provider posts its JSON arguments to the root of the container and cannot
// choose a path, so the task is named in the body.
func triggerTask(ctx context.Context, body map[string]any) *web.Response {
	queues, refused := queuesOf(body)
	if refused != nil {
		return refused
	}

	switch body["task"] {
	case "schedule":
		result, err := runSchedule(ctx)

		return attempt(ctx, result, err)
	case "queue":
		result, err := workQueue(ctx, queues)

		return attempt(ctx, result, err)
	case "tick":
		// The usual tick: plan first, then work what was planned.
		planned, err := runSchedule(ctx)
		if err != nil {
			return attempt(ctx, nil, err)
		}
		worked, err := workQueue(ctx, queues)

		return attempt(ctx, map[string]any{"schedule": planned, "queue": worked}, err)
	}

	return answer(http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "unknown task"})
}

// queuesOf are the queues to work, as the trigger names them (`queues`), the
// first first; nil when it names none and the application's default is
// meant. A 422 when what it sent is not a list of one to twenty names.
func queuesOf(body map[string]any) ([]string, *web.Response) {
	named, given := body["queues"]
	if !given || named == nil {
		return nil, nil
	}
	refused := answer(http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "Name the queues as a list of names."})

	items, isList := named.([]any)
	if !isList || len(items) < 1 || len(items) > 20 {
		return nil, refused
	}
	queues := make([]string, 0, len(items))
	for _, item := range items {
		name, isText := item.(string)
		if !isText || !IsQueueName(name) {
			return nil, refused
		}
		queues = append(queues, name)
	}

	return queues, nil
}

// IsQueueName says whether name is ^[A-Za-z0-9][A-Za-z0-9_.:-]{0,79}$.
func IsQueueName(name string) bool {
	if len(name) < 1 || len(name) > 80 || !isAlphanumeric(name[0]) {
		return false
	}
	for i := range len(name) {
		if !isAlphanumeric(name[i]) && !strings.ContainsRune("_.:-", rune(name[i])) {
			return false
		}
	}

	return true
}

func isAlphanumeric(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// signsJobs says whether the application signs the jobs it queues, so a
// queue at the provider may deliver them one by one.
func signsJobs(context.Context) bool {
	return false
}
