# Architecture

The backend is a read-only REST API backed by a Postgres read model. It does
not submit transactions: it polls the Soroban RPC for contract events, folds
them into Postgres, and serves indexed data to clients.

## Data flow and background work

```mermaid
flowchart TD
    RPC[Soroban RPC<br/>getLatestLedger / getEvents]
    Indexer[Indexer goroutine<br/>cursor, decode, apply]
    DB[(Postgres<br/>indexer_state, institutions,<br/>grants, terms, activity)]
    API[HTTP API<br/>read-only handlers]
    Client[REST clients]
    Broker[Activity broker]
    SSE[SSE subscribers]
    Gap[Retention gap detected]
    Supervisor[Reconcile supervisor<br/>coalesces triggers]
    Reconciler[Reconcile pass<br/>contract simulation + repair]
    Periodic[Optional periodic trigger]
    Signal[SIGHUP handler<br/>reload log level]
    Runtime[API and indexer process]

    RPC --> Indexer
    Indexer -->|transactional state changes + cursor| DB
    Indexer -->|audit events| DB
    Indexer -->|live events| Broker
    Broker --> SSE
    API --> DB
    Client --> API
    Indexer --> Gap
    Gap --> Supervisor
    Periodic --> Supervisor
    Supervisor --> Reconciler
    RPC --> Reconciler
    Reconciler -->|repair indexed state| DB
    Signal -.-> Runtime
```

The indexer initializes its cursor from `START_LEDGER`; when that is zero, it
starts at the current chain tip. It polls `getEvents` from the next ledger,
decodes recognized contract events, and applies each batch with its cursor in
one database transaction. This makes state application replay-safe after a
restart. Event audit records and live broker publications are then written
from the same batch; the `activity` table retains the RPC event ID, ledger
close time (when supplied), decoded payload, and observation time.

The RPC retains only a bounded history. If a requested cursor is older than
that window, the indexer records the gap, moves its cursor to just before the
oldest retained ledger, and triggers reconciliation. The reconciliation
supervisor coalesces overlapping requests; an optional periodic pass can also
be enabled with `RECONCILE_INTERVAL`. A pass reads authoritative registry and
escrow state using contract simulations, compares it with Postgres, and
overwrites drift. It does not recover the missing event history itself, so the
audit feed and lifecycle history can still have a gap.

## Postgres read model

- `indexer_state` stores the event cursor, observed chain tip, last progress,
  skipped-history gap, and last reconciliation result.
- `institutions`, `grants`, and `terms` are the API read model. Event writes
  are idempotent; reconciliation writes are authoritative repairs.
- `activity` is the decoded event audit feed used by the activity API and
  grant lifecycle endpoint. The SSE broker publishes the same events directly
  from the indexer. `seen_at` is when the server
  observed the event; `ledger_closed_at` is the chain timestamp. Older rows
  written before that column was added have no chain timestamp.

The grant lifecycle endpoint returns grant-level and per-term state
transitions ordered by ledger and RPC event ID. Actors are taken from contract
event fields; they are `null` when the event does not identify one. New rows
use ledger close times, or an event's contract timestamp when available.
Legacy rows fall back to `seen_at` and identify that value as `observed`;
durations are omitted unless both transition timestamps are chain- or
contract-sourced. This avoids presenting indexer observation delay as elapsed
on-chain time.

## API and server limits

The read endpoints use the Postgres model. `GET /api/grants/{id}/lifecycle`
provides the state history for a grant, while `GET /api/activity` exposes the
underlying audit events and `/api/activity/stream` sends newly indexed events
as Server-Sent Events. The SSE route clears the HTTP server's write deadline
and does not use the ordinary 15-second request deadline.

The API request deadline is 15 seconds, the request body limit is 1 MiB, and
the RPC HTTP client timeout is 30 seconds. `cmd/api` and `cmd/devstack` set
`ReadHeaderTimeout` to 5 seconds, `ReadTimeout` to 15 seconds, `WriteTimeout`
to 30 seconds, and `IdleTimeout` to 60 seconds. The server write deadline
applies to normal responses; the SSE handler clears it for its long-lived
connection.

## Test strategy

`go test ./...` runs unit tests plus integration tests against temporary
embedded Postgres instances. The API and store test packages create isolated
databases and verify real SQL reads, writes, migrations, and handlers; see
`internal/api/api_test.go`, `internal/api/pagination_test.go`, and
`internal/store/store_test.go`. Slow store and RPC tests use context-aware
test doubles/transports so deadline and cancellation behavior can be checked
without waiting for production timeout values.
