# Changelog

All notable changes to `github.com/brewless/laravel-go`. Versions follow
[semantic versioning](https://semver.org); before 1.0 a minor version may
change how the package behaves.

## 0.2.3 (2026-12-16)

- A private web container's pages are kept at the edge again (BL-582). With `edge.private_origin` the edge sends Scaleway's token in `X-Auth-Token`, Scaleway passes it on, and `Identifies` read it as a header that names the caller, so no page was kept. The edge now names that header in `X-Brewless-Origin-Token`, and `TrustEdge` takes both off a request that carries the edge secret (`DropOriginToken`). Without the secret only the naming header goes; it can never name `Cdn-Host`, `Host`, `Cookie`, an `X-Forwarded-*` or an `X-Brewless-*` header.

## 0.2.2 (2026-12-11)

- `golang.org/x/net` v0.64.0 (GO-2026-7051, GO-2026-7052), and the tests run on Go 1.27.5, which fixes four vulnerabilities in the standard library that this module reaches (GO-2026-7037, -7038, -7039, -7049). An application gets the standard library fixes by building with Go 1.27.5 or newer.

## 0.2.1 (2026-12-11)

- `/_ops/status` reports `package_version` 0.2.1. Version 0.2.0 still said 0.1.0. A test now holds `Version` to the newest version in this changelog.
- Built and tested against `go.laravel.com` v0.3.0, which `go.mod` now requires (BL-550). Nothing in the package changed for it: v0.3.0 drops maintenance mode, which the package never used, and changes the user and channel types of the application, not the routes, middleware and commands the package adds. Version 0.2.0 already runs on v0.3.0 when the application requires it.

## 0.2.0 (2026-12-07)

- The edge cache knows `edge.vary_query` and `edge.ignore_query` (BL-530). Brewless gives them to the container as `BREWLESS_EDGE_VARY_QUERY` and `BREWLESS_EDGE_IGNORE_QUERY`, and `CacheAtEdge` no longer marks public an answer to a request whose query string the edge does not keep apart: a parameter `vary_query` does not name, one given twice, or a query string that is one parameter of `ignore_query` alone. Before, a page that showed such a parameter (a search term, a message) was kept under the address without it and given to every visitor of that address. The same rule as `brewless/laravel` 1.16.0.

## 0.1.0 (2026-12-03)

The first release: a Laravel for Go application runs on Brewless with the same contract as `brewless/laravel` and `brewless/laravel-rust`. Requires Go 1.27 and `go.laravel.com` v0.1.0.

- `brewless.Run(bootstrap.Options())` starts the application with everything below.
- `POST /_ops/migrate`, `POST /_ops/command` and `GET /_ops/status` behind `BREWLESS_OPS_SECRET`. Release commands run as the application's own binary, with a time and output limit; commands that never end or destroy data are refused (BL-453).
- The schedule and the queue without a process that keeps running: `POST /_ops/schedule`, `POST /_ops/queue` (45 seconds at most), `POST /_ops/queue/retry`, and the provider's trigger posting `{"task": ...}` to `/` (BL-454).
- Jobs on a queue Brewless gave are signed with HMAC-SHA256, delivered by the queue and run once (BL-453).
- A mailer named `smtp` for Scaleway Transactional Email; a sign-in only goes over TLS or STARTTLS (BL-454).
- Trust in the bunny.net edge with `BREWLESS_EDGE_SECRET`, `BREWLESS_REQUIRE_EDGE`, `Cache-Control` for the edge (`BREWLESS_EDGE_CACHE`) and trusted hosts.
- CI runs the tests, `go vet`, `gofmt` and `govulncheck` on every push and every day (BL-459).
- From the security review (BL-459): the delay of a delivered job is read only from under the signature, and a command line is read the way the binary reads it, so an unknown option before the name is refused instead of starting the web server.
