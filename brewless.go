// Package brewless runs a Laravel for Go application on Brewless
// (https://brewless.eu): serverless containers at Scaleway, behind
// bunny.net, in the customer's own cloud accounts.
//
// It gives the containers the routes Brewless releases and runs them with
// (/_ops/migrate, /_ops/command, /_ops/status), believes the edge and nobody
// else for the visitor's hostname, scheme and address, and lets the edge keep
// the answers that are the same for everybody. The answers have the shapes of
// the PHP package brewless/laravel and the crate brewless-laravel.
//
// Run it in main.go in place of laravel.Run:
//
//	func main() {
//		brewless.Run(bootstrap.Options())
//	}
//
// Run adds the package to the application and hands the application to it.
// Listing brewless.New() in laravel.Options.Packages yourself works too, but
// then a request whose forwarded headers the framework read before they were
// checked cannot pass through the application again: a hostname nobody
// vouched for is refused, and Request.IP is the edge's address.
package brewless

import (
	"context"
	"errors"
	"os"
	"slices"

	laravel "go.laravel.com"
	"go.laravel.com/console"
	"go.laravel.com/middleware"
	"go.laravel.com/web"
)

// Module is the path of this module.
const Module = "github.com/brewless/laravel-go"

// Version is the version of this module.
const Version = "0.1.0"

// ContainerRegions are the regions Scaleway runs Serverless Containers in.
var ContainerRegions = []string{"fr-par", "nl-ams", "pl-waw", "it-mil"}

// Package is the laravel.Package that runs an application on Brewless.
type Package struct {
	gate *Gate
}

// New returns the package, to list in laravel.Options.Packages.
func New() *Package {
	return &Package{gate: &Gate{}}
}

// Register implements laravel.Package.
func (p *Package) Register(app *laravel.Registrar) error {
	config := FromProcess(app.Config().App.URL)
	hosts := TrustedHosts(config, app.Config().App.URL)
	health := "/up"

	// Mail over SMTP, as Scaleway Transactional Email takes it: MAIL_MAILER=smtp.
	app.Mailer(MailerName, SMTPFromEnv(os.LookupEnv))

	// Jobs on a queue Brewless gave are signed, so the queue can deliver them.
	registerSignedQueue(app.Config(), app.QueueConnection)

	app.Middleware(func(m *laravel.Middleware) {
		// In production the framework answers only for the host of APP_URL and
		// its subdomains. On Brewless the application answers for every domain
		// of the environment, the container's own address and the test address.
		m.Replace(middleware.TrustHosts{Hosts: hosts})

		// At Scaleway every request arrives from a proxy in the container's
		// network. The framework reads a proxy's forwarded headers only when it
		// trusts the proxy; whether they are believed is decided by TrustEdge.
		// Off Brewless the application's own setting stays.
		if config.OnBrewless() {
			m.Proxies = slices.Clone(ContainerNetworks)
		}

		// Prepended in reverse: the edge first, then the ops routes, the edge
		// alone when that was asked for, the edge cache.
		m.Global.Prepend(CacheAtEdge{Seconds: config.EdgeCache, VaryQuery: config.EdgeVaryQuery, IgnoreQuery: config.EdgeIgnoreQuery})
		if config.RequiresEdge() {
			m.Global.Prepend(RequireEdge{Health: health})
		}
		m.Global.Prepend(OpsRoutes{Config: config})
		m.Global.Prepend(TrustEdge{Config: config, Gate: p.gate})
	})

	return nil
}

// Open hands the application to the package. Run does it; call it yourself
// for an application you build with laravel.New and serve yourself.
func (p *Package) Open(app *laravel.App) {
	p.gate.Open(app)
}

// Run runs the application on Brewless: laravel.Run, with the package added
// and handed the application.
func Run(options laravel.Options) {
	brewless := New()
	options.Packages = append(slices.Clone(options.Packages), brewless)

	app, err := laravel.New(options)
	if err == nil {
		brewless.Open(app)
		err = app.Run(context.Background())
		_ = app.Close()
	}
	if err == nil {
		return
	}

	code := 1
	if exit, ok := errors.AsType[*console.ExitError](err); ok {
		code, err = exit.Code, exit.Err
	}
	if err != nil {
		console.New(nil, os.Stdout, os.Stderr).Error(err.Error())
	}
	if panicked, ok := errors.AsType[*web.PanicError](err); ok {
		_, _ = os.Stderr.Write(panicked.Stack)
	}
	os.Exit(code)
}

// TrustedHosts are the hosts the application answers for: its own domains
// and the host of APP_URL, each with its subdomains, and on Brewless the
// container's own address at Scaleway and the names under the test domains.
func TrustedHosts(config Config, appURL string) []string {
	var hosts []string
	trust := func(host string) {
		if host != "" && !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	for _, domain := range append(slices.Clone(config.Domains), listed(hostOf(appURL))...) {
		trust("*." + domain)
		trust(domain)
	}
	if config.OnBrewless() {
		for _, region := range ContainerRegions {
			trust("*.functions.fnc." + region + ".scw.cloud")
		}
		for _, domain := range config.PreviewDomains {
			trust("*." + domain)
		}
	}

	return hosts
}
