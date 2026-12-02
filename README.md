# caddy-limits

Per-client request limits for Caddy v2: a token bucket, a concurrency
cap, a probe ban, and a request body size cap, all in one directive.

    limits {
        hitrate    <rate> [<burst>]
        maxconn    <n>
        probeban   <n> <window> <code>
        bodysize   <size>
        bandwidth  <rate> [<burst>]
        uploadbandwidth <rate> [<burst>]
        quota      <size> <window>
        key        <placeholder>
        globalhitrate <rate> [<burst>]
        globalmaxconn <n>
    }

Every setting is optional and may appear at most once. State is kept in
memory, per client IP, and is dropped once it can no longer reject
anything.

## Settings

| Setting    | Arguments              | Effect |
|------------|------------------------|--------|
| `hitrate`  | `<rate> [<burst>]`     | Token bucket per client. A request costs one token; the bucket refills at `<rate>` and holds at most `<burst>` tokens. Over the limit gets `429`. |
| `maxconn`  | `<n>`                  | At most `<n>` requests in flight per client. The next one gets `429`. |
| `probeban` | `<n> <window> <code>`  | The `<n>`-th request inside any `<window>` bans the client for `<window>`, and every request during the ban gets `<code>`. |
| `bodysize` | `<size>`               | A request whose body is larger than `<size>` gets `413` before the body is read. |
| `bandwidth`| `<rate> [<burst>]`     | Response bytes are paced at `<rate>` per client, with a burst of `<burst>` bytes. |
| `uploadbandwidth` | `<rate> [<burst>]` | Request body bytes are paced at `<rate>` per client. |
| `quota`    | `<size> <window>`      | A byte budget per client per `<window>`; the request after the budget is spent gets `429`. |
| `key`      | `<placeholder>`        | Names the placeholder that identifies a client instead of its IP, e.g. `{header.X-Api-Key}`. |
| `globalhitrate` | `<rate> [<burst>]` | A server-wide token bucket in front of the per-client one. |
| `globalmaxconn` | `<n>`            | A server-wide in-flight request ceiling. |

`<rate>` is a number with an optional period: `10`, `10r/s`, `10/s`,
`1r/m`, `5r/h`, `1r/d`. A bare number is per second. `<burst>` defaults
to the rate rounded up, and is at least one.

`<size>` is a byte count with an optional unit: `1024`, `10k`, `1m`,
`1g`, `10kb`. `k`, `m`, and `g` are powers of 1024.

`<bandwidth>` is a size per second: `100k`, `1m`, `10kb/s`. A bare
number is bytes per second. `<burst>` defaults to one second of `<rate>`
and bounds how much a client may send at once; writes larger than the
burst are split, so a slow client is paced rather than cut off.

`<window>` is a duration: `30s`, `1m`, `2h`, `1d`, or a bare number of
seconds.

`<key>` is a placeholder. The Caddyfile adapter rewrites the shorthand
`{header.X-Api-Key}` to its canonical form, so both spellings work. When
the placeholder is empty the client IP is used. The key applies to every
per-client setting in the block.

`<code>` is any HTTP status from 100 to 599.

## Order

`limits` runs before `root`, so it sees the request before any handler
in the chain. Within the handler the order is fixed: probe ban, hit
rate, concurrency, body size. The first limit that rejects the request
answers and the chain stops.

Rejected requests get a plain text body:

| Limit      | Status | Body |
|------------|--------|------|
| `hitrate`  | `429`  | `rate limit exceeded` |
| `maxconn`  | `429`  | `too many concurrent requests` |
| `probeban` | `<code>` | `too many probes` |
| `bodysize` | `413`  | `request body too large` |
| `quota`    | `429`  | `quota exceeded` |

## Caddyfile

    :8080 {
        limits {
            hitrate 10r/s 20
            maxconn 4
            probeban 5 1m 429
            bodysize 1m
            bandwidth 100k 200k
            uploadbandwidth 200k
            quota 100m 1d
            globalmaxconn 64
        }
        respond "ok"
    }

The directive also accepts one setting without a block:

    limits bodysize 1m

## JSON

The module ID is `http.handlers.limits`:

```json
{
	"handler": "limits",
	"hitrate": {"rate": "10r/s", "burst": 20},
	"maxconn": 4,
	"probeban": {"count": 5, "window": "1m", "code": 429},
	"bodysize": "1m",
	"bandwidth": "100k 200k"
}
```

## Layout

- `limits.go` — the only Go file at the root; blank-imports every
  package so its `init()` registration runs in an `xcaddy` build.
- `pkg/config` — Caddyfile parsing and the rate, size, and window
  formats.
- `pkg/limits` — the handler, its per-client state (token buckets,
  concurrency counters, probe bans, and response bandwidth limiters),
  and the module registration.
- `test/unit.sh`, `test/e2e.sh` — the two test layers.
- `test/e2e/fixtures/` — Caddyfile and JSON fixtures the e2e layer runs
  against the image.
- `www/` — the shipped demo config.

## Build

    ./build.sh

`build.sh` derives the image tag from the directory name, so this tree
builds `caddy-limits:test`. The image is scratch: Caddy, toybox,
certificates, timezone data, licenses, and `www/`.

## Test

    sh test/unit.sh

Runs `gofmt -l .`, `go vet ./...`, and `go test ./...` in the builder
container. No Go tooling touches the host.

    ./test/e2e.sh

Runs the image `./build.sh` produced. It checks that the image ships the
Caddy version `go.mod` asks for, that `caddy validate` accepts a good
Caddyfile and rejects a broken one, then exercises every setting through
the fixtures, comparing exact status and body bytes. It needs `curl`, `bash`, and
`truncate` on the host and publishes one fixture port per setting.

The race detector needs cgo, so it runs separately:

    docker run --rm -v caddy-sf-mod:/mod -v "$PWD":/src -w /src \
      -e GOMODCACHE=/mod -e GOCACHE=/mod/gocache -e CGO_ENABLED=1 \
      caddy:2.11.9-builder-alpine \
      sh -c 'apk add --no-cache gcc musl-dev && go test -race -timeout=180s ./...'