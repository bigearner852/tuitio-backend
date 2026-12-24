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
- **Serves** a read-only REST API.

## API

| Endpoint | Description |
|---|---|
| `GET /` | service descriptor listing every endpoint |
| `GET /healthz` | liveness — process up and database reachable |
| `GET /readyz` | readiness — database reachable *and* the indexer has synced recently (`503` with a `reason` otherwise) |
| `GET /api/institutions?limit=&cursor=` | registered institutions, keyset-paginated on `(registered_at, address)` |
| `GET /api/institutions/{address}` | one institution |
| `GET /api/institutions/{address}/stats` | per-institution grant & term totals (grants_total, terms_released, terms_refunded, total_released, dispute_rate — a share of *attested* terms, since an unattested term has no recorded state to dispute) |
| `GET /api/institutions/{address}/grants?status=&limit=&cursor=` | that institution's grants, keyset-paginated on `grant_id`; same envelope as `/api/grants`, and `404` for an unknown address |
| `GET /api/grants?sponsor=&institution=&status=&limit=&cursor=` | grants, filterable and keyset-paginated on `grant_id` |
| `GET /api/grants/due?as_of=&limit=` | settlement queue: each active grant's current term that is attested, past its dispute window, and whose institution is still verified — mirrors the contract's `settleable` view from the read model. `as_of` (unix seconds, default now) lets you preview later; the response echoes it |
| `GET /api/grants/{id}` | one grant with escrowed amount |
| `GET /api/grants/{id}/terms` | every term, defaulting to `pending` like the contract |
| `GET /api/activity?limit=&cursor=` | raw event audit feed, keyset-paginated on `(ledger, seen_at)` |
| `GET /api/activity/stream` | Server-Sent Events stream of live activity (text/event-stream) |
| `GET /api/subscriptions?address=` | list subscriptions, optionally filtered by subscriber address |
| `POST /api/subscriptions` | subscribe an address to updates on one grant or one institution (`webhook` or `sse`) |
| `DELETE /api/subscriptions/{id}` | unsubscribe (deletes the subscription and its queued notifications) |
| `GET /api/subscriptions/stream?address=` | Server-Sent Events stream of queued notifications for a subscriber (text/event-stream) |
| `GET /api/stats` | protocol counters |
| `GET /api/indexer` | indexing progress, lag, skipped history, last reconciliation |
| `GET /openapi.json` | OpenAPI 3.1 description of every route above; a drift test keeps it in sync |
| `GET /metrics` | Prometheus metrics (indexer lag, event/RPC counters, request-duration histogram) |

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

## Verify in 3 minutes

**Locally, with nothing to provision** — one command boots embedded Postgres, a
testnet indexer and the API, so you can exercise the real endpoints:

```bash
go run ./cmd/devstack                 # API on :8080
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

## Configuration

See [.env.example](.env.example): `DATABASE_URL`, `SOROBAN_RPC_URL`,
`REGISTRY_CONTRACT`, `ESCROW_CONTRACT`, `START_LEDGER` (0 = start at chain
tip; set below the first tracked event to backfill), `POLL_SECONDS`, `PORT`,
`CACHE_MAX_AGE` (seconds of `Cache-Control` on `/api/*` GET responses, which
also carry an `ETag` so conditional requests get `304`; `/healthz` and
`/api/indexer` are always `no-store`), `READINESS_MAX_STALE_SECONDS` (how long
the indexer may go without advancing before `/readyz` reports not-ready,
default 120), `DB_CONNECT_MAX_WAIT_SECONDS` (how long to retry the initial
database connection on boot before exiting, so a database that is still waking
or was just recreated does not crash-loop the service; default 60, 0 to fail
fast).

## Webhook signing

Outgoing webhook payloads are signed with HMAC-SHA256, incoming signed
requests can be verified with middleware, and two secrets stay active during a
rotation overlap window. See [docs/webhooks.md](docs/webhooks.md) for the
headers, canonical message format, rotation procedure and receiver examples.

## Deployment

A Render blueprint is included ([render.yaml](render.yaml)): web service from
the Dockerfile plus a co-located Postgres, wired with the internal connection
string.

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
