package brewless

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
)

// fakeApplication stands in for the application's binary: it writes down
// every command it was given, and lists one scheduled task.
func fakeApplication(t *testing.T) (log string) {
	t.Helper()

	directory := t.TempDir()
	log = directory + "/commands"
	script := directory + "/app"
	body := "#!/bin/sh\necho \"$*\" >> " + log + "\n" +
		"case \"$1\" in\n" +
		"  schedule:list) echo '[{\"expression\":\"0 * * * *\",\"command\":\"app inspire\",\"description\":null,\"timezone\":\"UTC\"},{\"expression\":\"*/5 * * * *\",\"command\":\"app prune\",\"description\":\"Prune\",\"timezone\":\"Europe/Amsterdam\"}]' ;;\n" +
		"  schedule:run) echo 'Running inspire' ;;\n" +
		"  queue:work) echo 'worked' ;;\n" +
		"esac\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	previous := executable
	executable = func() (string, error) { return script, nil }
	t.Cleanup(func() { executable = previous })

	return log
}

func commandsIn(t *testing.T, log string) string {
	t.Helper()
	read, _ := os.ReadFile(log)

	return string(read)
}

func opsCall(app http.Handler, method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://"+container+path, strings.NewReader(body))
	request.Header.Set(OpsSecretHeader, opsSecret)

	return serve(app, request)
}

func TestATickOfTheSchedulerIsWrittenDownAndShownInTheStatus(t *testing.T) {
	log := fakeApplication(t)
	base := t.TempDir()
	if err := os.Mkdir(base+"/storage", 0o755); err != nil {
		t.Fatal(err)
	}
	app := application(t, map[string]string{"APP_BASE_PATH": base}, true)

	before := decoded(t, opsCall(app, http.MethodGet, "/_ops/status", ""))
	ran := opsCall(app, http.MethodPost, "/_ops/schedule", "")
	after := decoded(t, opsCall(app, http.MethodGet, "/_ops/status", ""))

	if body := decoded(t, ran); ran.Code != 200 || body["output"] != "Running inspire\n" {
		t.Fatalf("%d %v", ran.Code, body)
	}
	if !strings.Contains(commandsIn(t, log), "schedule:run --no-interaction") {
		t.Fatalf("ran %q", commandsIn(t, log))
	}
	if before["schedule_heartbeat"] != nil || !isMoment(after["schedule_heartbeat"].(string)) || after["queue_heartbeat"] != nil {
		t.Fatalf("before %v, after %v", before["schedule_heartbeat"], after)
	}
	if _, err := os.Stat(base + "/storage/framework/brewless-heartbeat-schedule"); err != nil {
		t.Fatalf("not in storage: %v", err)
	}
	moments := after["schedule"].([]any)
	if len(moments) != 2 || moments[0].(map[string]any)["task"] != "inspire" || moments[1].(map[string]any)["task"] != "Prune" || moments[1].(map[string]any)["timezone"] != "Europe/Amsterdam" {
		t.Fatalf("moments %v", moments)
	}
}

func TestATriggerOfTheProviderNamesItsTaskInTheBody(t *testing.T) {
	log := fakeApplication(t)
	app := application(t, nil, true)
	trigger := func(body string) (int, map[string]any) {
		got := serve(app, httptest.NewRequest(http.MethodPost, "http://"+container+"/", strings.NewReader(body)))

		return got.Code, decoded(t, got)
	}

	code, body := trigger(`{"secret":"` + opsSecret + `","task":"tick","queues":["high","default"]}`)
	if code != 200 || body["schedule"].(map[string]any)["output"] != "Running inspire\n" || body["queue"].(map[string]any)["output"] != "worked\n" {
		t.Fatalf("tick: %d %v", code, body)
	}
	if ran := commandsIn(t, log); !strings.Contains(ran, "queue:work --stop-when-empty --max-time=45 --queue=high,default --no-interaction") {
		t.Fatalf("ran %q", ran)
	}
	for _, refused := range []string{`"task":"nope"`, `"task":"queue","queues":"default"`, `"task":"queue","queues":[]`, `"task":"queue","queues":["-x"]`} {
		if code, _ := trigger(`{"secret":"` + opsSecret + `",` + refused + `}`); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d", refused, code)
		}
	}
}

func TestAPostToTheRootWithoutTheSecretIsTheApplicationsOwn(t *testing.T) {
	fakeApplication(t)
	app := application(t, nil, true)
	big := `{"task":"tick","padding":"` + strings.Repeat("x", maxOpsBody) + `"}`

	for _, body := range []string{`{"task":"tick","secret":"nope"}`, big} {
		got := serve(app, httptest.NewRequest(http.MethodPost, "http://"+container+"/", strings.NewReader(body)))
		if got.Body.String() != "the application read "+strconv.Itoa(len(body))+" bytes" {
			t.Errorf("%d %.80s", got.Code, got.Body.String())
		}
	}
}

func TestQueueNames(t *testing.T) {
	for name, expected := range map[string]bool{"default": true, "mail.high:1": true, "a-b_c": true, "": false, "-x": false, "a b": false, strings.Repeat("a", 81): false, "é": false} {
		if IsQueueName(name) != expected {
			t.Errorf("%q", name)
		}
	}
}
