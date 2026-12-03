package brewless

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

var ran atomic.Int64

// Greet is a job that counts its runs.
type Greet struct{ Name string }

func (Greet) Handle(context.Context) error {
	ran.Add(1)

	return nil
}

// Flaky fails, and may be tried three times.
type Flaky struct{}

func (Flaky) JobOptions() queue.Options { return queue.Options{Tries: 3} }

func (Flaky) Handle(context.Context) error { return errors.New("not yet") }

// fakeSQS is a queue at the provider that keeps the messages it was sent.
type fakeSQS struct {
	mu     sync.Mutex
	sent   []string
	signed []string
}

func (f *fakeSQS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "SendMessage") {
		f.mu.Lock()
		f.sent = append(f.sent, in["MessageBody"].(string))
		f.signed = append(f.signed, r.Header.Get("Authorization"))
		f.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.0")
	_, _ = io.WriteString(w, `{"MessageId":"1"}`)
}

func (f *fakeSQS) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.sent...)
}

// signingApplication is an application on Brewless whose jobs go to a queue
// at the provider, which delivers them back.
func signingApplication(t *testing.T, environment string) (*laravel.App, *fakeSQS) {
	t.Helper()

	sqs := &fakeSQS{}
	server := httptest.NewServer(sqs)
	t.Cleanup(server.Close)

	for key, value := range map[string]string{
		"APP_ENV": "production", "APP_URL": "https://shop.example.com", "RELEASE": "174",
		"APP_KEY":               "base64:c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LXNlY3I=",
		"BREWLESS_OPS_SECRET":   opsSecret,
		"BREWLESS_EDGE_SECRET":  edgeSecret,
		"BREWLESS_ENVIRONMENT":  environment,
		"QUEUE_CONNECTION":      "sqs",
		"SQS_PREFIX":            server.URL + "/1234",
		"SQS_QUEUE":             "shop-queue",
		"SQS_ENDPOINT":          server.URL,
		"SQS_REGION":            "fr-par",
		"SQS_ACCESS_KEY_ID":     "SCW-QUEUE",
		"SQS_SECRET_ACCESS_KEY": "queue-secret",
		"AWS_ACCESS_KEY_ID":     "SCW-STORAGE",
		"AWS_SECRET_ACCESS_KEY": "storage-secret",
		"CACHE_STORE":           "memory",
	} {
		t.Setenv(key, value)
	}

	brewless := New()
	app, err := laravel.New(laravel.Options{
		Routes: laravel.Routes{Bare: func(route *routing.Router, _ *config.Config) {
			route.Post("/greet", func(r *web.Request) *web.Response {
				if _, err := queue.Dispatch(r.Context(), Greet{Name: "Ada"}); err != nil {
					return web.Fail(err)
				}

				return web.Text("queued")
			})
			route.Post("/flaky", func(r *web.Request) *web.Response {
				if _, err := queue.Dispatch(r.Context(), Flaky{}); err != nil {
					return web.Fail(err)
				}

				return web.Text("queued")
			})
		}},
		Jobs:     []any{Greet{}, Flaky{}},
		Packages: []laravel.Package{brewless},
	})
	if err != nil {
		t.Fatal(err)
	}
	brewless.Open(app)

	return app, sqs
}

func deliver(app http.Handler, message string) (int, map[string]any) {
	got := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "http://"+container+"/", strings.NewReader(message))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = "100.64.1.2:40000"
	app.ServeHTTP(got, request)

	var body map[string]any
	_ = json.Unmarshal(got.Body.Bytes(), &body)

	return got.Code, body
}

func queueJob(t *testing.T, app http.Handler, path string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://"+container+path, nil)
	request.RemoteAddr = "100.64.1.2:40000"
	got := httptest.NewRecorder()
	app.ServeHTTP(got, request)
	if got.Code != 200 {
		t.Fatalf("%d %s", got.Code, got.Body.String())
	}
}

func TestAJobOnTheProvidersQueueIsSignedDeliveredAndRunOnce(t *testing.T) {
	app, sqs := signingApplication(t, "production")
	queueJob(t, app, "/greet")

	sent := sqs.messages()
	if len(sent) != 1 || !strings.Contains(sent[0], "brewless_signature") || !strings.Contains(sent[0], "shop-queue") {
		t.Fatalf("sent %v", sent)
	}

	if !strings.Contains(sqs.signed[0], "Credential=SCW-QUEUE/") {
		t.Fatalf("not with the queue's own key: %s", sqs.signed[0])
	}

	before := ran.Load()
	code, body := deliver(app, sent[0])
	if code != 200 || body["ok"] != true || body["state"] != "succeeded" || ran.Load() != before+1 {
		t.Fatalf("delivered: %d %v", code, body)
	}

	code, body = deliver(app, sent[0])
	if code != 200 || body["dropped"] != true || ran.Load() != before+1 {
		t.Fatalf("delivered again: %d %v", code, body)
	}

	status := httptest.NewRequest(http.MethodGet, "http://"+container+"/_ops/status", nil)
	status.Header.Set(OpsSecretHeader, opsSecret)
	if decoded(t, serve(app, status))["signed_jobs"] != true {
		t.Fatal("the status does not say the jobs are signed")
	}
}

func TestAJobSignedForAnotherEnvironmentDoesNotRun(t *testing.T) {
	test, testQueue := signingApplication(t, "test")
	queueJob(t, test, "/greet")
	message := testQueue.messages()[0]

	production, _ := signingApplication(t, "production")
	before := ran.Load()
	code, body := deliver(production, message)

	if code != 200 || body["dropped"] != true || ran.Load() != before {
		t.Fatalf("%d %v", code, body)
	}
}

func TestAFailedAttemptGoesBackSignedAgainAndCountsItsAttempts(t *testing.T) {
	app, sqs := signingApplication(t, "production")
	queueJob(t, app, "/flaky")
	first := sqs.messages()[0]

	code, body := deliver(app, first)
	sent := sqs.messages()
	if code != 200 || body["state"] != "retrying" || len(sent) != 2 {
		t.Fatalf("%d %v %d", code, body, len(sent))
	}

	again, ok := readDelivery([]byte(sent[1]))
	original, _ := readDelivery([]byte(first))
	if !ok || again.Attempts != 1 || again.Signature == original.Signature || again.Payload != original.Payload {
		t.Fatalf("%+v", again)
	}
	if code, body := deliver(app, sent[1]); code != 200 || body["state"] != "retrying" {
		t.Fatalf("second: %d %v", code, body)
	}
	third, _ := readDelivery([]byte(sqs.messages()[2]))
	if third.Attempts != 2 {
		t.Fatalf("third %+v", third)
	}
}

func TestAPostWithoutASignatureIsNoJob(t *testing.T) {
	app, _ := signingApplication(t, "production")
	before := ran.Load()

	for _, message := range []string{`{"payload":"{\"payload\":\"{}\",\"brewless_queue\":\"shop-queue\"}"}`, `{"payload":"x"}`, `hello`} {
		code, body := deliver(app, message)
		if ran.Load() != before || (body["ok"] == true) {
			t.Errorf("%s: %d %v", message, code, body)
		}
	}
}

func TestAnUnsignedDelayDoesNotHoldAJobBack(t *testing.T) {
	app, sqs := signingApplication(t, "production")
	before := ran.Load()
	queueJob(t, app, "/greet")

	var message map[string]any
	_ = json.Unmarshal([]byte(sqs.messages()[0]), &message)
	message["available_at"] = unixNow() + 86400
	changed, _ := json.Marshal(message)

	code, body := deliver(app, string(changed))
	if code != 200 || body["state"] == "delayed" || ran.Load() != before+1 || len(sqs.messages()) != 1 {
		t.Fatalf("%d %v", code, body)
	}
}

func TestASignedDelayGoesBackForWhatIsLeft(t *testing.T) {
	app, sqs := signingApplication(t, "production")
	before := ran.Load()

	if err := signer.send(context.Background(), Envelope{Payload: `{"job":"later"}`, Queue: "shop-queue"}, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	queued, ok := readDelivery([]byte(sqs.messages()[0]))
	if !ok || queued.AvailableAt < unixNow()+7000 {
		t.Fatalf("%+v", queued)
	}

	code, body := deliver(app, sqs.messages()[0])
	if code != 200 || body["state"] != "delayed" || ran.Load() != before || len(sqs.messages()) != 2 {
		t.Fatalf("%d %v", code, body)
	}
	again, held := readDelivery([]byte(sqs.messages()[1]))
	if !held || again.AvailableAt != queued.AvailableAt || again.Payload != queued.Payload {
		t.Fatalf("%+v", again)
	}
}
