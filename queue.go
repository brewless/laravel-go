package brewless

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/queue"
	"go.laravel.com/queue/sqsqueue"
)

// A queue at Scaleway Queues whose jobs are signed, so the queue itself can
// call the worker.
//
// The package puts this driver in the place of the framework's own sqs
// connection, under the same name: the application changes nothing. Every
// job it puts on the queue is signed (see Envelope), inside the message the
// framework's driver writes. A worker that reads the queue itself
// (queue:work, /_ops/queue, the queue and tick tasks) reads it with the
// queue's own key; what it reads there needs no signature, since only who
// holds that key can put a message on the queue. That is how jobs of a
// release that did not sign yet still run.
//
// A job that is tried again goes back on its queue as a new message that
// counts its attempts, signed again: a delivery of the same signature runs
// once.

// MaxQueueDelay is the longest delay a queue at the provider takes on a
// message; a longer one is written in the message and hops.
const MaxQueueDelay = 900 * time.Second

// SignedSQS is the framework's sqs driver with every job signed.
type SignedSQS struct {
	inner *sqsqueue.Driver
	keys  []SigningKey
	// queue is the connection's default queue, for a push that names none.
	queue string
	// own are the queues of this application: a delivered job runs only
	// when it names one of them.
	own []string
}

// signer is the signing driver when the application signs its jobs.
var signer *SignedSQS

// SQSFromEnv is the queue Brewless gave, from the variables it gives:
// SQS_PREFIX, SQS_QUEUE, SQS_ENDPOINT, SQS_REGION (or AWS_DEFAULT_REGION),
// SQS_ACCESS_KEY_ID and SQS_SECRET_ACCESS_KEY. The framework reads the
// storage's AWS_* keys for its own sqs connection; the queue's are others.
func SQSFromEnv(lookup func(string) (string, bool), framework config.SQS) config.SQS {
	text := func(key string) string {
		value, _ := lookup(key)

		return strings.TrimSpace(value)
	}
	sqs := framework
	if endpoint := text("SQS_ENDPOINT"); endpoint != "" {
		sqs.Endpoint = endpoint
	}
	if region := text("SQS_REGION"); region != "" {
		sqs.Region = region
	}
	if key, secret := text("SQS_ACCESS_KEY_ID"), text("SQS_SECRET_ACCESS_KEY"); key != "" && secret != "" {
		sqs.Credentials = config.AWSCredentials{AccessKeyID: key, SecretAccessKey: secret}
	}
	// Large jobs are not kept in a cache: the delivery reads the message alone.
	sqs.Overflow, sqs.OverflowAlways = false, false

	return sqs
}

// signsJobsFor says whether the jobs of a connection are signed: an sqs
// connection that is not FIFO, with an application key, unless
// BREWLESS_SIGNED_JOBS=false.
func signsJobsFor(lookup func(string) (string, bool), connection config.QueueConnection, keys []SigningKey) bool {
	switch value, _ := lookup("BREWLESS_SIGNED_JOBS"); strings.ToLower(strings.TrimSpace(value)) {
	case "false", "0", "no", "off":
		return false
	}

	return connection.Driver == "sqs" && len(keys) > 0 &&
		!strings.HasSuffix(connection.Queue, ".fifo") && !strings.HasSuffix(connection.SQS.Suffix, ".fifo")
}

// NewSignedSQS returns the signing driver for a connection.
func NewSignedSQS(sqs config.SQS, defaultQueue string, keys []SigningKey, own []string, logger *slog.Logger) *SignedSQS {
	return &SignedSQS{
		inner: sqsqueue.New(sqs, sqsqueue.Options{Logger: logger}),
		keys:  keys,
		queue: defaultQueue,
		own:   own,
	}
}

// ownQueues are the default queue and those in BREWLESS_QUEUES.
func ownQueues(lookup func(string) (string, bool), defaultQueue string) []string {
	var own []string
	if defaultQueue != "" {
		own = append(own, defaultQueue)
	}
	listed, _ := lookup("BREWLESS_QUEUES")
	for name := range strings.SplitSeq(listed, ",") {
		if name = strings.TrimSpace(name); name != "" {
			own = append(own, name)
		}
	}

	return own
}

// Push implements queue.Driver: the job, signed, inside the framework's
// message.
func (d *SignedSQS) Push(ctx context.Context, name string, payload []byte, delay time.Duration) error {
	return d.send(ctx, Envelope{Payload: string(payload), Queue: d.queueOr(name)}, delay)
}

func (d *SignedSQS) queueOr(name string) string {
	if name == "" {
		return d.queue
	}

	return name
}

// send signs the envelope for now and puts it on its queue. A delay past
// what the queue takes is written in the envelope, under the signature: the
// delivery puts the job back for what is left when it arrives early. The
// framework's driver writes the same moment in its own message, which nobody
// signs, so a delivery never reads it.
func (d *SignedSQS) send(ctx context.Context, envelope Envelope, delay time.Duration) error {
	now := unixNow()
	envelope.AvailableAt = 0
	if delay > MaxQueueDelay {
		envelope.AvailableAt = now + int64(delay/time.Second)
	}
	envelope = envelope.Stamp(d.keys[0], now)

	return d.inner.Push(ctx, envelope.Queue, envelope.Write(), delay)
}

// PushBulk implements queue.BulkPusher, one message at a time: each is signed
// on its own.
func (d *SignedSQS) PushBulk(ctx context.Context, name string, payloads [][]byte) error {
	for _, payload := range payloads {
		if err := d.Push(ctx, name, payload, 0); err != nil {
			return err
		}
	}

	return nil
}

// Reserve implements queue.Driver: the next job, read with the queue's own
// key. A message of a release that did not sign is handed on whole.
func (d *SignedSQS) Reserve(ctx context.Context, queues []string) (queue.Reserved, error) {
	reserved, err := d.inner.Reserve(ctx, queues)
	if err != nil || reserved == nil {
		return reserved, err
	}
	envelope, ok := ReadEnvelope(reserved.Payload())
	if !ok {
		return reserved, nil
	}

	return &readJob{Reserved: reserved, driver: d, envelope: envelope}, nil
}

// Clear implements queue.Driver.
func (d *SignedSQS) Clear(ctx context.Context, name string) (int64, error) {
	return d.inner.Clear(ctx, name)
}

// Sizes implements queue.Sizer.
func (d *SignedSQS) Sizes(ctx context.Context, name string) (queue.Sizes, error) {
	return d.inner.Sizes(ctx, name)
}

// readJob is a signed job a worker read from the queue.
type readJob struct {
	queue.Reserved
	driver   *SignedSQS
	envelope Envelope
}

func (j *readJob) Payload() []byte { return []byte(j.envelope.Payload) }

func (j *readJob) Attempts() int { return j.envelope.Attempts + max(j.Reserved.Attempts(), 1) }

// Release puts the job back as a new message, signed again, and takes the
// old one off the queue.
func (j *readJob) Release(ctx context.Context, delay time.Duration) (bool, error) {
	again := j.envelope
	again.Attempts = j.Attempts()
	again.Queue = j.Queue()
	if err := j.driver.send(context.WithoutCancel(ctx), again, delay); err != nil {
		return false, err
	}

	return j.Reserved.Delete(ctx)
}

// deliveredJob is a job the provider's trigger delivered. The provider takes
// the message off the queue once the request answers, so nothing is deleted
// there.
type deliveredJob struct {
	driver   *SignedSQS
	envelope Envelope
}

func (j *deliveredJob) Queue() string   { return j.envelope.Queue }
func (j *deliveredJob) Payload() []byte { return []byte(j.envelope.Payload) }
func (j *deliveredJob) Attempts() int   { return j.envelope.Attempts + 1 }

func (j *deliveredJob) Renew(context.Context) (bool, error)  { return true, nil }
func (j *deliveredJob) Delete(context.Context) (bool, error) { return true, nil }

// Release puts the job back as a new message, signed again.
func (j *deliveredJob) Release(ctx context.Context, delay time.Duration) (bool, error) {
	again := j.envelope
	again.Attempts = j.Attempts()
	if err := j.driver.send(context.WithoutCancel(ctx), again, delay); err != nil {
		return false, err
	}

	return true, nil
}

// frameworkMessage is the message the framework's sqs driver writes around
// a payload. Its available_at is left unread: nobody signs it.
type frameworkMessage struct {
	Payload *string `json:"payload"`
	Cached  bool    `json:"cached"`
}

// readDelivery reads a message the trigger delivered: the framework's
// message with a signed envelope inside. ok is false when it is not one.
func readDelivery(body []byte) (envelope Envelope, ok bool) {
	var message frameworkMessage
	if json.Unmarshal(body, &message) != nil || message.Payload == nil || message.Cached {
		return Envelope{}, false
	}

	return ReadEnvelope([]byte(*message.Payload))
}

// registerSignedQueue puts the signing driver in the place of the sqs
// connection when the application signs its jobs.
func registerSignedQueue(cfg *config.Config, add func(string, queue.Connection)) {
	lookup := os.LookupEnv
	signer = nil

	name := cfg.Queue.Default
	connection, found := cfg.Queue.Connections[name]
	if !found || connection.Driver != "sqs" {
		return
	}
	keys := SigningKeys(cfg.App.Key, cfg.App.PreviousKeys, os.Getenv("BREWLESS_ENVIRONMENT"))
	if !signsJobsFor(lookup, connection, keys) {
		return
	}

	signer = NewSignedSQS(SQSFromEnv(lookup, connection.SQS), connection.Queue, keys, ownQueues(lookup, connection.Queue), slog.Default())
	add(name, queue.Connection{Driver: signer, Queue: connection.Queue})
}
