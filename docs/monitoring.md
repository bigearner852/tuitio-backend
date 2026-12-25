# Monitoring and alerts

The API exposes Prometheus metrics at `/metrics`. The alert rules in
[`ops/prometheus/alerts.yml`](../ops/prometheus/alerts.yml) cover:

- No successful indexer progress update for more than five minutes.
- HTTP 5xx error rate above 1%, sustained for five minutes.
- Database pool utilization at or above 90%, sustained for five minutes.
- A failed or missing external probe of `/readyz`.

The indexer and database alerts use the service's own metrics. The readiness
rule needs a Prometheus Blackbox Exporter probe because a process cannot report
its own unavailability. Configure scrape jobs similar to these in a
Prometheus-compatible agent (for example Grafana Alloy) that sends metrics to
Grafana Cloud:

```yaml
scrape_configs:
  - job_name: tuitio-backend
    scheme: https
    metrics_path: /metrics
    static_configs:
      - targets: ["YOUR_TUITIO_HOST:443"]

  - job_name: tuitio-readyz
    metrics_path: /probe
    params:
      module: [http_2xx]
    static_configs:
      - targets: ["https://YOUR_TUITIO_HOST/readyz"]
    relabel_configs:
      - source_labels: [__address__]
        target_label: __param_target
      - source_labels: [__param_target]
        target_label: instance
      - target_label: __address__
        replacement: BLACKBOX_EXPORTER_HOST:9115
```

Replace the placeholders with the deployed service hostname and an address for
a reachable Blackbox Exporter. Configure the agent's Prometheus remote-write
credentials from **Connections → Access Policies**. In Grafana Cloud, create
the alert rules from the expressions in `ops/prometheus/alerts.yml` using the
Prometheus data source, then add a notification contact point under
**Alerting → Contact points** (for example, email or PagerDuty). Add a
notification policy matching `service=tuitio-backend` and routing to that
contact point. For PagerDuty, use its Grafana integration key in the PagerDuty
contact point; the PagerDuty free plan can receive the resulting alerts.

Verify setup by checking that `up{job="tuitio-backend"}` and
`probe_success{job="tuitio-readyz"}` are present in Grafana Explore, then use
Grafana's test notification action to verify delivery.
