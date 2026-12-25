# Troubleshooting

This guide covers common local setup and self-hosted runtime problems. The API
loads configuration from environment variables (see [.env.example](../.env.example));
database schema setup runs automatically when the service connects.

## Database connection refused

**Typical error**

```text
store connect failed: failed to connect to `...`: connection refused
```

**Cause**

Postgres is not listening at the host and port in `DATABASE_URL`, the URL points
at the wrong network interface, or the database has not finished starting.

**Fix**

1. Start Postgres and confirm that it accepts connections:

   ```sh
   pg_isready -h localhost -p 5432
   ```

2. Check `DATABASE_URL` in the API process environment. For local Postgres, a
   typical value is
   `postgres://user:pass@localhost:5432/tuitio?sslmode=disable`.
3. Verify the database name, user, password, port, and SSL mode by connecting
   with `psql` using the same URL:

   ```sh
   psql "$DATABASE_URL" -c 'SELECT 1'
   ```

4. If the database and service run in separate containers, use the database
   service name rather than `localhost`. `localhost` inside a container refers
   to that container itself.
5. On deployments that start the service before Postgres is ready, keep
   `DB_CONNECT_MAX_WAIT_SECONDS` positive (default `60`). It retries startup
   connections; it cannot fix a wrong URL or an unavailable database.

## Soroban RPC timeout

**Typical error**

```text
indexer get events: post getEvents: Post "https://...": context deadline exceeded
```

or the indexer repeatedly reports a `getLatestLedger` transport error.

**Cause**

The configured RPC URL is unreachable or slow, DNS/TLS/network access is
failing, or the RPC provider is rate-limiting or temporarily unavailable. The
RPC client has a 30-second request timeout.

**Fix**

1. Check that `SOROBAN_RPC_URL` is the provider's JSON-RPC endpoint, not a
   dashboard or explorer URL.
2. From the service host, check DNS and HTTPS connectivity:

   ```sh
   curl -i --max-time 35 "$SOROBAN_RPC_URL"
   ```

   A JSON-RPC endpoint may return an HTTP error to this GET request; this check
   is for basic network/TLS reachability, not RPC correctness.
3. Check the provider's status page, rate limits, and allowed source IPs. Avoid
   deploying multiple indexers against a low-quota endpoint.
4. Once connectivity recovers, the indexer retries on subsequent polls. Check
   `GET /api/indexer` for progress and `GET /readyz` for freshness. If it
   reports a skipped history gap, review the gap and reconciliation status in
   `/api/indexer`.

## Schema or migration failure

**Typical error**

```text
store connect failed: <Postgres error while creating or altering a table>
```

The service creates and updates its read-model schema during startup. The
underlying Postgres error identifies the failed statement or permission.

**Cause**

The database user lacks permission to create or alter tables/indexes, the
database is read-only, storage is exhausted, or a previous/manual schema change
conflicts with the expected schema.

**Fix**

1. Read the Postgres error immediately following `store connect failed` in the
   service logs.
2. Verify the target database is writable and has free space:

   ```sh
   psql "$DATABASE_URL" -c 'SELECT current_database(), current_user, pg_is_in_recovery()'
   psql "$DATABASE_URL" -c 'SELECT pg_database_size(current_database())'
   ```

3. Grant the configured application user the required schema/table/index
   privileges, or connect with the intended migration-capable owner.
4. Check for manual table or column changes before attempting to alter the
   schema. Back up production data and correct the specific conflict; do not
   drop the read model as a generic fix. It can be rebuilt from chain state,
   but only after confirming the contracts and deployment settings.
5. Restart the service and verify `/healthz`, `/readyz`, and `/api/indexer`.

## Test reports that a port is already in use

**Typical error**

```text
listen tcp 127.0.0.1:9876: bind: address already in use
```

Embedded Postgres tests bind local ports (for example `9876`, `9877`, and
`9878`). A parallel test process or a stale test process may already own the
port.

**Fix**

1. Check which process owns the port before stopping anything:

   ```sh
   ss -ltnp | grep ':9876'
   ```

2. If another test run is using it, let that run finish and avoid launching
   overlapping copies of the same package tests.
3. If an abandoned process is confirmed, stop that specific process using its
   PID, then rerun the failing package. Do not terminate an unrelated service
   that happens to own the port.
4. If collisions are routine in your development environment, change the
   affected test helper's embedded-Postgres port to a free port and keep the
   test packages' configured ports distinct.

## Browser reports a CORS error

**Typical browser message**

```text
Access to fetch at 'https://api.example.com/...' from origin
'https://app.example.com' has been blocked by CORS policy
```

**Cause**

The frontend's exact origin is absent from `ALLOWED_ORIGINS`, or a preflight
request is being sent from an origin that is not configured. Origins include
the scheme and optional port; paths and trailing slashes are not part of an
origin.

**Fix**

1. In the browser console, copy the frontend origin, such as
   `https://app.example.com` (not the full page URL).
2. Set `ALLOWED_ORIGINS` on the API service to a comma-separated list of exact
   origins, for example:

   ```text
   ALLOWED_ORIGINS=https://app.example.com,http://localhost:3000
   ```

3. Do not include a path or trailing slash, and do not use `*`. Restart or
   redeploy the API after changing the environment.
4. Retry the request. The API currently allows `GET` and `OPTIONS`; browser
   preflight requests from configured origins receive a `204` response.

With `ALLOWED_ORIGINS` unset, no cross-origin headers are emitted; same-origin
requests continue to work.
