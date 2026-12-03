package brewless

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

// A job the provider's queue trigger delivered to the root of the container.
//
// The trigger posts the message as it stands on the queue and carries no
// secret of ours. What lets the job in is the signature the application put
// on it. Whatever happens to the job, the answer says it arrived: refused,
// the provider would deliver it again and again. Only a delivery another
// request is still handling is answered with a 409, and one whose mark could
// not be taken with a 503, so the provider tries it again later.
//
// A job runs only where it was queued: the queue it names has to be one of
// this application's own (SQS_QUEUE, BREWLESS_QUEUES).
//
// Each delivery runs once. Its mark is taken in the application's cache
// before the job runs (busy, for as long as a request may take) and becomes
// done afterwards, for as long as the signature is good. When the cache
// cannot be reached nothing says whether a delivery ran before, so it does
// not run: the answer is a 503 and the provider delivers it again.

// Judge says whether a delivered job runs, and why not when it does not.
func Judge(envelope Envelope, keys []SigningKey, own []string, moment, maxAge int64) (runs bool, reason string) {
	switch {
	case envelope.Signature == "":
		return false, "it carries no signature"
	case !envelope.Holds(keys):
		return false, "its signature does not hold"
	case !envelope.IsFresh(moment, maxAge):
		// Signed by this application, but too long ago or ahead of the clock: a message someone kept.
		return false, "it was signed too long ago"
	case !slices.Contains(own, envelope.Queue):
		return false, "it was put on a queue that is not this application's"
	}

	return true, ""
}

// receive answers a delivered job.
func receive(ctx context.Context, driver *SignedSQS, body []byte, envelope Envelope) *web.Response {
	dropped := answer(http.StatusOK, map[string]any{"ok": false, "dropped": true})

	if runs, reason := Judge(envelope, driver.keys, driver.own, unixNow(), JobMaxAge()); !runs {
		// Why, and nothing the message says itself: whoever sent it may have written anything in it.
		slog.WarnContext(ctx, "brewless: a queue message was dropped: "+reason, "bytes", len(body))

		return dropped
	}

	// From here on the signature holds: the job is one this application queued.
	key := DeliveryKey(envelope.Signature)
	taken, err := cache.Add(ctx, key, "busy", OpsTimeLimit+time.Minute)
	if err != nil {
		slog.WarnContext(ctx, "brewless: the cache could not be reached, so a queue message was not run: nothing says whether it ran before")

		return answer(http.StatusServiceUnavailable, map[string]any{"ok": false})
	}
	if !taken {
		if standing, _, _ := cache.Get[string](ctx, key); standing == "done" {
			slog.WarnContext(ctx, "brewless: a queue message that was handled already was dropped", "job", envelope.JobID())

			return dropped
		}

		return answer(http.StatusConflict, map[string]any{"ok": false})
	}

	// The job runs whatever the caller does now; the provider waits for the answer.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), OpsTimeLimit)
	defer cancel()
	started := time.Now()

	// A delay past what the queue takes, as the signature holds it: back on
	// the queue for what is left, signed again.
	var result map[string]any
	if wait := envelope.AvailableAt - unixNow(); wait > 0 {
		err = driver.send(ctx, envelope, time.Duration(wait)*time.Second)
		result = map[string]any{"ok": err == nil, "job": nullIfEmpty(envelope.JobName()), "state": "delayed"}
	} else {
		var processed queue.Processed
		processed, err = process(ctx, driver, envelope)
		result = map[string]any{"ok": err == nil, "job": nullIfEmpty(envelope.JobName()), "state": processed.Outcome.String()}
	}

	kept := time.Duration(JobMaxAge()+ClockSkew+60) * time.Second
	// When this fails its moment still runs out.
	_ = cache.Put(ctx, key, "done", kept)
	Beat(storageOf(ctx), HeartbeatQueue)

	if err != nil {
		report(ctx, err)

		// Answered all the same: the provider would deliver it again and again.
		return answer(http.StatusOK, map[string]any{"ok": false})
	}
	result["seconds"] = Seconds(time.Since(started))

	return answer(http.StatusOK, result)
}

// process runs the one job the way queue:work runs a job: its tries, its
// backoff and the failed jobs all apply.
func process(ctx context.Context, driver *SignedSQS, envelope Envelope) (queue.Processed, error) {
	jobs := queue.From(ctx)
	worker, err := jobs.Worker(jobs.DefaultConnection())
	if err != nil {
		return queue.Processed{}, err
	}

	return worker.Process(ctx, &deliveredJob{driver: driver, envelope: envelope})
}

// signsJobs says whether the application signs the jobs it queues, so a
// queue at the provider may deliver them one by one.
func signsJobs(context.Context) bool {
	return signer != nil
}
