package brewless

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"

	"go.laravel.com/web"
)

// ContainerNetworks are the proxies between a visitor and the application
// that are not the visitor: the container's own network at the provider.
// The framework is told to read their forwarded headers; whether those are
// believed is decided by TrustEdge, with the edge secret.
var ContainerNetworks = []string{"127.0.0.0/8", "::1/128", "100.64.0.0/10", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"}

type (
	fromEdge  struct{}
	onPreview struct{}
	checked   struct{}
)

// IsFromEdge says whether a request carried the edge secret.
func IsFromEdge(r *web.Request) bool {
	return r.Context().Value(fromEdge{}) != nil
}

// IsOnPreview says whether a request came in on the test address Brewless
// gave the environment.
func IsOnPreview(r *web.Request) bool {
	return r.Context().Value(onPreview{}) != nil
}

// Gate holds the application, so a request can pass through it once more
// with only the headers the edge secret allows. Run fills it.
type Gate struct {
	handler atomic.Pointer[http.Handler]
}

// Open hands the application over. The first one stays.
func (g *Gate) Open(handler http.Handler) {
	g.handler.CompareAndSwap(nil, &handler)
}

func (g *Gate) application() http.Handler {
	if handler := g.handler.Load(); handler != nil {
		return *handler
	}

	return nil
}

// TrustEdge is the global middleware that believes the edge, and nobody
// else.
//
// The edge (bunny.net) reaches the container on the container's own address
// and sends the hostname the visitor asked for in Cdn-Host (or
// X-Forwarded-Host), with the edge secret in X-Brewless-Edge. Only with the
// secret is the hostname believed, and only for the application's own
// domains and their subdomains.
//
// Laravel for Go works out the scheme, the host and the visitor's address
// once, before any middleware runs, from the forwarded headers of the proxies
// it trusts; generated URLs and Request.IP use them. At Scaleway every
// request reaches the container from a proxy in the container's network,
// whoever sent it, so "which proxy" says nothing: the edge secret does.
// TrustEdge compares what the framework believed with what the secret
// allows. The same: the request goes on. Different, with the application
// handed over (Run): the request is given the forwarded headers the secret
// allows and nothing else, and passes through the application once more.
// Different without it: a hostname from a forwarded header nobody vouched
// for is refused with a 400, because a link in a password mail would carry
// it.
type TrustEdge struct {
	Config Config
	Gate   *Gate
}

// Handle implements web.Middleware.
func (m TrustEdge) Handle(r *web.Request, next web.Next) *web.Response {
	if r.Context().Value(checked{}) != nil {
		return next(r)
	}

	config := m.Config
	forwardedHost := firstValue(r.Header, "X-Forwarded-Host")
	edge := len(config.EdgeSecrets) > 0 && accepted(config.EdgeSecrets, r.Header.Get(EdgeSecretHeader))

	// The framework put a forwarded hostname in place of the one the request
	// arrived with. Through the edge the edge names it; otherwise nobody
	// vouched for it, and the one it arrived with is gone.
	host := strings.ToLower(r.Host)
	if edge {
		named := r.Header.Get(EdgeHostHeader)
		if named == "" {
			named = forwardedHost
		}
		if believed := EdgeHost(named, config.Domains); believed != "" {
			host = believed
		} else if forwardedHost != "" {
			return web.Abort(http.StatusBadRequest)
		}
	} else if forwardedHost != "" {
		return web.Abort(http.StatusBadRequest)
	}

	preview := !edge && config.IsPreview(host)
	// Without an edge the provider's front end is the only proxy, and it says how it was reached.
	frontEndSaysHTTPS := len(config.EdgeSecrets) == 0 && strings.EqualFold(firstValue(r.Header, "X-Forwarded-Proto"), "https")
	secure := edge || preview || IsContainerAddress(host) || frontEndSaysHTTPS

	// Through the edge the visitor stands as many entries from the end as the
	// edge writes; without it the front end appended whoever connected.
	hops := 1
	if edge {
		hops = max(config.EdgeHops, 1)
	}
	visitor, known := VisitorAddress(strings.Join(r.Header.Values("X-Forwarded-For"), ","), hops)

	ctx := r.Context()
	if edge {
		ctx = context.WithValue(ctx, fromEdge{}, true)
	}
	if preview {
		ctx = context.WithValue(ctx, onPreview{}, true)
	}
	// The secret has done its job; nothing further down needs to see it.
	r.Header.Del(EdgeSecretHeader)
	DropOriginToken(r.Header, edge)

	address := ""
	if known {
		address = visitor.String()
	}
	if strings.EqualFold(r.Host, host) && r.IsSecure() == secure && (address == "" || r.IP() == address) {
		return next(r.WithContext(ctx))
	}

	application := m.Gate.application()
	if application == nil {
		// Without the application nothing can be read again: what the framework
		// made of the host stands only when it is what the secret allows.
		if !strings.EqualFold(r.Host, host) {
			return web.Abort(http.StatusBadRequest)
		}

		return next(r.WithContext(ctx))
	}

	again := r.Request.Clone(context.WithValue(ctx, checked{}, true))
	again.Host = host
	for _, name := range []string{"Forwarded", "X-Forwarded-Host", "X-Forwarded-Port", "X-Forwarded-Prefix", "X-Forwarded-Proto", "X-Forwarded-For"} {
		again.Header.Del(name)
	}
	if secure {
		again.Header.Set("X-Forwarded-Proto", "https")
		again.Header.Set("X-Forwarded-Port", "443")
	}
	if known {
		again.Header.Set("X-Forwarded-For", address)
	}

	return web.WrapHandler(application)(r.WithHTTP(again))
}

// DropOriginToken takes the token of a private web container off a request
// from the edge, and the header that names it off every request. The edge
// adds the token to every request (edge.private_origin) and Scaleway passes
// it on, so as a header that names a caller it kept every page off the edge
// (BL-582). The edge writes it over whatever a visitor sent in that header,
// so nothing of the visitor's is lost. Only with the edge secret, and never
// a header the package needs further down.
func DropOriginToken(header http.Header, edge bool) {
	named := header.Get(OriginTokenHeader)
	header.Del(OriginTokenHeader)
	if !edge || !isTokenHeader(named) {
		return
	}
	header.Del(named)
}

func isTokenHeader(name string) bool {
	lower := strings.ToLower(name)
	if name == "" || len(name) > 64 || lower == "cookie" || lower == "host" || lower == strings.ToLower(EdgeHostHeader) || strings.HasPrefix(lower, "x-forwarded-") || strings.HasPrefix(lower, "x-brewless-") {
		return false
	}
	for i, c := range name {
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !letter && (i == 0 || (c != '-' && (c < '0' || c > '9'))) {
			return false
		}
	}

	return true
}

// RequireEdge is the global middleware that answers visitors only through
// the edge, for an application that asks for it with BREWLESS_REQUIRE_EDGE
// and has an edge secret. A request without the edge secret gets a 421,
// unless it is the health check, a call with the ops secret (OpsRoutes
// stands in front and marks what it passes on) or a request on the test
// address.
type RequireEdge struct {
	Health string
}

// Handle implements web.Middleware.
func (m RequireEdge) Handle(r *web.Request, next web.Next) *web.Response {
	health := (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == m.Health
	if health || IsFromEdge(r) || IsOnPreview(r) || IsFromOps(r) {
		return next(r)
	}

	return web.Text("Misdirected Request").WithStatus(http.StatusMisdirectedRequest)
}

// firstValue is the first value of a header that lists one per proxy.
func firstValue(header http.Header, name string) string {
	value, _, _ := strings.Cut(header.Get(name), ",")

	return strings.TrimSpace(value)
}

// VisitorAddress is the visitor's address in X-Forwarded-For: the entries
// of the container's network at the end are left out, then the visitor
// stands hops entries from the end.
func VisitorAddress(forwardedFor string, hops int) (netip.Addr, bool) {
	var entries []string
	for entry := range strings.SplitSeq(forwardedFor, ",") {
		entries = append(entries, strings.TrimSpace(entry))
	}
	for len(entries) > 0 {
		address, err := netip.ParseAddr(entries[len(entries)-1])
		if err != nil || !InContainerNetwork(address) {
			break
		}
		entries = entries[:len(entries)-1]
	}
	if hops <= 0 || len(entries) < hops {
		return netip.Addr{}, false
	}

	address, err := netip.ParseAddr(entries[len(entries)-hops])
	if err != nil {
		return netip.Addr{}, false
	}

	return address.Unmap(), true
}

// InContainerNetwork says whether an address is of the network the
// container runs in: the provider's own (100.64.0.0/10 at Scaleway), private
// or loopback. No visitor on the internet has one.
func InContainerNetwork(address netip.Addr) bool {
	address = address.Unmap()
	if address.Is4() {
		return netip.MustParsePrefix("100.64.0.0/10").Contains(address) || address.IsPrivate() || address.IsLoopback()
	}

	return address.IsLoopback() || address.IsPrivate() || address.IsLinkLocalUnicast()
}

// IsContainerAddress says whether a hostname is the container's own address
// at Scaleway: <name>.functions.fnc.<region>.scw.cloud.
func IsContainerAddress(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(withoutPort(host), "."))
	rest, found := strings.CutSuffix(host, ".scw.cloud")
	if !found {
		return false
	}
	dot := strings.LastIndexByte(rest, '.')
	if dot < 0 {
		return false
	}
	name, found := strings.CutSuffix(rest[:dot], ".functions.fnc")

	return found && isRegion(rest[dot+1:]) && isLabel(name)
}

// isRegion is fr-par, nl-ams, pl-waw, it-mil: two letters, a dash, three letters.
func isRegion(region string) bool {
	if len(region) != 6 || region[2] != '-' {
		return false
	}
	for i, letter := range []byte(region) {
		if i != 2 && (letter < 'a' || letter > 'z') {
			return false
		}
	}

	return true
}

// isLabel is one DNS label of lowercase letters, digits and dashes, not
// starting or ending with a dash.
func isLabel(label string) bool {
	if len(label) < 1 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}

	return strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// EdgeHost is the hostname the edge names, when it is one of the
// application's own domains or a subdomain of one; empty otherwise.
func EdgeHost(named string, domains []string) string {
	host := strings.ToLower(named)
	if len(host) < 1 || len(host) > 253 || host[0] == '.' || host[0] == '-' || host[len(host)-1] == '.' || host[len(host)-1] == '-' {
		return ""
	}
	if strings.Trim(host, "abcdefghijklmnopqrstuvwxyz0123456789.-") != "" {
		return ""
	}
	for _, domain := range domains {
		if domain != "" && (host == domain || strings.HasSuffix(host, "."+domain)) {
			return host
		}
	}

	return ""
}
