package brewless

import (
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestSplitReadsQuotesAsAShellDoes(t *testing.T) {
	cases := map[string][]string{
		`migrate --force`:          {"migrate", "--force"},
		`app:x 'a b' "c \"d\" \e"`: {"app:x", "a b", `c "d" \e`},
		`a\ b`:                     {"a b"},
		`''`:                       {""},
	}
	for line, expected := range cases {
		if got, err := Split(line); err != nil || !slices.Equal(got, expected) {
			t.Errorf("%s: %q %v", line, got, err)
		}
	}
	for _, broken := range []string{`'open`, `"open`, `end\`} {
		if _, err := Split(broken); err == nil {
			t.Errorf("%s split", broken)
		}
	}
}

func TestTheNameIsReadAsItRuns(t *testing.T) {
	for line, expected := range map[string]string{
		"php artisan migrate:fresh": "migrate:fresh",
		`-v "migrate:fresh"`:        "migrate:fresh",
		`mi"grate:fre"sh`:           "migrate:fresh",
		"artisanal":                 "artisanal",
		"--help":                    "help",
		"--force inspire":           "",
		"-- inspire":                "",
		"--quiet -n inspire":        "inspire",
		"-v=2 migrate:fresh":        "migrate:fresh",
	} {
		if got, _ := Name(line); got != expected {
			t.Errorf("%s: %q", line, got)
		}
	}
}

func TestOutputIsCutOffAsStrLimitDoes(t *testing.T) {
	long := strings.Repeat("é", OutputLimit) + "  tail"
	if got := Limit(long); got != strings.Repeat("é", OutputLimit)+"..." {
		t.Fatalf("%d", len(got))
	}
	if Limit("short") != "short" {
		t.Fatal("short")
	}
}

func TestTheVisitorStandsHopsFromTheEnd(t *testing.T) {
	for chain, expected := range map[string]string{
		"203.0.113.7, 198.51.100.20, 100.64.0.1": "203.0.113.7",
		"6.6.6.6, 203.0.113.7, 198.51.100.20":    "203.0.113.7",
		"198.51.100.20":                          "",
		"":                                       "",
	} {
		address, known := VisitorAddress(chain, 2)
		if (expected == "" && known) || (expected != "" && address.String() != expected) {
			t.Errorf("%s: %v %v", chain, address, known)
		}
	}
}

func TestTheContainerAddressIsRecognised(t *testing.T) {
	for host, expected := range map[string]bool{
		"shop-abc.functions.fnc.fr-par.scw.cloud":      true,
		"shop-abc.functions.fnc.fr-par.scw.cloud:443":  true,
		"a.b.functions.fnc.fr-par.scw.cloud":           false,
		"shop.functions.fnc.frpar.scw.cloud":           false,
		"shop.functions.fnc.fr-par.scw.cloud.evil.com": false,
	} {
		if IsContainerAddress(host) != expected {
			t.Errorf("%s", host)
		}
	}
}

func TestTheEdgeHostIsOneOfTheDomains(t *testing.T) {
	domains := []string{"example.com"}
	for named, expected := range map[string]string{
		"example.com":      "example.com",
		"WWW.Example.com":  "www.example.com",
		"badexample.com":   "",
		"example.com.evil": "",
		"exa mple.com":     "",
		"example.com:443":  "",
	} {
		if got := EdgeHost(named, domains); got != expected {
			t.Errorf("%s: %q", named, got)
		}
	}
}

func TestTheConfigurationIsReadAsThePHPPackageReadsIt(t *testing.T) {
	env := map[string]string{
		"BREWLESS_EDGE_SECRET":          "a",
		"BREWLESS_EDGE_SECRET_PREVIOUS": "a",
		"BREWLESS_EDGE_CACHE":           "5m",
		"BREWLESS_EDGE_HOPS":            "-1",
		"BREWLESS_REQUIRE_EDGE":         "yes",
	}
	config := ConfigFromEnv(func(key string) (string, bool) { value, set := env[key]; return value, set }, "https://Proef.example.test:8443/x")

	if len(config.EdgeSecrets) != 1 || config.EdgeCache != 5 || config.EdgeHops != 0 || !config.RequiresEdge() || !slices.Equal(config.Domains, []string{"proef.example.test"}) || !config.OnBrewless() {
		t.Fatalf("%+v", config)
	}
	if !config.IsPreview("shop-x.brewless.dev") || config.IsPreview("brewless.dev") {
		t.Fatal("preview")
	}
	if hosts := TrustedHosts(config, "https://proef.example.test"); !slices.Contains(hosts, "*.functions.fnc.fr-par.scw.cloud") || !slices.Contains(hosts, "*.proef.example.test") {
		t.Fatalf("%v", hosts)
	}
}

func TestOnlyAnAnswerForEverybodyIsKept(t *testing.T) {
	header := http.Header{"Vary": {"Accept-Encoding"}}
	if !SameForEverybody(200, header, false) || SameForEverybody(200, header, true) || SameForEverybody(500, header, false) {
		t.Fatal("status or cookie")
	}
	if SameForEverybody(200, http.Header{"Vary": {"Cookie"}}, false) || SameForEverybody(200, http.Header{"Cache-Control": {"private"}}, false) {
		t.Fatal("vary or own cache-control")
	}
	if Identifies("x-brewless-edge") || !Identifies("x-auth-token") || !Identifies("x-inertia") {
		t.Fatal("identifies")
	}
}

func TestOnlyAQueryStringTheEdgeKeepsApartIsKept(t *testing.T) {
	vary := []string{"repository", "page"}
	ignore := []string{"ref", "utm_*"}
	cases := []struct {
		query        string
		vary, ignore []string
		kept         bool
	}{
		{"", vary, ignore, true},
		{"q=x", nil, nil, true},
		{"ref=directory&page=2", nil, nil, true},
		{"repository=laravel&page=2", vary, nil, true},
		{"q=x", vary, nil, false},
		{"repository=laravel&q=x", vary, nil, false},
		{"Page=2", vary, nil, false},
		{"page=1&page=2", vary, nil, false},
		{"page%5B%5D=1", vary, nil, false},
		{"page=2", []string{}, nil, false},
		{"ref=directory", nil, ignore, false},
		{"utm_source=mail", nil, ignore, false},
		{"REF=x", nil, ignore, false},
		{"ref=directory&page=2", nil, ignore, true},
		{"referrer=x", nil, ignore, true},
	}
	for _, c := range cases {
		if got := QueryKeptApart(c.query, c.vary, c.ignore); got != c.kept {
			t.Errorf("%q (vary %v, ignore %v): kept %v", c.query, c.vary, c.ignore, got)
		}
	}
}

func TestTheQueryListsAreReadAsBrewlessGivesThem(t *testing.T) {
	config := ConfigFromEnv(func(key string) (string, bool) {
		value, set := map[string]string{"BREWLESS_EDGE_VARY_QUERY": "-", "BREWLESS_EDGE_IGNORE_QUERY": "ref, utm_*"}[key]

		return value, set
	}, "")
	if config.EdgeVaryQuery == nil || len(config.EdgeVaryQuery) != 0 || !slices.Equal(config.EdgeIgnoreQuery, []string{"ref", "utm_*"}) {
		t.Fatalf("vary %#v, ignore %#v", config.EdgeVaryQuery, config.EdgeIgnoreQuery)
	}
	if unset := ConfigFromEnv(func(string) (string, bool) { return "", false }, ""); unset.EdgeVaryQuery != nil {
		t.Fatalf("unset vary: %#v", unset.EdgeVaryQuery)
	}
}

func TestVersionIsTheNewestInTheChangelog(t *testing.T) {
	changelog, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}

	newest := regexp.MustCompile(`(?m)^## (\d+\.\d+\.\d+) `).FindSubmatch(changelog)
	if newest == nil || string(newest[1]) != Version {
		t.Fatalf("Version is %s, the changelog's newest version is %s", Version, newest)
	}
}

func TestTheEdgeTokenOfAPrivateOriginIsTakenOffAndThePageMayBeKept(t *testing.T) {
	header := http.Header{}
	header.Set(OriginTokenHeader, "X-Auth-Token")
	header.Set("X-Auth-Token", "scaleway-secret-key")

	DropOriginToken(header, true)

	if header.Get("X-Auth-Token") != "" || header.Get(OriginTokenHeader) != "" {
		t.Fatalf("the token reached the application: %v", header)
	}
	if !Anonymous(http.MethodGet, "/", header) {
		t.Fatal("a page through a private origin is not kept at the edge")
	}
}

func TestOnlyTheEdgeNamesItsTokenHeader(t *testing.T) {
	cases := map[string]struct {
		edge  bool
		named string
	}{
		"without the secret": {false, "X-Auth-Token"},
		"no marker":          {true, ""},
		"a header it needs":  {true, "Cdn-Host"},
		"a forwarded header": {true, "X-Forwarded-For"},
		"not a header name":  {true, "not a header: name"},
	}
	for name, c := range cases {
		header := http.Header{}
		header.Set("X-Auth-Token", "a visitor's own")
		header.Set("Cdn-Host", "shop.example")
		header.Set("X-Forwarded-For", "203.0.113.7")
		if c.named != "" {
			header.Set(OriginTokenHeader, c.named)
		}

		DropOriginToken(header, c.edge)

		if header.Get(OriginTokenHeader) != "" {
			t.Fatalf("%s: the marker went further", name)
		}
		if header.Get("Cdn-Host") == "" || header.Get("X-Forwarded-For") == "" {
			t.Fatalf("%s: a header the package needs was taken", name)
		}
		if name != "a header it needs" && name != "a forwarded header" && header.Get("X-Auth-Token") == "" {
			t.Fatalf("%s: the visitor's own header was taken", name)
		}
	}
}
