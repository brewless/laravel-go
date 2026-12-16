package brewless

import (
	"net"
	"os"
	"strings"
)

// The headers Brewless and the edge use.
const (
	// OpsSecretHeader carries the ops secret on a call of Brewless.
	OpsSecretHeader = "X-Brewless-Ops"
	// EdgeSecretHeader carries the edge secret on a request through the edge.
	EdgeSecretHeader = "X-Brewless-Edge"
	// EdgeHostHeader carries the hostname the visitor asked the edge for.
	EdgeHostHeader = "Cdn-Host"
	// OriginTokenHeader names the header in which the edge sends the token
	// of a private web container (X-Auth-Token at Scaleway).
	OriginTokenHeader = "X-Brewless-Origin-Token"
)

// PreviewDomain is the domain Brewless gives environments a test address
// under, unless BREWLESS_PREVIEW_DOMAINS says otherwise.
const PreviewDomain = "brewless.dev"

// Config is what the package reads from the environment of the container.
// Brewless sets these variables on every release.
type Config struct {
	// Release is the release the container runs (RELEASE).
	Release string
	// OpsSecret is the secret a call of Brewless carries (BREWLESS_OPS_SECRET).
	OpsSecret string
	// EdgeSecrets are the secrets the edge proves itself with:
	// BREWLESS_EDGE_SECRET, and BREWLESS_EDGE_SECRET_PREVIOUS while Brewless
	// replaces it.
	EdgeSecrets []string
	// EdgeHops is how many entries from the end of X-Forwarded-For the
	// visitor stands through the edge (BREWLESS_EDGE_HOPS, 2).
	EdgeHops int
	// Domains are the application's own domains (BREWLESS_DOMAINS, or the
	// host of APP_URL).
	Domains []string
	// EdgeCache is how long the edge may keep a public answer, in seconds
	// (BREWLESS_EDGE_CACHE, 3600; 0 turns it off).
	EdgeCache int64
	// EdgeVaryQuery are the query parameters the edge keeps a page under
	// (BREWLESS_EDGE_VARY_QUERY, `-` for none); nil when Brewless gave none,
	// and every parameter then counts.
	EdgeVaryQuery []string
	// EdgeIgnoreQuery are the parameters the edge keeps an address without
	// when the query string is one of them alone (BREWLESS_EDGE_IGNORE_QUERY).
	EdgeIgnoreQuery []string
	// PreviewDomains are the test domains (BREWLESS_PREVIEW_DOMAINS).
	PreviewDomains []string
	// RequireEdge answers visitors only through the edge
	// (BREWLESS_REQUIRE_EDGE), when there is an edge secret.
	RequireEdge bool
	// Environment is the environment the container belongs to
	// (BREWLESS_ENVIRONMENT).
	Environment string
}

// ConfigFromEnv reads the configuration the way the PHP package and the
// crate read it. lookup is os.LookupEnv in an application.
func ConfigFromEnv(lookup func(string) (string, bool), appURL string) Config {
	text := func(key string) string {
		value, _ := lookup(key)

		return strings.TrimSpace(value)
	}

	var secrets []string
	for _, secret := range []string{text("BREWLESS_EDGE_SECRET"), text("BREWLESS_EDGE_SECRET_PREVIOUS")} {
		if secret != "" && !contains(secrets, secret) {
			secrets = append(secrets, secret)
		}
	}

	hops := int64(2)
	if value, set := lookup("BREWLESS_EDGE_HOPS"); set {
		hops = max(phpInt(value), 0)
	}

	cache := int64(3600)
	if value, set := lookup("BREWLESS_EDGE_CACHE"); set {
		cache = max(phpInt(value), 0)
	}

	var vary []string
	if value, set := lookup("BREWLESS_EDGE_VARY_QUERY"); set {
		vary = queryNames(value)
	}

	preview := PreviewDomain
	if value, set := lookup("BREWLESS_PREVIEW_DOMAINS"); set {
		preview = value
	}

	domains := text("BREWLESS_DOMAINS")
	if domains == "" {
		domains = hostOf(appURL)
	}

	return Config{
		Release:         text("RELEASE"),
		OpsSecret:       text("BREWLESS_OPS_SECRET"),
		EdgeSecrets:     secrets,
		EdgeHops:        int(hops),
		Domains:         listed(domains),
		EdgeCache:       cache,
		EdgeVaryQuery:   vary,
		EdgeIgnoreQuery: queryNames(text("BREWLESS_EDGE_IGNORE_QUERY")),
		PreviewDomains:  listed(preview),
		RequireEdge:     isOn(text("BREWLESS_REQUIRE_EDGE")),
		Environment:     text("BREWLESS_ENVIRONMENT"),
	}
}

// FromProcess reads the configuration from the process environment.
func FromProcess(appURL string) Config {
	return ConfigFromEnv(os.LookupEnv, appURL)
}

// OnBrewless says whether the container runs on Brewless: Brewless gave it
// an ops secret, an edge secret or a release.
func (c Config) OnBrewless() bool {
	return c.OpsSecret != "" || len(c.EdgeSecrets) > 0 || c.Release != ""
}

// RequiresEdge says whether visitors are answered only through the edge.
func (c Config) RequiresEdge() bool {
	return c.RequireEdge && len(c.EdgeSecrets) > 0
}

// IsPreview says whether a host is a name under one of the test domains.
func (c Config) IsPreview(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(withoutPort(host), "."))
	for _, domain := range c.PreviewDomains {
		if name, found := strings.CutSuffix(host, domain); found && len(name) > 1 && strings.HasSuffix(name, ".") {
			return true
		}
	}

	return false
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}

	return false
}

func isOn(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "1", "on", "yes":
		return true
	}

	return false
}

// listed reads a comma-separated list of domains, lower case.
func listed(names string) []string {
	var domains []string
	for _, name := range strings.Split(names, ",") {
		name = strings.ToLower(strings.Trim(strings.TrimSpace(name), "."))
		if name != "" {
			domains = append(domains, name)
		}
	}

	return domains
}

// queryNames reads a list of query parameters as Brewless gives it:
// comma-separated, case kept, and `-` for none. Never nil.
func queryNames(value string) []string {
	names := []string{}
	if strings.TrimSpace(value) == "-" {
		return names
	}
	for _, name := range strings.Split(value, ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}

	return names
}

// withoutPort drops a port from a host: `example.com:8443`, `[::1]:80`.
func withoutPort(host string) string {
	colon := strings.LastIndexByte(host, ':')
	if colon < 0 {
		return host
	}

	name, port := host[:colon], host[colon+1:]
	if port == "" || strings.Trim(port, "0123456789") != "" {
		return host
	}
	if strings.Contains(name, ":") && !strings.HasSuffix(name, "]") {
		return host
	}

	return name
}

// hostOf is the host of a URL, without user, port or path.
func hostOf(url string) string {
	authority := url
	if _, rest, found := strings.Cut(url, "://"); found {
		authority = rest
	}
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	if strings.HasPrefix(authority, "[") {
		if end := strings.IndexByte(authority, ']'); end >= 0 {
			return authority[:end+1]
		}
	}
	if host, _, err := net.SplitHostPort(authority); err == nil {
		return host
	}

	return strings.Split(authority, ":")[0]
}

// phpInt reads a number the way PHP's (int) does: leading digits, the rest ignored.
func phpInt(value string) int64 {
	value = strings.TrimLeft(value, " \t\n\r\v\f")
	negative := false
	if value != "" && (value[0] == '-' || value[0] == '+') {
		negative = value[0] == '-'
		value = value[1:]
	}

	var number int64
	for _, digit := range []byte(value) {
		if digit < '0' || digit > '9' {
			break
		}
		if number > (1<<63-1-int64(digit-'0'))/10 {
			number = 1<<63 - 1

			break
		}
		number = number*10 + int64(digit-'0')
	}
	if negative {
		return -number
	}

	return number
}
