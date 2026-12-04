# Metric Analysis

Metric analysis is a stable optional Phase 2 feature. It adds a fourth
post-deploy gate after target health, smoke tests, and step execution errors.
It is disabled by default so the v1 path remains observability-free. Set
`ROLLOPS_ANALYSIS=1` on the daemon (or one-shot CLI via the shared boot path)
to evaluate `spec.analysis`. Without that flag the YAML block is captured and
ignored.

## Contract

Analysis lives under `spec.analysis`:

```yaml
analysis:
  provider: prometheus
  address: http://prometheus.monitoring:9090
  interval: 30s
  count: 5
  failureLimit: 1
  metrics:
    - name: errorRate
      query: 'sum(rate(http_requests_total{job="api",code=~"5.."}[1m])) / sum(rate(http_requests_total{job="api"}[1m]))'
    - name: p99
      query: 'histogram_quantile(0.99, sum(rate(http_request_duration_seconds_bucket{job="api"}[1m])) by (le)) * 1000'
  condition: 'errorRate < 0.05 && p99 < 500'
```

Fields:

- `provider`: currently `prometheus`.
- `address`: provider endpoint. Required for Prometheus.
- `metrics`: named scalar queries. Names become CEL variables.
  - `aggregation` (optional): `max` | `min` | `sum` | `any`. Required when a
    query returns more than one series. Without it, a multi-series vector fails
    closed — Prometheus does not guarantee series order, and gating on an
    arbitrary first sample can promote while one label value is fully broken.
    Prefer narrowing the PromQL (`max by (...)`, `sum(...)`) when a single
    series is what you mean; set `aggregation` when a multi-series vector is
    intentional (`max` is the safe default for a "badness" metric).
- `condition`: CEL boolean expression over metric names. `true` means healthy.
- `interval`: Go duration between measurements.
- `count`: number of measurements. Defaults to one.
- `failureLimit`: consecutive non-passing samples tolerated during a run.

Malformed providers, missing Prometheus addresses, bad durations, invalid metric
conditions, unknown aggregations, and non-boolean CEL conditions fail during
config load.

## Rollback Behavior

Metric analysis only runs when the engine is configured with metric analysis.
When enabled:

- A passing analysis lets the rollout promote after the other checks pass.
- A measured threshold breach can trigger auto-rollback when
  `rollback.auto: true`.
- Empty, non-finite, or unavailable samples are inconclusive. A healthy sample
  can clear a transient gap within the failure limit. If evidence remains
  incomplete, the rollout stays in `verifying` and can be checked again.
- Promotion and rollback history preserve the analysis outcome in the note.

A measured failure also keeps the rollout in `verifying` when auto-rollback
is disabled.

## Provider Boundary

`internal/analysis.MetricsProvider` is the provider seam:

```go
type MetricsProvider interface {
    Query(ctx context.Context, query string) (float64, error)
}
```

Prometheus is the first supported provider. Other observability providers should
implement that interface rather than coupling the engine to a vendor SDK.

## Pluggable providers (metricprovider plugins)

Prometheus is built in. Any other backend — Datadog, CloudWatch, a custom
metrics service — ships as a **metricprovider plugin**: a gRPC plugin declaring
the `metricprovider` capability with a `query_metric` tool that resolves a
provider-specific query string to one scalar. Point the analysis block at the
plugin binary instead of a built-in provider:

```yaml
analysis:
  provider: datadog            # informational; the plugin is the backend
  plugin: /usr/local/lib/rollops/plugins/datadog
  sha256: 4f5a…               # required pin
  metrics:
    - name: errorRate
      query: "avg:trace.http.request.errors{service:checkout}.as_rate()"
  condition: "errorRate < 0.05"
  count: 3
  interval: 30s
```

The plugin is launched per analysis run, sha256-verified, and validated against
the plugin safety policy, exactly like target / feature-flag / traffic-router
plugins. Install one from the marketplace (`rollops plugin install datadog`).

Authoring is one method:

```go
func main() {
	plugin.ServeMetricProvider("klarlabs/datadog", version, Provider{}, plugin.Safety{
		NetworkHosts: []string{"api.datadoghq.com:443"},
		EnvVars:      []string{"DD_API_KEY", "DD_APP_KEY"},
		RiskClass:    plugin.RiskPassive, // reads only
	})
}
```
