# brewless/laravel-go

Runs a [Laravel for Go](https://go.laravel.com) application on [Brewless](https://brewless.eu): the same contract as the PHP package `brewless/laravel` and the Rust crate `brewless/laravel-rust`.

```go
func main() {
	os.Exit(brewless.Run(bootstrap.Options()))
}
```

What it adds to the application:

- `POST /_ops/migrate`, `POST /_ops/command` and `GET /_ops/status`, behind `BREWLESS_OPS_SECRET`. Release commands run as the application's own binary, with a time and output limit; commands that never end or destroy data are refused.
- Trust in the bunny.net edge: the visitor's host, address and scheme are only believed with `BREWLESS_EDGE_SECRET`, and `BREWLESS_REQUIRE_EDGE` answers visitors only through the edge.
- `Cache-Control` for the edge: a page that is the same for everybody is kept for `BREWLESS_EDGE_CACHE` seconds.
- Trusted hosts: the domains, the `APP_URL` host and the container's own address.

Status: pilot (BL-E22). Requires Go 1.27 and `go.laravel.com` v0.1.0.
