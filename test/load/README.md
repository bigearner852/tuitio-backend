# API load tests

Install k6, start the API, then run:

```sh
k6 run -e BASE_URL=http://localhost:8080 test/load/api.js
```

Tune sustained throughput and the burst ceiling:

```sh
k6 run -e SUSTAINED_RPS=50 -e BURST_RPS=150 -e DURATION=5m test/load/api.js
```

The script exercises grants list/detail, activity, and stats. Record k6's
`http_req_duration` p50/p95/p99 and the arrival rate immediately below the
point where `http_req_failed` exceeds 1% as the baseline for a release.
