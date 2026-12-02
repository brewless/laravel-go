package brewless

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

const (
	opsSecret  = "ops-secret"
	edgeSecret = "edge-secret"
	container  = "shop-abc.functions.fnc.fr-par.scw.cloud"
)

// application builds an application on Brewless with one public page that
// says what it believed about the request.
func application(t *testing.T, env map[string]string, open bool) *laravel.App {
	t.Helper()

	base := map[string]string{
		"APP_ENV":              "production",
		"APP_URL":              "https://shop.example.com",
		"APP_KEY":              "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"RELEASE":              "174",
		"BREWLESS_OPS_SECRET":  opsSecret,
		"BREWLESS_EDGE_SECRET": edgeSecret,
		"BREWLESS_DOMAINS":     "shop.example.com",
	}
	for key, value := range env {
		base[key] = value
	}
	for key, value := range base {
		t.Setenv(key, value)
	}

	brewless := New()
	app, err := laravel.New(laravel.Options{
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				route.Get("/hello", func(r *web.Request) *web.Response {
					self, err := urls.Route(r, "hello")
					if err != nil {
						return web.Fail(err)
					}

					return web.JSON(map[string]any{"host": r.Host, "ip": r.IP(), "secure": r.IsSecure(), "url": self, "edge": IsFromEdge(r)})
				}).Name("hello")
				route.Post("/", func(r *web.Request) *web.Response {
					read, _ := io.ReadAll(r.Body)

					return web.Text("the application read " + strconv.Itoa(len(read)) + " bytes")
				})
			},
			Health: "/up",
		},
		Packages: []laravel.Package{brewless},
	})
	if err != nil {
		t.Fatal(err)
	}
	if open {
		brewless.Open(app)
	}

	return app
}

func serve(app http.Handler, request *http.Request) *httptest.ResponseRecorder {
	if request.RemoteAddr == "192.0.2.1:1234" {
		// The provider's front end, in the container's network.
		request.RemoteAddr = "100.64.1.2:40000"
	}
	recorder := httptest.NewRecorder()
	app.ServeHTTP(recorder, request)

	return recorder
}

func decoded(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()

	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON (%d): %s", recorder.Code, recorder.Body.String())
	}

	return body
}

func TestARequestThroughTheEdgeFollowsTheEdge(t *testing.T) {
	app := application(t, nil, true)

	request := httptest.NewRequest(http.MethodGet, "http://"+container+"/hello", nil)
	request.Header.Set(EdgeSecretHeader, edgeSecret)
	request.Header.Set(EdgeHostHeader, "shop.example.com")
	request.Header.Set("X-Forwarded-For", "203.0.113.7, 198.51.100.20, 100.64.3.4")
	request.Header.Set("X-Forwarded-Proto", "https")
	got := serve(app, request)
	body := decoded(t, got)

	if got.Code != http.StatusOK || body["host"] != "shop.example.com" || body["ip"] != "203.0.113.7" || body["secure"] != true || body["edge"] != true {
		t.Fatalf("got %d %v", got.Code, body)
	}
	if body["url"] != "https://shop.example.com/hello" {
		t.Fatalf("a generated URL does not follow the edge: %v", body["url"])
	}
}

func TestWithoutTheApplicationTheEdgeHostStillHoldsButNotTheAddress(t *testing.T) {
	app := application(t, nil, false)

	request := httptest.NewRequest(http.MethodGet, "http://"+container+"/hello", nil)
	request.Header.Set(EdgeSecretHeader, edgeSecret)
	request.Header.Set(EdgeHostHeader, "shop.example.com")
	request.Header.Set("X-Forwarded-For", "203.0.113.7, 198.51.100.20")
	got := serve(app, request)

	if got.Code != http.StatusBadRequest {
		t.Fatalf("a host nobody could read again went through: %d %s", got.Code, got.Body.String())
	}
}

func TestAForwardedHostWithoutTheEdgeSecretIsRefused(t *testing.T) {
	app := application(t, nil, true)

	for _, secret := range []string{"", "wrong"} {
		request := httptest.NewRequest(http.MethodGet, "http://"+container+"/hello", nil)
		request.Header.Set(EdgeSecretHeader, secret)
		request.Header.Set("X-Forwarded-Host", "shop.example.com")
		got := serve(app, request)

		if got.Code != http.StatusBadRequest {
			t.Fatalf("secret %q: %d %s", secret, got.Code, got.Body.String())
		}
	}
}

func TestTheEdgeNamesOnlyTheApplicationsOwnDomains(t *testing.T) {
	app := application(t, nil, true)

	request := httptest.NewRequest(http.MethodGet, "http://"+container+"/hello", nil)
	request.Header.Set(EdgeSecretHeader, edgeSecret)
	request.Header.Set(EdgeHostHeader, "evil.example.org")
	got := serve(app, request)
	body := decoded(t, got)

	if body["host"] != container {
		t.Fatalf("a foreign host was believed: %v", body)
	}
}

func TestTheContainersOwnAddressAnswersWithoutTheEdge(t *testing.T) {
	app := application(t, nil, true)

	request := httptest.NewRequest(http.MethodGet, "http://"+container+"/hello", nil)
	request.Header.Set("X-Forwarded-For", "203.0.113.9")
	got := serve(app, request)
	body := decoded(t, got)

	if got.Code != http.StatusOK || body["host"] != container || body["ip"] != "203.0.113.9" || body["secure"] != true || body["edge"] != false {
		t.Fatalf("got %d %v", got.Code, body)
	}
}

func TestAnotherHostIsRefusedByTheFramework(t *testing.T) {
	app := application(t, nil, true)

	got := serve(app, httptest.NewRequest(http.MethodGet, "http://evil.example.org/hello", nil))

	if got.Code != http.StatusBadRequest {
		t.Fatalf("got %d", got.Code)
	}
}

func TestRequireEdgeAnswersVisitorsOnlyThroughTheEdge(t *testing.T) {
	app := application(t, map[string]string{"BREWLESS_REQUIRE_EDGE": "true"}, true)

	direct := serve(app, httptest.NewRequest(http.MethodGet, "http://"+container+"/hello", nil))
	health := serve(app, httptest.NewRequest(http.MethodGet, "http://"+container+"/up", nil))
	request := httptest.NewRequest(http.MethodGet, "http://"+container+"/hello", nil)
	request.Header.Set(EdgeSecretHeader, edgeSecret)
	request.Header.Set(EdgeHostHeader, "shop.example.com")
	edge := serve(app, request)

	if direct.Code != http.StatusMisdirectedRequest || health.Code != http.StatusOK || edge.Code != http.StatusOK {
		t.Fatalf("direct %d, health %d, edge %d", direct.Code, health.Code, edge.Code)
	}
}

func TestAPublicPageIsKeptAtTheEdgeAndAnIdentifiedOneIsNot(t *testing.T) {
	app := application(t, nil, true)

	plain := serve(app, httptest.NewRequest(http.MethodGet, "http://"+container+"/hello", nil))
	identified := httptest.NewRequest(http.MethodGet, "http://"+container+"/hello", nil)
	identified.Header.Set("X-Api-Key", "k")
	withKey := serve(app, identified)
	missing := serve(app, httptest.NewRequest(http.MethodGet, "http://"+container+"/nothing", nil))

	if got := plain.Header().Get("Cache-Control"); got != "public, max-age=0, s-maxage=3600" {
		t.Fatalf("plain: %q", got)
	}
	if got := withKey.Header().Get("Cache-Control"); got != NotKept {
		t.Fatalf("identified: %q", got)
	}
	if got := missing.Header().Get("Cache-Control"); missing.Code == http.StatusNotFound && got != "public, max-age=0, s-maxage=60" {
		t.Fatalf("404: %d %q", missing.Code, got)
	}
}

func TestTheOpsRoutesNeedTheSecret(t *testing.T) {
	app := application(t, nil, true)

	without := serve(app, httptest.NewRequest(http.MethodGet, "http://"+container+"/_ops/status", nil))
	wrong := httptest.NewRequest(http.MethodGet, "http://"+container+"/_ops/status", nil)
	wrong.Header.Set(OpsSecretHeader, "nope")
	refused := serve(app, wrong)

	if without.Code != http.StatusNotFound || refused.Code != http.StatusNotFound {
		t.Fatalf("without %d, wrong %d", without.Code, refused.Code)
	}
	if strings.Contains(refused.Body.String(), "release") {
		t.Fatalf("the status leaked: %s", refused.Body.String())
	}
}

func TestTheStatusHasTheKeysOfThePHPPackage(t *testing.T) {
	app := application(t, nil, true)

	request := httptest.NewRequest(http.MethodGet, "http://"+container+"/_ops/status", nil)
	request.Header.Set(OpsSecretHeader, opsSecret)
	got := serve(app, request)
	body := decoded(t, got)

	for _, key := range []string{"ok", "release", "schedule_heartbeat", "queue_heartbeat", "jobs_waiting", "jobs_failed", "failed", "signed_jobs", "edge_secrets", "now", "package", "package_version", "framework", "framework_version"} {
		if _, found := body[key]; !found {
			t.Errorf("no %q in %v", key, body)
		}
	}
	if got.Header().Get("Cache-Control") != "no-store" || body["release"] != "174" || body["framework"] != "laravel-go" || body["edge_secrets"] != 1.0 {
		t.Fatalf("got %v %v", got.Header(), body)
	}
}

func TestACommandThatNeverEndsOrDestroysIsRefused(t *testing.T) {
	app := application(t, nil, true)

	for command, expected := range map[string]bool{"queue:work": true, `"migrate:fresh"`: true, "": false, "serve --port=1": true} {
		request := httptest.NewRequest(http.MethodPost, "http://"+container+"/_ops/command", strings.NewReader(`{"command":`+mustJSON(command)+`}`))
		request.Header.Set(OpsSecretHeader, opsSecret)
		request.Header.Set("Content-Type", "application/json")
		got := serve(app, request)
		body := decoded(t, got)

		if expected && body["refused"] != true {
			t.Errorf("%q ran: %v", command, body)
		}
		if !expected && got.Code != http.StatusUnprocessableEntity {
			t.Errorf("%q: %d", command, got.Code)
		}
	}
}

func TestTheSecretMayComeInTheBody(t *testing.T) {
	app := application(t, nil, true)

	request := httptest.NewRequest(http.MethodPost, "http://"+container+"/_ops/migrate", strings.NewReader(`{"secret":"`+opsSecret+`","commands":["db:wipe"]}`))
	got := serve(app, request)
	body := decoded(t, got)

	if got.Code != http.StatusInternalServerError || !strings.Contains(body["error"].(string), "refused") {
		t.Fatalf("got %d %v", got.Code, body)
	}
}

func TestReleaseCommandsRunAsTheApplicationsOwnBinary(t *testing.T) {
	script := t.TempDir() + "/app"
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"ran $*\"\n[ \"$1\" = broken ] && exit 3\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	previous := executable
	executable = func() (string, error) { return script, nil }
	t.Cleanup(func() { executable = previous })

	app := application(t, nil, true)
	run := func(body string) (int, map[string]any) {
		request := httptest.NewRequest(http.MethodPost, "http://"+container+"/_ops/migrate", strings.NewReader(body))
		request.Header.Set(OpsSecretHeader, opsSecret)
		got := serve(app, request)

		return got.Code, decoded(t, got)
	}

	if code, body := run(`{}`); code != 200 || body["migrate"] != "ran migrate --force --no-interaction\n" {
		t.Fatalf("default: %d %v", code, body)
	}
	if code, body := run(`{"commands":["php artisan migrate --force","app:seed 'a b'"]}`); code != 200 || body["commands"].(map[string]any)["app:seed 'a b'"] != "ran app:seed a b --no-interaction\n" {
		t.Fatalf("listed: %d %v", code, body)
	}
	if code, body := run(`{"commands":[]}`); code != 200 || len(body["commands"].([]any)) != 0 {
		t.Fatalf("empty: %d %v", code, body)
	}
	if code, body := run(`{"commands":["broken"]}`); code != 500 || body["error"] != `Release command "broken" ended with exit code 3.` {
		t.Fatalf("failing: %d %v", code, body)
	}
	if code, _ := run(`{"commands":"migrate"}`); code != 422 {
		t.Fatalf("not a list: %d", code)
	}
}

func mustJSON(value string) string {
	encoded, _ := json.Marshal(value)

	return string(encoded)
}
