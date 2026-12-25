# Backend incident response runbook

Use this runbook for the Render-hosted API and indexer. It covers diagnosis and
recovery; it is not a substitute for preserving database backups or for
investigating data-integrity and security incidents.

## Initial triage

Set `API_URL` to the Render API service URL. Check the API's liveness,
readiness, indexer progress, and Prometheus endpoint directly:

```sh
curl -i "$API_URL/healthz"
curl -i "$API_URL/readyz"
curl -fsS "$API_URL/api/indexer"
curl -fsS "$API_URL/metrics"
```

- `/healthz` checks that the process and database are available.
- `/readyz` also checks that the indexer has made recent progress. Its default
  freshness limit is 120 seconds (`READINESS_MAX_STALE_SECONDS`).
- `/api/indexer` reports cursor, chain tip, lag, staleness, skipped history, and
  the last reconciliation.
- `/metrics` exposes HTTP request totals, in-flight requests, request latency,
  indexer lag, and last indexer progress. It does not expose Go heap or
  container-memory metrics. Scrape the API directly; counters are
  process-local and the proxy does not aggregate them.

If requests pass through the canary proxy, set `PROXY_URL` to its URL and check
its local liveness and rollout state separately:

```sh
curl -i "$PROXY_URL/healthz"
curl -fsS "$PROXY_URL/canary/status"
```

The proxy's `/healthz` only checks the proxy process; it does not probe the
API or database.

In the Render Dashboard, inspect the service's **Events**, **Logs**, and
**Metrics** for the same UTC time window. The API emits structured logs; HTTP
request logs include `method`, `path`, `status`, `duration_ms`, and
`request_id`. Use the response's `X-Request-Id` header to find a specific
request in the logs.

## Database connection loss

### Symptoms

- `/healthz` returns `503` with `database unavailable`; `/readyz` may return
  `503` with the same reason.
- Database-backed requests fail or return `500`.
- Startup logs contain `database not ready, retrying` followed by
  `store connect failed`, or errors such as a DNS lookup failure, connection
  refusal, authentication failure, or connection timeout.

### Diagnostics

1. Check Render Postgres **Events** and status. Confirm it is available and in
   the same region as the API.
2. Compare the API's `DATABASE_URL` reference with the database's internal
   connection string. Do not copy the password into logs, tickets, or chat.
3. Check whether the database is waking, restarting, out of connections, or
   deleted. Free Render Postgres databases expire 30 days after creation.
4. If the service is running, check Render's database connection metrics and
   the exact sanitized connection error. The API pool defaults to four
   connections per process (`DB_MAX_CONNS`).

### Resolution

- For a waking or restarting database, allow the configured
  `DB_CONNECT_MAX_WAIT_SECONDS` startup retry to finish; it defaults to 60
  seconds. Resolve the platform or network issue if the retry expires.
- For an incorrect URL or credentials, restore the database reference in the
  Render Blueprint or dashboard, then redeploy/restart the API.
- For connection exhaustion, identify the clients or replicas consuming
  connections before changing `DB_MAX_CONNS`. Keep the total across all API
  instances within the database's limit.
- If a database was deleted, follow the
  [database recovery procedure](../../README.md#recovering-the-demo-database).
  Take or restore a backup where available. If rebuilding, the indexer can
  backfill only events still retained by the RPC; `cmd/reconcile` can rebuild
  current contract state but cannot recreate expired historical activity.

### Escalation

Escalate a persistent outage to the Render Postgres owner/administrator and
Render Support. Include the database and service IDs, region, UTC timestamps,
deployment ID, and sanitized error text. Escalate data loss or unexpected
database changes to the backend maintainers before attempting a rebuild.

## Soroban RPC endpoint unreachable

### Symptoms

- Logs repeatedly show `indexer latest ledger` or `indexer get events` errors.
- `/healthz` can remain healthy because the API and database still work, while
  `/readyz` becomes `503` with `indexer stale` after the configured freshness
  limit.
- `/api/indexer` stops updating and the lag/progress metrics stop changing.

### Diagnostics

1. Check Render logs for DNS, TLS, timeout, HTTP status, authentication, and
   rate-limit errors. Confirm `SOROBAN_RPC_URL` points to the same Stellar
   network as the configured contracts.
2. From an environment that can reach the endpoint, probe the JSON-RPC
   `getLatestLedger` method:

   ```sh
   curl --fail-with-body --silent --show-error \
     -H 'Content-Type: application/json' \
     --data '{"jsonrpc":"2.0","id":1,"method":"getLatestLedger","params":{}}' \
     "$SOROBAN_RPC_URL"
   ```

3. Check the RPC provider's status page, quotas, and credentials. If the URL
   contains a token, do not paste it into incident notes or share the command
   output unredacted.
4. Check whether the RPC has reported a retention-window error. The indexer
   logs `indexer cursor outside retention window; skipping forward` when its
   cursor is older than the endpoint's retained history.

### Resolution

- Restore connectivity, quota, credentials, or DNS at the RPC provider. If
  switching endpoints, use one on the same network and verify the configured
  contract addresses before changing `SOROBAN_RPC_URL`.
- The indexer polls again on its normal cadence; confirm `/api/indexer` starts
  updating before restarting the service.
- If the retention window was exceeded, check `last_gap_from`, `last_gap_to`,
  and `last_reconcile_at` in `/api/indexer`. The service records the gap and
  triggers reconciliation automatically. Confirm reconciliation completed;
  investigate any activity-history gap separately.

### Escalation

Escalate endpoint-wide or quota issues to the RPC provider with UTC timestamps,
HTTP status, and request/error details, with credentials redacted. Escalate
persistent progress failures or unreconciled gaps to the backend maintainers
with the cursor, chain tip, gap range, and reconciliation fields.

## Indexer stalled or read model stale

### Symptoms

- `/readyz` returns `503` with `indexer has not synced yet` or `indexer stale`.
- `updated_at` and `stale_seconds` in `/api/indexer` keep aging, or
  `cursor_ledger` stops advancing while `chain_tip` increases.
- `tuitio_indexer_last_progress_unix_seconds` stops changing or lag rises.

### Diagnostics

1. Compare `cursor_ledger`, `chain_tip`, `lag_ledgers`, `updated_at`, and
   `stale_seconds` from `/api/indexer`. A healthy indexer can have no new
   contract events; it should still record progress as it polls.
2. Check logs for `indexer read cursor`, `indexer get events`,
   `indexer apply events`, `indexer record progress`, or
   `indexer record activity`. Use the error to distinguish database failures
   from RPC failures.
3. Check `INDEXER_ENABLED`. A canary API sharing the production database must
   have this set to `false`; the stable instance should be the one running the
   indexer.
4. Check the `last_gap_*` and `last_reconcile_*` fields. A cursor beyond RPC
   retention is handled as a skipped-history gap, not as ordinary lag.

### Resolution

- Resolve the underlying database or RPC failure first; restarting alone will
  not fix a dependency outage.
- If the process is healthy and the cursor is unchanged, wait for the next
  poll and check logs before intervening. The default poll interval is 10
  seconds.
- A controlled service restart is safe for an otherwise wedged process: event
  application and cursor advancement commit together, so a replay is
  idempotent.
- For a recorded history gap, verify the automatic reconciliation. If it did
  not run or failed, run `go run ./cmd/reconcile -dry-run` first from a trusted
  operator environment with the correct database, RPC, and contract
  configuration. Review the report, then run `go run ./cmd/reconcile` to apply
  repairs. Do not rewind the cursor manually.

### Escalation

Escalate if progress does not resume after dependencies recover, reconciliation
fails, or authoritative contract state still differs from the read model.
Provide the UTC incident window, deployment ID, cursor/chain-tip values, gap
range, relevant error logs, and reconciliation report.

## High HTTP error rate

### Symptoms

- Users report failed API calls or elevated latency.
- `tuitio_http_requests_total` shows increasing 5xx responses, and request
  duration or in-flight request metrics rise.
- Render logs show HTTP requests with `status` 500 or 503, or errors from a
  specific handler.

### Diagnostics

1. Check `/metrics` and compare the 5xx counters over time. The counters are
   process-local and cumulative. If Prometheus scrapes the endpoint, a
   five-minute 5xx ratio is:

   ```promql
   sum(rate(tuitio_http_requests_total{code=~"5.."}[5m]))
   /
   sum(rate(tuitio_http_requests_total[5m]))
   ```

2. In Render Logs, group failures by `path`, `status`, and `request_id`. Check
   whether errors affect all routes or only routes depending on the database,
   indexer data, or one upstream.
3. Check `/healthz`, `/readyz`, `/api/indexer`, and database/RPC status to
   separate application errors from dependency failures.
4. If traffic passes through the canary proxy, inspect
   `/canary/status`. It reports stable/canary 5xx rates and whether the proxy
   has already rolled traffic back.

### Resolution

- Fix the failing dependency or configuration identified in logs; verify
  health and error counters after the change.
- If a canary is responsible, the proxy automatically stops sending it
  traffic when its rolling 5xx rate exceeds stable's baseline plus the
  configured tolerance. Confirm `state` is `rolled_back`; this stops traffic
  but does not revert the candidate deployment. Set
  `CANARY_TRAFFIC_PERCENT=0` or clear `CANARY_UPSTREAM_URL` if an immediate
  manual disable is needed. The rollback state is process-local: persistently
  disable the canary before restarting the proxy, or a restart can resume
  traffic to the configured candidate.
- If errors began after a production deploy and affect stable traffic, roll
  back to the last known-good Render deployment, then verify the health
  endpoints and metrics.

### Escalation

Escalate sustained 5xxs, errors without a clear dependency cause, or repeated
rollback events to the backend maintainers. Include affected routes, UTC
window, deployment IDs, request IDs, status counts, and sanitized logs.

## Memory exhaustion

### Symptoms

- Render reports an instance restart, termination, or memory limit event;
  logs stop abruptly or the process repeatedly restarts.
- Requests time out or fail while the service is restarting. Exit status 137
  can indicate a kill, but confirm the cause in Render Events.
- `/metrics` may show sustained high in-flight requests, but it does not
  report heap usage or container memory.

### Diagnostics

1. Use Render **Metrics** and **Events** to confirm memory reached the
   instance's limit and identify the affected instance and deployment.
2. Compare memory growth with deploys, request volume, `tuitio_http_requests_in_flight`,
   long-lived `/api/activity/stream` connections, and the time of failures.
3. Check whether the incident coincides with unusually large traffic, repeated
   client retries, or a new release. Preserve the relevant logs before a
   restart if possible.
4. Remember the service runs both the API and indexer by default. Do not scale
   out API replicas without ensuring only one instance has
   `INDEXER_ENABLED=true`; multiple indexers against the same database are not
   the recovery strategy.

### Resolution

- Reduce or pause the traffic source causing the pressure; stop runaway client
  retries and close unnecessary long-lived streams.
- If the problem started with a release, roll back to the last known-good
  deployment and verify memory and health metrics.
- If load is expected and the service is otherwise healthy, move to a plan
  with more memory. Scale only with an explicit single-indexer design.
- If memory continues to rise without a traffic explanation, preserve the
  deployment ID and logs and escalate for a code-level investigation. Do not
  claim a heap profile is available: the service does not currently expose
  pprof or process-memory metrics.

### Escalation

Escalate repeated OOMs, unexplained memory growth, or data loss during
restarts to the backend maintainers. Contact Render Support if platform
metrics or instance events indicate a platform-side failure. Include instance
and deployment IDs, plan, UTC timestamps, memory graph, traffic/in-flight
metrics, and relevant logs.

## Incident handoff and escalation

The repository does not define a 24/7 on-call rota. Escalate operational
incidents to the backend maintainers through the repository's normal
maintainer channel; involve Render or the RPC provider when their service is
the failing dependency. Use [SECURITY.md](../../SECURITY.md) for suspected
credential exposure or security incidents, not a public issue.

For every handoff, include:

- Impact, start time, and current status in UTC.
- Render service/database IDs, region, and deployment ID.
- Affected endpoint(s), HTTP status, and `X-Request-Id` values where available.
- Sanitized logs, `/api/indexer` output, and relevant metrics.
- Actions already attempted and their result.

Never include database URLs, RPC tokens, API keys, or other credentials in
public issues or incident reports.
