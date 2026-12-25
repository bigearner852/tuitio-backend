# API Changelog

This changelog tracks externally visible HTTP API behavior. The API is not
versioned in its URL. The current `/openapi.json` document declares
`info.version` as `1.0.0`; the repository has no Git release tags, so the
historical version labels below reflect that metadata, not tagged releases.
Dates on merged entries are PR merge dates in UTC, or commit dates where no
PR exists. Unreleased entries use their implementation date.

For JSON responses, clients should ignore unknown fields unless an entry below
marks a change as breaking. Unreleased entries are dated when implemented and
link to their tracking issue until a combined PR exists.

## Unreleased

### 2026-12-20 — Canary proxy status endpoint

- **Non-breaking.** The separate canary proxy adds `GET /canary/status` for
  rollout state and exposes its own `GET /healthz`. These routes are not part
  of the backend's `/openapi.json` API.
- **Migration:** None for existing API clients. Operators may query the
  proxy's status endpoint; clients should continue using the proxy URL for
  normal API routes.
- **Context:** [tetedu/tuitio-backend#152](https://github.com/tetedu/tuitio-backend/issues/152)
  (tracking issue; replace with the combined PR link when available).

## Unversioned history

### 2026-09-08 — Initial REST API

- **Non-breaking baseline.** Added `GET /healthz`, `GET /api/institutions`,
  `GET /api/institutions/{address}`, `GET /api/grants`,
  `GET /api/grants/{id}`, `GET /api/grants/{id}/terms`, `GET /api/activity`,
  and `GET /api/stats`.
- **Migration:** None; this was the initial API surface.
- **Context:** [initial API commit](https://github.com/tetedu/tuitio-backend/commit/120fe5252a30403eec550adee4b59935335ecf13)
  (direct commit; no PR was opened).

### 2026-09-14 — Service descriptor

- **Non-breaking.** Added `GET /`, a JSON descriptor listing service
  information and API endpoints.
- **Migration:** None; existing routes and response bodies were unchanged.
- **Context:** [commit a7fb0e8](https://github.com/tetedu/tuitio-backend/commit/a7fb0e8)
  (direct commit; no PR was opened).

### 2026-09-14 — Browser CORS support

- **Non-breaking.** Added configurable CORS headers and preflight handling
  using the `ALLOWED_ORIGINS` setting. With no origins configured, the API
  emits no CORS headers.
- **Migration:** Set `ALLOWED_ORIGINS` to the browser application's origin if
  it calls the API cross-origin. Same-origin and non-browser clients need no
  changes.
- **Context:** [PR #9](https://github.com/tetedu/tuitio-backend/pull/9).

### 2026-10-07 — Indexer status endpoint

- **Non-breaking.** Added `GET /api/indexer` with cursor, chain-tip, lag,
  staleness, and skipped-history information.
- **Migration:** None; this is an optional operational endpoint.
- **Context:** [PR #10](https://github.com/tetedu/tuitio-backend/pull/10).

### 2026-10-30 — Institution statistics endpoint

- **Non-breaking.** Added
  `GET /api/institutions/{address}/stats`, returning per-institution grant and
  term totals, released amount, and dispute rate.
- **Migration:** None; clients can adopt the endpoint to avoid calculating
  these totals from multiple API calls.
- **Context:** [PR #25](https://github.com/tetedu/tuitio-backend/pull/25).

### 2026-10-30 — ETag and cache headers

- **Non-breaking.** Successful `GET /api/*` responses gained `ETag` and
  `Cache-Control` headers. Matching `If-None-Match` requests receive `304` with
  an empty body. Health and indexer status responses are marked `no-store`.
- **Migration:** Clients that send `If-None-Match` must reuse their cached
  representation on `304`; clients that do not send validators can continue
  reading response bodies as before.
- **Context:** [PR #20](https://github.com/tetedu/tuitio-backend/pull/20).

### 2026-10-30 — Prometheus metrics endpoint

- **Non-breaking.** Added `GET /metrics` for HTTP request counters, latency,
  in-flight requests, and indexer progress.
- **Migration:** None; this endpoint is for monitoring and does not change
  business API responses.
- **Context:** [PR #21](https://github.com/tetedu/tuitio-backend/pull/21).

## 1.0.0 — OpenAPI version declared 2026-12-04

This is the version currently declared in `/openapi.json`; it is not a tagged
release. Changes merged since that metadata was introduced have not changed
the declared version.

### 2026-12-04 — OpenAPI document

- **Non-breaking.** Added `GET /openapi.json`, a machine-readable OpenAPI 3.1
  contract for the registered API routes. The document declares version
  `1.0.0`.
- **Migration:** None; clients may use the document for discovery or code
  generation.
- **Context:** [PR #22](https://github.com/tetedu/tuitio-backend/pull/22).

### 2026-12-04 — Reconciliation details in indexer status

- **Non-breaking.** `GET /api/indexer` gained `last_reconcile_at` and
  `last_reconcile_repairs` fields.
- **Migration:** None; clients should ignore fields they do not consume.
- **Context:** [PR #27](https://github.com/tetedu/tuitio-backend/pull/27).

### 2026-12-04 — Live activity stream

- **Non-breaking.** Added `GET /api/activity/stream`, an optional
  Server-Sent Events stream whose `data:` frames contain activity JSON.
- **Migration:** None; polling `GET /api/activity` remains available.
- **Context:** [PR #26](https://github.com/tetedu/tuitio-backend/pull/26).

### 2026-12-04 — Request correlation header

- **Non-breaking.** Added `X-Request-Id` to API responses. A client-supplied
  request ID is forwarded; otherwise the server generates one.
- **Migration:** None; clients may use the header to correlate a response
  with server logs.
- **Context:** [PR #24](https://github.com/tetedu/tuitio-backend/pull/24).

### 2026-12-04 — Cursor pagination on list endpoints

- **Breaking.** `GET /api/institutions`, `GET /api/grants`, and
  `GET /api/activity` changed from bare JSON arrays to an object containing
  `items` and `next_cursor`. Lists are now paginated with a default page size
  of 50 and a maximum of 200. Non-integer `limit` values now return `400`
  rather than silently using a fallback; numeric values below 1 or above 200
  are clamped to the supported range.
- **Migration:** Update clients to read `items` instead of a top-level array.
  Follow `next_cursor` until it is empty to retrieve the full result set.
  Send an integer `limit`; do not assume one response contains all
  institutions, grants, or activity.
- **Context:** [PR #23](https://github.com/tetedu/tuitio-backend/pull/23).

### 2026-12-07 — SSE disconnect handling

- **Non-breaking fix.** The activity stream now returns and releases its
  subscription when a client disconnects or a stream write fails.
- **Migration:** None; no event format change.
- **Context:** [PR #42](https://github.com/tetedu/tuitio-backend/pull/42).

### 2026-12-07 — Readiness probe

- **Non-breaking.** Added `GET /readyz`, which reports whether the database is
  reachable and the indexer has made recent progress.
- **Migration:** None for API clients. Deployments may use this endpoint for
  readiness checks; `/healthz` remains the liveness/database check.
- **Context:** [PR #45](https://github.com/tetedu/tuitio-backend/pull/45).

### 2026-12-07 — SSE middleware compatibility

- **Non-breaking fix.** Fixed `GET /api/activity/stream` so events flush
  through the complete middleware chain instead of remaining buffered.
- **Migration:** None; existing SSE clients receive the already-documented
  stream as intended.
- **Context:** [PR #48](https://github.com/tetedu/tuitio-backend/pull/48).

### 2026-12-08 — Settlement queue endpoint

- **Non-breaking.** Added `GET /api/grants/due`, returning currently
  settleable terms in an `{items, as_of}` response. `as_of` can be supplied
  to preview the queue at a specified Unix timestamp.
- **Migration:** None; the endpoint is an optional read-model query.
- **Context:** [PR #49](https://github.com/tetedu/tuitio-backend/pull/49).

### 2026-12-19 — Next-page URLs

- **Non-breaking.** Paginated list responses gained `next_url`, an absolute
  URL that preserves the request's other query parameters while advancing the
  cursor.
- **Migration:** None; existing clients can continue following
  `next_cursor`. Clients may use `next_url` directly.
- **Context:** [PR #168](https://github.com/tetedu/tuitio-backend/pull/168).

### 2026-12-19 — Raw event XDR in activity responses

- **Non-breaking.** Activity objects gained the optional `event_xdr` field
  when raw event XDR is available.
- **Migration:** None; clients should ignore the field unless they need the
  original event representation. It is omitted when unavailable.
- **Context:** [PR #164](https://github.com/tetedu/tuitio-backend/pull/164).

## Changelog maintenance

For future API work, add an `Unreleased` entry with its compatibility
classification, implementation date, migration guidance, and PR link. On an
API release, bump `info.version` in `/openapi.json`, move the entries into a
dated version section, and link each entry to the merged PR.
