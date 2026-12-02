package brewless

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"time"
)

// A job this application queues on a queue Brewless gave is signed, so the
// queue itself may call the worker: the provider's trigger posts the message
// to the root of the container, carrying no secret of ours. What lets the job
// in is the signature; the signing key comes from the application key and
// the environment, so another application, another environment, or a key
// that was replaced cannot queue a job that runs here.
//
// The envelope and its signature are the ones of the Rust crate
// brewless-laravel, byte for byte; the key is derived as in the PHP package
// brewless/laravel. testdata/signatures.json holds the vectors all three
// check.
const (
	signaturePurpose = "brewless/queue-signature"
	// ClockSkew is how far ahead of this clock a signature may be, in seconds.
	ClockSkew = 60
	// MaxJobAge is how long a signature holds by default, in seconds
	// (BREWLESS_JOB_MAX_AGE).
	MaxJobAge = 3600
)

// Envelope is a signed job as it stands on the queue.
type Envelope struct {
	// Payload is the job as the framework wrote it.
	Payload string
	// Queue is the queue it was put on; empty when the message names none.
	Queue    string
	Attempts int
	// SignedAt is when it was signed, in Unix seconds; 0 when it is not.
	SignedAt    int64
	AvailableAt int64
	Signature   string
}

// ReadEnvelope reads a message. ok is false when it is no envelope: not a
// JSON object with a payload that is text.
func ReadEnvelope(body []byte) (envelope Envelope, ok bool) {
	var message map[string]json.RawMessage
	if json.Unmarshal(body, &message) != nil {
		return Envelope{}, false
	}
	if json.Unmarshal(message["payload"], &envelope.Payload) != nil {
		return Envelope{}, false
	}
	_ = json.Unmarshal(message["brewless_queue"], &envelope.Queue)
	_ = json.Unmarshal(message["brewless_signature"], &envelope.Signature)
	number := func(key string) int64 {
		var value uint64
		if json.Unmarshal(message[key], &value) != nil || value > 1<<53 {
			return 0
		}

		return int64(value)
	}
	envelope.Attempts = int(min(number("brewless_attempts"), 1<<31-1))
	envelope.SignedAt = number("brewless_signed_at")
	envelope.AvailableAt = number("available_at")

	return envelope, true
}

// Write is the message, as the crate writes it.
func (e Envelope) Write() []byte {
	message := map[string]any{"payload": e.Payload, "brewless_attempts": e.Attempts}
	if e.Queue != "" {
		message["brewless_queue"] = e.Queue
	}
	if e.AvailableAt > 0 {
		message["available_at"] = e.AvailableAt
	}
	if e.SignedAt > 0 {
		message["brewless_signed_at"] = e.SignedAt
	}
	if e.Signature != "" {
		message["brewless_signature"] = e.Signature
	}
	written, _ := json.Marshal(message)

	return written
}

// Stamp signs the envelope with key at moment.
func (e Envelope) Stamp(key SigningKey, moment int64) Envelope {
	e.SignedAt = moment
	e.Signature = key.sign(e.subject())

	return e
}

// Holds says whether the envelope was signed with one of keys.
func (e Envelope) Holds(keys []SigningKey) bool {
	if e.Signature == "" {
		return false
	}
	subject := e.subject()
	for _, key := range keys {
		if same(key.sign(subject), e.Signature) {
			return true
		}
	}

	return false
}

// IsFresh says whether it was signed no longer than maxAge seconds before
// moment, and not ahead of the clock.
func (e Envelope) IsFresh(moment, maxAge int64) bool {
	return e.SignedAt > 0 && e.SignedAt <= moment+ClockSkew && moment-e.SignedAt <= maxAge
}

func (e Envelope) subject() string {
	return "brewless-queue-v1\n" + e.Queue + "\n" + strconv.Itoa(e.Attempts) + "\n" +
		strconv.FormatInt(e.SignedAt, 10) + "\n" + strconv.FormatInt(e.AvailableAt, 10) + "\n" + e.Payload
}

// JobName is the job's name as the payload says it, or empty.
func (e Envelope) JobName() string {
	var job struct {
		DisplayName string `json:"display_name"`
		Job         string `json:"job"`
	}
	_ = json.Unmarshal([]byte(e.Payload), &job)
	if job.DisplayName != "" {
		return job.DisplayName
	}

	return strings.TrimPrefix(job.Job, "app/")
}

// JobID is the job's ID as the payload says it, or empty.
func (e Envelope) JobID() string {
	var job struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal([]byte(e.Payload), &job)
	var text string
	if json.Unmarshal(job.ID, &text) == nil {
		return text
	}

	return string(job.ID)
}

// SigningKey is a key jobs are signed with. It is never printed.
type SigningKey struct{ key string }

// String implements fmt.Stringer without the key.
func (SigningKey) String() string { return "SigningKey(set)" }

// DeriveSigningKey is the signing key of an application key, for an
// environment when one is named. ok is false without an application key.
func DeriveSigningKey(applicationKey, environment string) (key SigningKey, ok bool) {
	applicationKey = strings.TrimSpace(applicationKey)
	if applicationKey == "" {
		return SigningKey{}, false
	}
	purpose := signaturePurpose
	if environment = strings.TrimSpace(environment); environment != "" {
		purpose += "\nenvironment:" + environment
	}

	return SigningKey{key: hmacHex([]byte(applicationKey), []byte(purpose))}, true
}

func (k SigningKey) sign(subject string) string {
	return hmacHex([]byte(k.key), []byte(subject))
}

// SigningKeys are the keys a job may be signed with: the one of the current
// application key first, then those of the previous ones. None without an
// application key.
func SigningKeys(current string, previous []string, environment string) []SigningKey {
	first, ok := DeriveSigningKey(current, environment)
	if !ok {
		return nil
	}
	keys := []SigningKey{first}
	for _, key := range previous {
		if derived, ok := DeriveSigningKey(key, environment); ok {
			keys = append(keys, derived)
		}
	}

	return keys
}

// SigningKeysFromEnv reads APP_KEY, APP_PREVIOUS_KEYS (comma separated) and
// BREWLESS_ENVIRONMENT.
func SigningKeysFromEnv(lookup func(string) (string, bool)) []SigningKey {
	text := func(key string) string {
		value, _ := lookup(key)

		return value
	}
	var previous []string
	for key := range strings.SplitSeq(text("APP_PREVIOUS_KEYS"), ",") {
		if key = strings.TrimSpace(key); key != "" {
			previous = append(previous, key)
		}
	}

	return SigningKeys(text("APP_KEY"), previous, text("BREWLESS_ENVIRONMENT"))
}

// JobMaxAge is how long a signature holds, in seconds: BREWLESS_JOB_MAX_AGE,
// at least one.
func JobMaxAge() int64 {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("BREWLESS_JOB_MAX_AGE")), 10, 64); err == nil {
		return max(seconds, 1)
	}

	return MaxJobAge
}

// DeliveryKey is the cache key that marks a delivery of a signature.
func DeliveryKey(signature string) string {
	digest := sha256.Sum256([]byte(signature))

	return "brewless-delivery:" + hex.EncodeToString(digest[:])
}

func hmacHex(key, message []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(message)

	return hex.EncodeToString(mac.Sum(nil))
}

func unixNow() int64 {
	return time.Now().Unix()
}
