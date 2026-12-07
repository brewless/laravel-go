package brewless

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/web"
)

// NotKept is what an answer to a GET or HEAD says when it is not kept and
// says nothing itself.
const NotKept = "no-cache, private"

// NotFoundSeconds is the longest a 404 is kept: an address that is not there
// yet may be there a minute later.
const NotFoundSeconds = 60

var cacheable = []int{http.StatusOK, http.StatusMovedPermanently, http.StatusPermanentRedirect, http.StatusNotFound, http.StatusGone}

// CacheAtEdge is the global middleware that lets the edge keep the answers
// that are the same for everybody: `Cache-Control: public, max-age=0,
// s-maxage=<seconds>`, kept at the edge and never in a browser. A serverless
// container sleeps only after a quiet spell; behind an edge that keeps
// nothing, every visitor and every crawler wakes it.
//
// An answer to a request whose query string the edge does not keep apart is
// never kept (QueryKeptApart): the edge would give it to everybody who asks
// for the address without the parameter it showed.
type CacheAtEdge struct {
	Seconds int64
	// VaryQuery are the parameters of `edge.vary_query`; nil when the file
	// names none, and every parameter then counts.
	VaryQuery []string
	// IgnoreQuery are the parameters of `edge.ignore_query`.
	IgnoreQuery []string
}

// Handle implements web.Middleware.
func (m CacheAtEdge) Handle(r *web.Request, next web.Next) *web.Response {
	read := m.Seconds > 0 && (r.Method == http.MethodGet || r.Method == http.MethodHead)
	anonymous := read && Anonymous(r.Method, r.URL.Path, r.Header) && QueryKeptApart(r.URL.RawQuery, m.VaryQuery, m.IgnoreQuery)
	res := next(r)
	if !read {
		return res
	}

	// Decided once the answer is complete: a view renders after the handler returns.
	return res.Then(func(_ *web.Request, res *web.Response) error {
		status := res.Status
		if status == 0 {
			status = http.StatusOK
		}
		switch {
		case anonymous && SameForEverybody(status, res.Header, len(res.Cookies()) > 0):
			res.Header.Set("Cache-Control", HeaderValue(Lifetime(status, m.Seconds)))
		case res.Header.Get("Cache-Control") == "":
			// Not for everybody, and the application did not say: said here, so
			// no setting of the edge decides whether it is kept.
			res.Header.Set("Cache-Control", NotKept)
		}

		return nil
	})
}

// QueryKeptApart says whether the edge keeps the answer to this query
// string under an address of its own. Not when it leaves a parameter of it
// out of the address it keeps a page under: one that vary does not name
// (when vary is not nil), one given twice, or a query string that is one
// parameter of ignore alone, which the edge matches as `ref=*` or `utm_*`
// against the whole query string. The same rule as brewless/laravel 1.16.0.
func QueryKeptApart(rawQuery string, vary, ignore []string) bool {
	if rawQuery == "" {
		return true
	}
	if !strings.Contains(rawQuery, "&") {
		query := strings.ToLower(rawQuery)
		for _, parameter := range ignore {
			parameter = strings.ToLower(parameter)
			if prefix, ok := strings.CutSuffix(parameter, "*"); ok {
				if strings.HasPrefix(query, prefix) {
					return false
				}
			} else if strings.HasPrefix(query, parameter+"=") {
				return false
			}
		}
	}
	if vary == nil {
		return true
	}
	seen := map[string]bool{}
	for pair := range strings.SplitSeq(rawQuery, "&") {
		if pair == "" {
			continue
		}
		name, _, _ := strings.Cut(pair, "=")
		if unescaped, err := url.QueryUnescape(name); err == nil {
			name = unescaped
		}
		if !slices.Contains(vary, name) || seen[name] {
			return false
		}
		seen[name] = true
	}

	return true
}

// HeaderValue is what a kept answer says.
func HeaderValue(seconds int64) string {
	return "public, max-age=0, s-maxage=" + strconv.FormatInt(seconds, 10)
}

// Lifetime is how long an answer of this status is kept.
func Lifetime(status int, seconds int64) int64 {
	if status == http.StatusNotFound {
		return min(seconds, NotFoundSeconds)
	}

	return seconds
}

// Anonymous says whether nothing in the request says who is asking: a GET
// or HEAD without cookies, without Authorization and without any other
// header that names the caller, and not for the package's own routes.
func Anonymous(method, path string, header http.Header) bool {
	if (method != http.MethodGet && method != http.MethodHead) || IsOpsPath(path) || header.Get("Cookie") != "" {
		return false
	}
	for name := range header {
		if Identifies(strings.ToLower(name)) {
			return false
		}
	}

	return true
}

// Identifies says whether a request header says who is asking, or asks for
// another form of the same address: Authorization, the names applications
// give a key or token of their own, X-Requested-With and X-Inertia.
func Identifies(name string) bool {
	// The edge's own proof is the edge's, not the visitor's.
	if strings.HasPrefix(name, "x-brewless-") {
		return false
	}
	if name == "x-requested-with" || name == "x-inertia" {
		return true
	}
	for _, part := range []string{"auth", "token", "api-key", "apikey", "secret", "session", "signature", "tenant", "xsrf"} {
		if strings.Contains(name, part) {
			return true
		}
	}

	return false
}

// SameForEverybody says whether an answer is one of the kept statuses, sets
// no cookie, carries no Cache-Control of the application's own and varies on
// nothing but Accept-Encoding.
func SameForEverybody(status int, header http.Header, setsCookie bool) bool {
	if !slices.Contains(cacheable, status) || setsCookie || header.Get("Set-Cookie") != "" || header.Get("Cache-Control") != "" {
		return false
	}
	for _, value := range header.Values("Vary") {
		for name := range strings.SplitSeq(value, ",") {
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "" && name != "accept-encoding" && name != "access-control-request-method" && name != "access-control-request-headers" {
				return false
			}
		}
	}

	return true
}
