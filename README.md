# brewless/laravel-go

Runs a [Laravel for Go](https://go.laravel.com) application on [Brewless](https://brewless.eu): the same contract as the PHP package `brewless/laravel` and the Rust crate `brewless/laravel-rust`.

```go
func main() {
	brewless.Run(bootstrap.Options())
}
```

What it adds to the application:

- `POST /_ops/migrate`, `POST /_ops/command` and `GET /_ops/status`, behind `BREWLESS_OPS_SECRET`. Release commands run as the application's own binary, with a time and output limit; commands that never end or destroy data are refused.
- The schedule and the queue without a process that keeps running: `POST /_ops/schedule` runs `schedule:run`, `POST /_ops/queue` works the queue until it is empty (45 seconds at most), `POST /_ops/queue/retry` puts the failed jobs back, and a trigger of the provider posts `{"task": "schedule" | "queue" | "tick"}` to `/`. The status tells Brewless when the schedule has work, when it last ran, and which jobs failed (not why).
- A mailer named `smtp` for Scaleway Transactional Email: `MAIL_MAILER=smtp` with the `MAIL_HOST`, `MAIL_PORT`, `MAIL_USERNAME` and `MAIL_PASSWORD` Brewless gives. A sign-in only goes over TLS or STARTTLS.
- Trust in the bunny.net edge: the visitor's host, address and scheme are only believed with `BREWLESS_EDGE_SECRET`, and `BREWLESS_REQUIRE_EDGE` answers visitors only through the edge.
- `Cache-Control` for the edge: a page that is the same for everybody is kept for `BREWLESS_EDGE_CACHE` seconds.
- Trusted hosts: the domains, the `APP_URL` host and the container's own address.

The framework's ticks (`laravel.Options.Ticks`) keep running inside the process that serves requests: they look after that process's own memory, which a container that scales to zero takes with it.

Status: pilot (BL-E22). Requires Go 1.27 and `go.laravel.com` v0.1.0 or newer; tested with v0.3.0.
