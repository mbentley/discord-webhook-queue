# CLAUDE.md — discord-webhook-queue

## What this is

A Discord webhook queue daemon written in Go. It acts as a drop-in proxy: senders swap the Discord hostname for this daemon's hostname, and the daemon queues messages in SQLite and forwards them to Discord with automatic retry and rate-limit handling. Primary use case: homelab tools (bash scripts via `discord.sh`, Grafana alerts) that can't tolerate dropped messages during Discord outages or concurrent rate limiting.

## Build and run workflow

**Never run `go build`, `go test`, or raw `docker build` commands directly.** Always use the Makefile:

```bash
make test        # go vet + unit tests in a golang container
make build-dev   # local dev (linux/arm64 on ARM Mac)
make build-prod  # production cross-compile (linux/amd64)
make run         # build + run locally on port 8080 with a named volume
make mod-tidy    # regenerate go.sum (first time after clone only)
make clean       # remove images and data volume
```

`make run` expects a `.env` file in the project root for environment variables.

The build uses Docker multi-stage builds. No local Go installation is required.

## Architecture

```
main.go                          # wires everything together, graceful shutdown
internal/
  config/config.go               # env var loading and validation
  server/server.go               # HTTP server, routes, logging middleware
  store/store.go                 # SQLite abstraction (WAL mode)
  split/split.go                 # splits payloads over Discord's length limits (pure, no I/O)
  delivery/delivery.go           # delivery engine goroutine, rate-limit state machine
  alert/alert.go                 # SMTP alerting on sustained failure and on rejected messages
  metrics/metrics.go             # Prometheus metrics registration
```

Startup sequence in `main.go`:
1. Load config from env vars
2. Open SQLite, reset any `in_flight` rows to `pending` (crash recovery)
3. Create metrics, alerter, delivery engine, HTTP server
4. Start delivery engine and HTTP server as goroutines
5. Block on SIGTERM/SIGINT
6. Graceful shutdown: stop HTTP first (15s timeout), then cancel delivery engine context

## HTTP endpoints

| Method | Path | Auth-gated | Description |
|--------|------|------------|-------------|
| `GET` | `/` | No | HTML UI (`server/ui.go`) listing endpoints with buttons to call them |
| `GET` | `/favicon.svg`, `/favicon.ico` | No | SVG favicon |
| `POST` | `/webhooks/{id}/{token}` | **Never** | Ingest — accepts `application/json` and `multipart/form-data`; query string is stored and forwarded to Discord |
| `PATCH` | `/webhooks/{id}/{token}` | **Never** | Ingest a modify-webhook request (name/avatar, e.g. `discord.sh --modify`); queued in the same FIFO, replayed as PATCH, never split |
| `GET` | `/status` | Optional | JSON: state, queue_depth, rejected_count, last_failure_at |
| `GET` | `/queue` | Optional | JSON array of queued + rejected messages; token and payload omitted; empty queue returns `[]` |
| `GET` | `/metrics` | Optional | Prometheus exposition format |
| `POST` | `/alert/test` | Optional | Send a test SMTP alert |
| `DELETE` | `/queue/{id}` | Optional | Remove a specific message by ID; `404` if not found or in_flight |
| `DELETE` | `/queue` | Optional | Remove all non-in_flight messages (including rejected); returns `{"deleted": N}` |

Auth is a static token in a configurable header (`X-Auth-Token` by default). The ingest endpoints (POST and PATCH) are **never** auth-gated — senders like `discord.sh` and Grafana cannot inject custom headers.

## Delivery state machine

Two states in `delivery/delivery.go`:
- **healthy**: deliver messages at full speed, honour `X-RateLimit-*` and `Retry-After` headers
- **probing**: send one message at a time; return to healthy on first success

State transitions are logged as `Warn`. Transient failures (5xx, 408, network errors) and 429s are retried forever.

Permanent failures — any other `4xx` (400 invalid payload, 401/403/404 bad or deleted webhook, 413) — mark the message `rejected` (`store.MarkRejected`) instead of retrying, so one bad message can't block the queue head forever. Rejections don't change health state or trigger the outage alert; instead each one calls `alerter.NotifyRejected`, which sends a rejection email (async, throttled to one per webhook per hour, includes the JSON payload up to 64 KiB). Rejected rows are kept (never silently dropped), excluded from `queue_depth`, and carry Discord's response body (first 1 KiB) in `last_error`.

## Message statuses

`pending` → `in_flight` → deleted on success, back to `pending` on transient failure, or `rejected` (terminal; kept for inspection until deleted via the API).

## HTTP request logging

All requests are logged by `loggingMiddleware` in `server/server.go`, which wraps the entire `ServeMux`. Two log lines per request:

```
INFO http request  method=POST path=/webhooks/... remote_addr=1.2.3.4:port
INFO http response status=204 duration=9ms
```

Handler-level logs (e.g., `message enqueued`) appear between these two lines in the natural execution order. The response line deliberately omits method/path to avoid looking like a second request.

**Webhook tokens must never be logged or exposed.** `redactPath` (server.go) rewrites ingest paths to `/webhooks/{id}/<redacted>` in the request log, and `sendToDiscord` (delivery.go) scrubs the token from every delivery error before it is logged or stored in `last_error` — Go's HTTP client embeds the full request URL in transport errors.

## Key quirk: Expect header stripping

`discord.sh` sends `Expect: application/json`, which Go's HTTP server would reject with 417. The `expectStrippingListener` in `server/server.go` wraps the TCP listener and rewrites each connection's header stream before Go parses it, dropping any `Expect` value that isn't `100-continue`. This is invisible to handlers. When behind nginx, nginx strips these headers first so the workaround is redundant but harmless.

## Logging conventions

- Package: `log/slog` text handler, stdout only
- All log fields are structured key=value pairs
- Levels: `Error` for failures, `Warn` for state changes and startup anomalies, `Info` for normal operations
- No log files, no log rotation

## Configuration (environment variables)

| Variable | Default | Notes |
|----------|---------|-------|
| `LISTEN_ADDR` | `:8080` | |
| `DB_PATH` | `/data/queue.db` | Must be on a persistent volume |
| `RETRY_INTERVAL_SECONDS` | `30` | Enforced range: 5–300 |
| `AUTH_TOKEN` | _(disabled)_ | |
| `AUTH_HEADER` | `X-Auth-Token` | |
| `SMTP_HOST` | _(disabled)_ | All three SMTP_HOST/FROM/TO required to enable alerting |
| `SMTP_PORT` | `25` | |
| `SMTP_FROM` | | |
| `SMTP_TO` | | |
| `SMTP_STARTTLS` | `false` | |
| `SMTP_USERNAME` | _(none)_ | |
| `SMTP_PASSWORD` | _(none)_ | |
| `FAILURE_ALERT_AFTER_MINUTES` | `15` | Minutes of sustained failure before first alert; range 1–1440 |
| `ALERT_HOST_LABEL` | system hostname | Appears in alert email subjects |
| `SPLIT_OVERSIZED_MESSAGES` | `true` | Anything but `false` enables splitting |

Alert repeat interval is hardcoded at 24 hours and is not configurable. The rejection email throttle (1 hour per webhook) is also hardcoded.

Email bodies are quoted-printable encoded (payloads can exceed SMTP's 998-char line limit) and subjects have CR/LF stripped (webhook IDs come from the request path and are sender-controlled).

## Deployment

- Runs as UID/GID `523:523` by default
- SQLite on a Docker named volume or bind mount at `/data`
- When behind nginx: set `client_max_body_size 20m` (Grafana image attachments), `proxy_read_timeout 120s`
- Production image: `mbentley/discord-webhook-queue` (linux/amd64)
- No `HEALTHCHECK` in Dockerfile by design

## Oversized message splitting

`handleIngest` runs payloads through `split.Split` (via `splitPayload`, which recovers from panics and falls back to the original payload) and stores the result as consecutive rows with `part`/`parts` in one transaction. Delivery order is `ORDER BY id`, not `received_at` (which has 1-second resolution).

Invariants — the tests in `internal/split` enforce these:
- **Never lose text.** Over-long fields are continued, not truncated; truncated titles/author names are repeated in full in the description.
- **Unchanged when unneeded.** Payloads within limits, unparseable payloads, `thread_name`, and IS_COMPONENTS_V2 are returned byte-for-byte.
- Discord counts **Unicode code points after trimming surrounding whitespace** (verified live, for content and embeds).

## Known gaps vs PLANNING.md

PLANNING.md is the original design record; where it disagrees with the code, the code (and this file / README.md) wins. Differences:

- **Concurrency:** PLANNING.md describes healthy-mode concurrency ("messages may be processed with concurrency for throughput") — the delivery engine processes sequentially. Given the expected volume (dozens/day), this is not a problem in practice.
- **Retry forever:** permanent `4xx` failures are marked `rejected` (kept, emailed) instead of retried; only transient failures retry forever.
- **Ordering:** delivery is `ORDER BY id`, not `received_at`.
- **Schema:** there is no `sent` status (delivered rows are deleted); added columns `query`, `method`, `part`, `parts`.
- **Auth:** "optional auth on all endpoints" — the ingest endpoints are never auth-gated.
- **Alert threshold:** PLANNING.md says both "15 minutes, not configurable" and `FAILURE_ALERT_AFTER_MINUTES` default 30; the code uses `FAILURE_ALERT_AFTER_MINUTES` with default 15.
- **Additions not in PLANNING.md:** oversized-message splitting, PATCH (modify webhook) support, query-string forwarding, rejection emails, token redaction, the HTML UI and the `/queue` endpoints.
