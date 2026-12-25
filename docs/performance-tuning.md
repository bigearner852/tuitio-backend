# Performance tuning for self-hosted deployments

Tune against your own database size, CPU quota, and Soroban RPC service. Change
one setting at a time, keep the same workload, and compare request throughput,
HTTP p50/p95 latency, indexer lag, and database CPU/connections. A faster
synthetic query is not a win if it increases indexer lag or exhausts the
database connection budget.

## Starting points

| Setting | Default / initial value | What it controls |
|---|---:|---|
| `DB_MAX_CONNS` | `4` | Maximum Postgres connections in this process's pool |
| `DB_MAX_CONN_LIFETIME_SECONDS` | `3600` | How long a pooled connection may be reused |
| `POLL_SECONDS` | `10` | Delay between event-indexer polls after each completed poll |
| `GOMAXPROCS` | Go runtime default | Maximum simultaneously executing Go threads |
| `GOGC` | Go runtime default (`100`) | Heap growth target that triggers garbage collection |
| `shared_buffers` | PostgreSQL default | Shared Postgres page cache |
| `work_mem` | PostgreSQL default | Memory available to each sort/hash operation |

These are starting points, not universal targets. In particular, total
Postgres connections must account for every API replica, indexer, migration,
and other application sharing the database.

## Establish a baseline

The store package has benchmarks for the indexed grants and institutions list
queries and the aggregate stats query. They seed 5,000 grants and 5,000
institutions where relevant, then time the query itself against embedded
Postgres:

```sh
go test ./internal/store -run '^$' \
  -bench 'Benchmark(GrantsPageFilteredBySponsor|GrantsPageFilteredByStatus|InstitutionsPage|Stats)$' \
  -benchmem -count=5
```

One baseline run in the repository development environment (Linux/amd64,
Intel Xeon Platinum 8573C, embedded Postgres 17) produced:

| Benchmark | Time/op | Approx. serial operations/sec |
|---|---:|---:|
| Grants page filtered by sponsor | 295.8 us | 3,381 |
| Grants page filtered by status | 2.293 ms | 436 |
| Institutions page | 133.4 us | 7,496 |
| Stats aggregate | 808.3 us | 1,237 |

These are query microbenchmarks, not end-to-end HTTP throughput or a
before/after claim for a particular tuning change. Results vary substantially
with storage, CPU limits, cache warmth, and Postgres version. Preserve the full
benchmark output as the baseline for your deployment.

For production latency and capacity, run the same fixed request mix before and
after a change. For example, with `hey` installed and your service running:

```sh
hey -z 2m -c 16 'https://your-host/api/grants?limit=50&status=active'
```

Record requests/sec and the latency distribution from the load generator, and
compare it with Postgres CPU, active connections, and the service's indexer
`lag_ledgers`. Do not run load tests against the public demo.

## Database connection pool

`DB_MAX_CONNS` controls the per-process pool. Increase it only when requests
are waiting for connections and Postgres has CPU and connection headroom.
More connections can increase context switching and memory use without
improving throughput.

```sh
DB_MAX_CONNS=2 go run ./cmd/api
DB_MAX_CONNS=4 go run ./cmd/api
DB_MAX_CONNS=8 go run ./cmd/api
```

Run the same load-generator command and concurrency for each value. Compare
throughput and p95 latency, plus the pool's active/idle connections and
Postgres CPU. Select the smallest pool that sustains the target load without a
growing wait queue. Sum the pool maximum across all replicas before comparing
it to the database's connection limit. `DB_MAX_CONN_LIFETIME_SECONDS` controls
connection recycling, not query capacity; lower it only to work around
infrastructure that expires idle connections.

## PostgreSQL memory settings

`shared_buffers` is a server-wide cache; `work_mem` is a per-operation budget
and a query can use it more than once. Start with PostgreSQL's defaults, review
the host's RAM and current `EXPLAIN (ANALYZE, BUFFERS)` output, and change one
setting at a time during a restart window. For example, on a dedicated host
with enough memory:

For example, after sizing the settings for the host:

```sql
ALTER SYSTEM SET shared_buffers = '512MB';
ALTER SYSTEM SET work_mem = '4MB';
```

These are example values, not targets. PostgreSQL requires a restart for
`shared_buffers`; `work_mem` can be reloaded. Then repeat the same query
benchmarks and production request mix.
Compare query latency and buffer reads for `shared_buffers`, and sort/hash
spills, query latency, and total memory use for `work_mem`. Avoid raising
`work_mem` globally based on one query: concurrent queries can each consume it
multiple times.

## Go CPU and garbage collection

Go honors container CPU limits by default on current supported releases. Set
`GOMAXPROCS` only when measurements show a reason to override that behavior.
Compare the same tests under fixed CPU limits:

```sh
GOMAXPROCS=1 go test ./internal/store -run '^$' -bench 'Benchmark(GrantsPageFilteredBySponsor|Stats)$' -benchmem -count=5
GOMAXPROCS=2 go test ./internal/store -run '^$' -bench 'Benchmark(GrantsPageFilteredBySponsor|Stats)$' -benchmem -count=5
GOMAXPROCS=4 go test ./internal/store -run '^$' -bench 'Benchmark(GrantsPageFilteredBySponsor|Stats)$' -benchmem -count=5
```

The store benchmarks are database-bound, so they may show little change as
`GOMAXPROCS` rises. Also profile a representative API workload before
concluding that CPU is the bottleneck.

`GOGC` trades CPU spent collecting for heap size. The default is `100`; compare
it with a more relaxed target only while monitoring peak heap and container
memory:

```sh
GOGC=100 go test ./internal/store -run '^$' -bench 'Benchmark(GrantsPageFilteredBySponsor|Stats)$' -benchmem -count=5
GOGC=200 go test ./internal/store -run '^$' -bench 'Benchmark(GrantsPageFilteredBySponsor|Stats)$' -benchmem -count=5
```

Compare `ns/op`, `B/op`, and `allocs/op`; for the live service, include CPU,
heap, GC pause/cycle metrics, and p95 latency. Do not set `GOGC=off` on a
long-running service without a strict memory limit and a controlled test.

## Indexer polling interval

`POLL_SECONDS` defaults to `10` and is a delay after a poll completes, not a
fixed-rate scheduler. A shorter interval can reduce the time before newly
closed ledgers are observed, but it does not make the RPC return faster; too
short an interval adds idle RPC traffic and can encounter provider rate limits.
A longer interval reduces idle polling while increasing the possible
observation delay.

Compare values such as `5`, `10`, and `20` seconds on a private test deployment
with a stable RPC endpoint. Track `lag_ledgers`, time from event submission to
indexing, RPC request rate/latency/errors, and database write load. Use a
period that keeps the observed lag within your service objective while
leaving headroom for RPC latency and retries. Keep
`READINESS_MAX_STALE_SECONDS` above the poll interval plus expected RPC and
database delays, or readiness checks can flap.

## Repeatable comparison checklist

1. Use the same dataset, request mix, concurrency, duration, and host limits.
2. Warm caches consistently; run at least five benchmark samples and compare
   medians, not the fastest sample.
3. Change only one knob between baseline and candidate runs.
4. Record throughput, p50/p95 latency, Postgres CPU/connections, process CPU
   and memory, and indexer lag.
5. Keep the change only if the target metric improves without violating memory,
   database-connection, RPC-rate, or freshness limits.
