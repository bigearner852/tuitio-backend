<p align="center">
  <img src="docs/banner.svg" alt="Tuitio" width="480">
</p>

# Tuitio · Backend

[![CI](https://github.com/tetedu/tuitio-backend/actions/workflows/ci.yml/badge.svg)](https://github.com/tetedu/tuitio-backend/actions/workflows/ci.yml)
[![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/badge/go-1.26-00add8)](go.mod)

**Live demo:** <https://tuitio-frontend.vercel.app> (Stellar testnet, Freighter wallet)

**Go indexer and REST API for the Tuitio protocol.** It watches the deployed
Soroban contracts on Stellar, decodes every contract event from XDR, and folds
them into a Postgres read model the frontend can query.

## What it does

- **Polls** the Soroban RPC `getEvents` for the two Tuitio contracts.
- **Decodes** contract events (typed `#[contractevent]` structs arriving as
  XDR: snake_case symbols, topic fields in the topic array, the rest in a
  data map).
- **Applies** them to Postgres idempotently — the cursor and the events it
  covers commit in one transaction, and every write is a max- or upsert-style
  operation, so a crash mid-batch replays to the same state.
- **Serves** a REST API: public reads, plus authenticated and audited admin
  actions.

## API

| Endpoint | Description |
|---|---|
| `GET /` | service descriptor listing every endpoint |
| `GET /healthz` | liveness — the process is up and serving HTTP. Checks no dependencies, so a database outage does not trigger a pointless restart; use `/readyz` for that |
| `GET /healthz/rpc` | RPC-reachability — Soroban RPC endpoint reachable, checked independently of the database so an RPC outage is diagnosable on its own |
| `GET /readyz` | readiness — database reachable *and* the indexer has polled recently and is near the chain tip (`503` with a `reason` otherwise) |
| `GET /api/institutions?limit=&cursor=` | registered institutions, keyset-paginated on `(registered_at, address)` |
| `GET /api/institutions/{address}` | one institution |
| `GET /api/institutions/{address}/stats` | per-institution grant & term totals (grants_total, terms_released, terms_refunded, total_released, dispute_rate — a share of *attested* terms, since an unattested term has no recorded state to dispute) |
| `GET /api/institutions/{address}/grants?status=&limit=&cursor=` | that institution's grants, keyset-paginated on `grant_id`; same envelope as `/api/grants`, and `404` for an unknown address |
| `GET /api/grants?sponsor=&institution=&status=&beneficiary=&token=&limit=&cursor=` | grants, filterable by sponsor, institution, status, beneficiary or token and keyset-paginated on `grant_id` |
| `GET /api/grants/due?as_of=&limit=` | settlement queue: each active grant's current term that is attested, past its dispute window, and whose institution is still verified — mirrors the contract's `settleable` view from the read model. `as_of` (unix seconds, default now) lets you preview later; the response echoes it |
| `GET /api/grants/{id}` | one grant with escrowed amount |
| `GET /api/grants/{id}/terms` | every term, defaulting to `pending` like the contract |
| `GET /api/grants/{id}/activity?limit=&cursor=` | audit events scoped to one grant, keyset-paginated on `(ledger, seen_at)` |
| `GET /api/search?q=&limit=` | address-prefix search over institution addresses and grant sponsor, beneficiary and institution addresses |
| `GET /api/grants/{id}/lifecycle` | grant and term state transitions, actors, timestamps, and time between transitions |
| `GET /api/activity?limit=&cursor=` | raw event audit feed, keyset-paginated on `(ledger, seen_at)` |
| `GET /api/activity/stream` | Server-Sent Events stream of live activity (text/event-stream) |
| `GET /api/subscriptions?address=` | list subscriptions, optionally filtered by subscriber address |
| `POST /api/subscriptions` | subscribe an address to updates on one grant or one institution (`webhook` or `sse`) |
| `DELETE /api/subscriptions/{id}` | unsubscribe (deletes the subscription and its queued notifications) |
| `GET /api/subscriptions/stream?address=` | Server-Sent Events stream of queued notifications for a subscriber (text/event-stream) |
| `GET /api/stats` | protocol counters |
| `GET /api/stats/timeseries?days=` | daily `released` / `disputed` / `refunded` term counts from the activity feed, oldest first with zeros for quiet days (`days` default 30, max 365) |
| `GET /api/indexer` | indexing progress, lag, skipped history, last reconciliation |
| `POST /api/admin/reconcile` | admin: start a reconciliation pass in the background (`202` with `started` or `already_running`) |
| `GET /api/admin/audit?limit=&cursor=` | admin: the audit trail, newest first, keyset-paginated on `id` |
| `POST /api/webhooks` | register a callback URL for grant state changes (returns the signing secret once) |
| `GET /api/webhooks` | registered webhook subscriptions (secrets omitted) |
| `DELETE /api/webhooks/{id}` | unregister a webhook subscription and its delivery log |
| `GET /api/webhooks/{id}/deliveries?limit=` | webhook delivery log with attempt, status and error details |
| `GET /api/notification-preferences/{address}` | one sponsor's notification preferences (`404` until configured) |
| `POST /api/notification-preferences` | create a sponsor's notification preferences (`409` if they already exist) |
| `PUT /api/notification-preferences/{address}` | create or replace a sponsor's notification preferences |
| `DELETE /api/notification-preferences/{address}` | delete a sponsor's notification preferences |
| `GET /openapi.json` | OpenAPI 3.1 description of every route above; a drift test keeps it in sync |
| `GET /metrics` | Prometheus metrics (indexer lag, event/RPC counters, request-duration histogram) |

### API versioning

API routes are selected by URL prefix through a router-level version
multiplexer that delegates each prefix to its own handler set:

- **`/api/v1/...`** — the current stable contract.
- **`/api/v2/...`** — the next breaking-change line. Breaking changes ship
  here, never in an existing version.
- **`/api/...`** — unversioned, deprecated alias of `/api/v1`. Responses carry
  a `Deprecation: true` header and a `Link` header pointing at the replacement
  URL.

**Deprecation policy:** a deprecated version keeps working unchanged for a
minimum 90-day overlap after its replacement is published, then is removed.
The policy is also documented in the OpenAPI spec (`GET /openapi.json`,
`x-deprecation-policy`).

The endpoints below are listed with the unversioned path; prefix them with
`/api/v1` (or `/api/v2`) to pin a version.

### Errors

Failed requests return an [RFC 7807](https://www.rfc-editor.org/rfc/rfc7807)
problem details body with `Content-Type: application/problem+json`:

```json
{"type":"about:blank","title":"Not Found","status":404,"detail":"grant not found","error":"grant not found"}
```

`detail` explains the failure and `error` mirrors it for older clients. The API
uses `400` for invalid input, `403` for a rejected cross-origin preflight, `404`
for a missing resource, `500` for an internal failure, and `503` when a feature
or the database is unavailable. `GET /readyz` uses its own readiness object.

## Client SDKs

TypeScript and Go clients are generated from the published OpenAPI 3.1 document
using [OpenAPI Generator](https://openapi-generator.tech/). The
[Client SDKs workflow](.github/workflows/sdk.yml) validates both generated
clients on API, SDK, and workflow changes. Publishing a GitHub Release
publishes `tuitio-backend-sdk` to npm and creates a versioned Go module tag.

```sh
npm install tuitio-backend-sdk
go get github.com/tetedu/tuitio-backend/sdk/go@v0.1.0
```

Each generated package includes a usage example in its README. Configure the
repository `NPM_TOKEN` secret before publishing a release; the source spec URL
can be overridden with the `OPENAPI_SPEC_URL` repository variable. Publish a
release after the corresponding API deployment so both SDKs use the current
published specification. The Go module uses subdirectory tags in the form
`sdk/go/vX.Y.Z`.

For self-hosted performance guidance, see the
[performance tuning guide](docs/performance-tuning.md).
For common setup and runtime errors, see the
[troubleshooting guide](docs/troubleshooting.md).
The [database data model](docs/data-model.md) documents tables, constraints,
indexes, and logical relationships.

See [CHANGELOG.md](CHANGELOG.md) for API versions, compatibility notes, and
migration guidance.

### List pagination

`/api/institutions`, `/api/grants` and `/api/activity` accept cursor pagination so
the API stays fast as the index grows:

- **`limit`** — page size, default `50`, capped at `200`. A non-integer value is
  rejected with `400`.
- **`cursor`** — an opaque token from the previous page's `next_cursor`. A
  malformed cursor is rejected with `400`.
- **Response** — `{ "items": [ ... ], "next_cursor": "..." }`. When `next_cursor`
  is empty, the final page has been reached. The audit feed's legacy bare-array
  response has been replaced by the same envelope.
- **Stability** — ordering is deterministic (`registered_at DESC, address DESC`
  for institutions; `grant_id DESC` for grants; `ledger DESC, seen_at DESC` for
  activity), and the cursor encodes the last row's sort keys, so pages never
  skip or duplicate rows as the underlying data changes.

## Webhooks

Register a callback URL to receive a signed JSON `POST` whenever a grant changes
state. Supported events are `grant.created`, `grant.funded`, `grant.attested`,
`grant.disputed`, `grant.released` and `grant.cancelled` (or `"*"` for all).

```bash
curl -s -X POST localhost:8080/api/webhooks \
  -H 'Content-Type: application/json' \
  -d '{"url":"https://example.com/hooks/tuitio","events":["grant.released"]}'
```

The response includes the generated `secret`. Each delivery sends:

| Header | Meaning |
|---|---|
| `X-Tuitio-Event` | event type, e.g. `grant.released` |
| `X-Tuitio-Delivery` | unique delivery id |
| `X-Tuitio-Timestamp` | unix seconds used in the signature |
| `X-Tuitio-Signature` | `sha256=` + hex HMAC-SHA256 of `<timestamp>.<raw body>` using the secret |

Verify the signature over the **raw request body** before parsing it, and reject
stale timestamps to block replays. The body is an envelope:

```json
{"event":"grant.released","grant_id":0,"ledger":123,"tx_hash":"...","contract":"...","data":{}}
```

A non-2xx response or network error is retried with exponential backoff
(`WEBHOOK_BASE_BACKOFF_SECONDS`, doubled per attempt, capped at 1 hour). After
`WEBHOOK_MAX_ATTEMPTS` the delivery is marked `failed`. Every attempt is stored
in `webhook_deliveries` and visible at `GET /api/webhooks/{id}/deliveries`.

### Subscriptions and notifications

Any address can subscribe to updates on specific grants or institutions. An
indexed event that matches a subscription queues a notification in the same
transaction that applies the event, so a replay cannot enqueue duplicates.

```bash
# Subscribe to a webhook for grant 0
curl -s -X POST localhost:8080/api/subscriptions \
  -H 'Content-Type: application/json' \
  -d '{"address":"GWATCHER","target_type":"grant","target_id":"0","channel":"webhook","webhook_url":"https://example.com/hook"}'

# Subscribe to the SSE stream for institution GSCHOOL
curl -s -X POST localhost:8080/api/subscriptions \
  -H 'Content-Type: application/json' \
  -d '{"address":"GWATCHER","target_type":"institution","target_id":"GSCHOOL","channel":"sse"}'

curl -s 'localhost:8080/api/subscriptions?address=GWATCHER'   # list
curl -s -X DELETE localhost:8080/api/subscriptions/1          # unsubscribe
curl -N 'localhost:8080/api/subscriptions/stream?address=GWATCHER'  # SSE delivery
```

- `target_type` is `grant` (with a numeric `target_id`) or `institution` (with
  the institution's Stellar address). The target must already exist in the
  read model, or the request returns `404`.
- `channel` is `webhook` (requires an absolute `http`/`https` `webhook_url`) or
  `sse` (delivered on the subscriber's stream).
- Repeating an identical subscription is idempotent: it returns `200` with the
  existing row instead of creating a duplicate (`201` on first creation).
- The webhook dispatcher retries failed deliveries up to 3 attempts in total,
  then marks the notification `failed`. SSE notifications are marked
  `delivered` once written to the subscriber's stream.
- `POST` and `DELETE` are allowed in CORS when `ALLOWED_ORIGINS` is set.

### Notification preferences

Sponsors choose which grant events trigger a notification. Preferences are
stored one row per sponsor address in `notification_preferences`. The four
event flags are `attestation`, `dispute`, `release` and `expiry`; each defaults
to `true` when omitted on create or replace. Request bodies are JSON and reject
unknown fields.

```bash
curl -s -X POST localhost:8080/api/notification-preferences \
  -H 'Content-Type: application/json' \
  -d '{"sponsor_address":"GSPONSOR","attestation":true,"dispute":false,"release":true,"expiry":false}'
curl -s localhost:8080/api/notification-preferences/GSPONSOR
curl -s -X PUT localhost:8080/api/notification-preferences/GSPONSOR \
  -H 'Content-Type: application/json' \
  -d '{"attestation":false,"dispute":true}'
curl -s -X DELETE localhost:8080/api/notification-preferences/GSPONSOR
```

## Verify in 3 minutes

**Locally, with nothing to provision** — one command boots embedded Postgres, a
testnet indexer and the API, so you can exercise the real endpoints:

```bash
go run ./cmd/devstack                 # API on :8080 (auth off for local use)
curl -s localhost:8080/api/stats      # protocol counters
curl -s localhost:8080/openapi.json   # the full, drift-tested API contract
```

**Against the live demo** — the public instance runs on Render's free tier, so
the first request after idle takes ~30–60 s to wake, and if the service is
suspended or its free database has expired it stays down until redeployed (see
[Deployment](#deployment)):

```bash
curl -s https://tuitio-backend-tbke.onrender.com/healthz
curl -s https://tuitio-backend-tbke.onrender.com/api/stats
```

## Quick start

The fastest path runs the whole stack — embedded Postgres, testnet indexer,
API — with no database provisioning:

```bash
go run ./cmd/devstack    # API on :8080, Postgres on :54329
```

Against a real database:

```bash
cp .env.example .env     # fill DATABASE_URL and contract addresses
go run ./cmd/api
```

Tests (unit + integration with an embedded Postgres):

```bash
go test ./...
TUITION_LIVE=1 REGISTRY_CONTRACT=… ESCROW_CONTRACT=… START_LEDGER=… \
  go test ./internal/indexer/ -run TestLiveIngestion   # full pipeline vs testnet
```

### Soak and benchmark checks

The nightly [memory soak workflow](.github/workflows/soak.yml) exercises the
API with four concurrent clients for 30 minutes after a one-minute warmup. It
samples retained Go heap, process RSS and goroutine count, and fails if their
growth exceeds 64 MiB, 128 MiB or 50 goroutines respectively. To run a shorter
local check, set `TUITIO_SOAK=1` and optionally override
`TUITIO_SOAK_WARMUP` and `TUITIO_SOAK_DURATION` (Go duration strings):

```bash
TUITIO_SOAK=1 TUITIO_SOAK_WARMUP=10s TUITIO_SOAK_DURATION=2m \
  go test ./internal/api -run '^TestMemorySoak$' -count=1 -v
```

Pull requests also run the event decode, cursor encoding and filtered grants
query benchmarks ten times. `benchstat` compares their latency against
[`benchmarks/baseline.txt`](benchmarks/baseline.txt); CI fails when a benchmark
is more than 10% slower with statistical significance (`p < 0.05`). Refresh
the baseline intentionally by running the same benchmark command as the
`Run benchmarks` step in [CI](.github/workflows/ci.yml) and reviewing the
result before replacing the baseline file.

## Reconciliation

The indexer builds its view from events alone, which is correct only if it sees
every event. It can miss history: the Soroban RPC retains a limited window, so
a service that was stopped for long enough has to skip forward and leaves a
hole.

`cmd/reconcile` closes that hole. It reads authoritative state straight from
the contracts over RPC simulation — no keys, no fees — compares every grant,
term and institution against the read model, and overwrites whatever
disagrees.

```bash
go run ./cmd/reconcile              # repair drift
go run ./cmd/reconcile -dry-run     # report drift only
go run ./cmd/reconcile -json        # machine-readable report
```

It exits non-zero when drift was found, so a scheduled run can alert. Because
it depends only on contract state, an empty database is rebuilt completely —
which is the recovery path when history has aged out of the RPC entirely.

Check `GET /api/indexer` for whether a gap was skipped and when the last
reconciliation ran.

## Architecture

For the RPC polling, cursor and retention-gap behavior, reconciliation flow,
Postgres read model, API boundaries, and embedded-Postgres tests, see
[docs/architecture.md](docs/architecture.md).

The API applies a 15-second request deadline and a 1 MiB request-body cap.
The HTTP server uses a 5-second header-read timeout, 15-second total read
timeout, 30-second write timeout, and 60-second idle timeout. The activity SSE
route clears the write deadline and is exempt from the API request deadline so
connected clients can continue receiving events.

## Configuration

Prometheus metrics are exposed at `GET /metrics` in text format (indexer cursor/chain-tip/lag gauges, event/RPC/retention counters, and a request-duration histogram labelled by route pattern); no configuration is required to enable them.

See [.env.example](.env.example): `DATABASE_URL`, `SOROBAN_RPC_URL`,
`REGISTRY_CONTRACT`, `ESCROW_CONTRACT`, `START_LEDGER` (0 = start at chain
tip; set below the first tracked event to backfill), `INDEXER_ENABLED` (default
true; disable on a canary instance sharing the stable database),
`POLL_SECONDS`, `PORT`,
`CACHE_MAX_AGE` (seconds of `Cache-Control` on `/api/*` GET responses, which
also carry an `ETag` so conditional requests get `304`; `/healthz` and
`/api/indexer` are always `no-store`), `READINESS_MAX_STALE_SECONDS` (how long
the indexer may go without advancing before `/readyz` reports not-ready,
default 120), `READINESS_MAX_LAG_LEDGERS` (how many ledgers it may trail the
chain tip before `/readyz` reports not-ready, default 120, 0 to disable),
`DB_CONNECT_MAX_WAIT_SECONDS` (how long to retry the initial
database connection on boot before exiting, so a database that is still waking
or was just recreated does not crash-loop the service; default 60, 0 to fail
fast), `RECONCILE_INTERVAL` (seconds between automatic full reconciliation
passes, independent of gap detection, so drift self-heals on a schedule
instead of only after a skipped-history gap; default 0 disables the periodic
pass — gap-triggered reconciliation still runs), `ACCESS_LOG_SAMPLE_RATE`
(fraction in `(0, 1]` of successful (status < 400) requests the per-request
access log records, to cut log volume on the free tier under polling load;
error responses are always logged in full regardless; default 1 logs every
request), `ADMIN_TOKENS` (comma-separated `name:token` pairs, one per admin, tokens
at least 32 characters; empty disables the admin API), `WEBHOOK_MAX_ATTEMPTS`
(default 5), `WEBHOOK_BASE_BACKOFF_SECONDS`
(default 5, doubled per retry), `WEBHOOK_POLL_SECONDS` (default 2),
`LOG_FORMAT` (JSON by default; set to `text` for human-readable output),
`LOG_LEVEL` (`debug`, `info`, `warn`, or `error`; defaults to `info`),
`AUTH_ENABLED` (require credentials on `/api/*`; default `true`),
`AUTH_JWKS_URL` (RS256 signing keys; leave empty to accept API keys only),
`AUTH_ISSUER` and `AUTH_AUDIENCE` (optional JWT claim checks).

### Authentication

`/api/*` requires credentials by default. A request must send either an
`Authorization: Bearer <JWT>` header with an RS256 token signed by a key in
`AUTH_JWKS_URL`, or an `X-API-Key` header whose key is active in the
`api_keys` table. A missing or invalid credential gets `401` with an
`application/problem+json` body. The root descriptor, probes, `/openapi.json`
and `/metrics` stay public. Register a key (only its SHA-256 digest is stored)
with `store.AddAPIKey`, and disable it with `store.RevokeAPIKey`.

Set `AUTH_ENABLED=false` only for local development or a deliberately public
instance. `cmd/devstack` runs with authentication off so the quick-start `curl`
commands work without a key. A deployed instance that keeps the default needs
an API key or `AUTH_JWKS_URL` before clients can call `/api/*`.

## Webhook signing

Outgoing webhook payloads are signed with HMAC-SHA256, incoming signed
requests can be verified with middleware, and two secrets stay active during a
rotation overlap window. See [docs/webhooks.md](docs/webhooks.md) for the
headers, canonical message format, rotation procedure and receiver examples.

## Deployment

A Render blueprint is included ([render.yaml](render.yaml)): web service from
the Dockerfile plus a co-located Postgres, wired with the internal connection
string. It also declares the canary reverse proxy and every application
environment variable. The proxy's stable upstream is wired to the API service
over Render's private network; the canary upstream defaults to empty. Set
`CANARY_UPSTREAM_URL` in the proxy service's `envVars` when a candidate is
available. Add custom DNS names to the proxy service's `domains` list in
[render.yaml](render.yaml).

### Spin up a new Render environment

1. In Render, create a Blueprint from this repository and sync
   [render.yaml](render.yaml). The blueprint creates the API, the canary proxy,
   and Postgres, and wires the private database URL into the API.
2. Set `ALLOWED_ORIGINS` on the API to the browser frontend's origin if needed.
   `START_LEDGER=0` starts at the current Soroban tip; set it to an earlier
   ledger to backfill.
3. If using a custom API hostname, add it to the proxy's `domains` list in
   `render.yaml`, sync again, then create the DNS records Render displays.
4. Point API clients to the proxy's public URL. Set `CANARY_UPSTREAM_URL` in
   the proxy's environment variables only when a candidate API deployment is
   ready.

Keep the API and database in the same Render region. The default free Postgres
plan expires after 30 days; choose a paid plan for a persistent environment.

### Terraform alternative

The equivalent Terraform module is in [terraform/render/](terraform/render/).
It manages the API service, Postgres, proxy, environment variables, and
optional custom domains using the official Render provider. See its
[README](terraform/render/README.md) for credentials and `terraform apply`
instructions. The provider currently requires a paid web-service plan; the
module defaults to `starter` and a free database to mirror the Render
blueprint's database tier.

For operational diagnosis and recovery, see the
[backend incident response runbook](docs/ops/runbook.md).

### Canary releases

Render preview environments deploy a separate copy of a service but do not
split production traffic between that copy and the stable deployment. For
traffic splitting, the blueprint provides a separate `tuitio-canary-proxy`
service. It receives the stable API's private hostname and port automatically.
Set `CANARY_UPSTREAM_URL` to the candidate deployment's `http://` or `https://`
URL when one is available. Configure the frontend or other API clients to use
the proxy's public URL.

The proxy sends the configured percentage of requests to the canary only after
the stable deployment has handled at least `CANARY_MIN_REQUESTS` requests.
It compares rolling 5xx rates over `CANARY_ERROR_WINDOW`; if the canary rate
exceeds the stable rate by more than `CANARY_ERROR_RATE_TOLERANCE`, it
permanently stops routing to the canary until the proxy is restarted or
reconfigured. This rolls traffic back to stable automatically; it does not
revert or delete the candidate deployment. Check `/canary/status` on the proxy
to see rollout state and observed rates. Setting `CANARY_TRAFFIC_PERCENT=0`
disables canary routing. The default error-rate tolerance is zero; increase it
only if you intentionally want to allow a canary error rate above baseline.

The proxy has its own Dockerfile and Render service so the existing API
container and deployment remain unchanged. Keep both API deployments connected
to the same database, and set `INDEXER_ENABLED=false` on the candidate
deployment so only stable runs the indexer.

Prometheus alert rules and Grafana Cloud/PagerDuty notification setup are
documented in [Monitoring and alerts](docs/monitoring.md).

Structured log fields, request/event correlation, and Datadog, Loki, and
CloudWatch query examples are documented in [Logging](docs/logging.md).

For the one-click Render rollback workflow, required GitHub settings, and
dashboard rollback steps, see [Deployment rollback](docs/rollback.md).

The demo runs on Render's free tier, which spins the service down after about
15 minutes of inactivity, so the first request afterwards pays a cold start. A
scheduled [keep-warm workflow](.github/workflows/keep-warm.yml) pings the
service to limit that, and the frontend bounds its backend calls so a cold
start degrades to an empty state rather than a 504. Set the repository variable
`KEEP_WARM_URL` to the deployed `/healthz` URL to point the ping at your own
instance (it defaults to the current demo). A ping cannot revive a service that
is suspended or whose free database has expired — see the runbook below.

### Recovering the demo database

Render deletes a **free** Postgres 30 days after it is created. When that
happens the service cannot resolve the database host and crash-loops on boot
with `hostname resolving error: lookup dpg-… no such host`. (The connect-retry
above only rides out a database that is *waking*; it cannot conjure a deleted
one.) To recover:

- **Blueprint re-sync (recommended).** Render Dashboard → Blueprints → the
  Tuitio blueprint → Sync. Because [render.yaml](render.yaml) declares both the
  service and the `tuitio-db` database and wires `DATABASE_URL` from it, Render
  provisions a fresh Postgres, re-points `DATABASE_URL`, and redeploys. The
  connect-retry rides out the new database coming online; the indexer then
  backfills from `START_LEDGER` and `cmd/reconcile` rebuilds authoritative state
  from the contracts.
- **Manual.** Create a new free Postgres, copy its **internal** connection
  string into the service's `DATABASE_URL`, and trigger a manual deploy.

To avoid the 30-day expiry entirely, move to a paid Postgres, or point
`DATABASE_URL` at a non-expiring external free tier (e.g. Neon, Supabase) and
replace the blueprint's `fromDatabase` wiring with a `sync: false` value set in
the dashboard.

## Related repositories

- [`tuitio-contract`](https://github.com/tetedu/tuitio-contract) — the Soroban contracts (Rust)
- [`tuitio-frontend`](https://github.com/tetedu/tuitio-frontend) — Next.js web app

## Maintainers

| Name | Role | Contact |
|---|---|---|
| [temieehade-coder](https://github.com/temieehade-coder) | Maintainer | temieehade@gmail.com |

## Contributing

Issues labeled `Stellar Wave` are part of the [Drips Wave](https://www.drips.network/wave/stellar)
program and carry point values. See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

Apache-2.0. See [LICENSE](LICENSE).
