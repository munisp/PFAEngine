# Observability — service metrics

PFAEngine services expose Prometheus-compatible metrics through the shared
HTTP layer (`internal/httpsrv`) backed by a small in-tree registry
(`internal/metrics`). The registry is dependency-light on purpose: go.mod
carries no Prometheus client, so the registry implements the minimal
text-exposition surface we need (labelled counters, gauges, fixed-bucket
histograms, atomics only). If the platform later adopts the upstream
Prometheus client, only the registry internals change — instrumentation call
sites and the `/metrics` contract stay the same.

## What is emitted

Per HTTP service (label `service` = the `httpsrv.New(name, …)` name):

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `pfaengine_http_requests_total` | counter | service, route, method, status | requests, status bucketed as 2xx/3xx/4xx/5xx |
| `pfaengine_http_request_duration_seconds` | histogram | service, route, method | latency, buckets 5ms–10s |
| `pfaengine_http_requests_in_flight` | gauge | service | requests being served |

Route labels are derived from the request path with identifier-looking
segments collapsed to `{id}` (numeric IDs, RSA PINs, UUIDs, long tokens) to
bound cardinality, e.g. `/api/v1/members/{id}/balance`. ServeMux patterns
(`r.Pattern`) are preferred when visible, but the middleware wraps the
server handler above the service mux, so sanitized paths are the norm.

## Configuration

| Env var | Default | Effect |
|---|---|---|
| `METRICS_ENABLED` | on | `0`/`false`/`off`/`no` disables mounting + middleware |
| `METRICS_PATH` | `/metrics` | exposition path |

`/metrics` is mounted on the service's root mux next to `/healthz` and
`/readyz` — **outside** tenant and auth middleware, so it requires no
`X-Tenant-ID` or bearer token.

> **Ingress caveat:** like the health probes, `/metrics` must be excluded
> from external ingress at the edge gateway (allowlist only `/api/v1/*`
> publicly) and reachable only from the internal scrape network. It is
> intentionally unauthenticated because Prometheus scrapers do not carry
> tenant claims.

## Wiring

`internal/httpsrv/metrics.go` provides everything; services that construct
their server via `httpsrv.New` get metrics by calling one line after server
construction (or centrally inside `New`):

```go
s := httpsrv.New("member-svc", addr, handler)
s.InstrumentMetrics(nil) // nil → shared httpsrv.MetricsRegistry()
```

Central-wiring snippet for `internal/httpsrv/httpsrv.go` (one line, keeps
`METRICS_ENABLED=off` behaviour byte-identical):

```go
s.srv = &http.Server{ /* …existing… */ }
s.instrumentMetricsDefault() // mounts METRICS_PATH + wraps middleware when enabled
```

Custom registry (tests, isolated scrape):

```go
reg := metrics.NewRegistry()
s := httpsrv.New("svc", addr, handler)
s.InstrumentMetrics(reg)
```

## Sample scrape

```
# HELP pfaengine_http_requests_total HTTP requests by service, route, method and status class.
# TYPE pfaengine_http_requests_total counter
pfaengine_http_requests_total{service="member-svc",route="/api/v1/members/{id}/balance",method="GET",status="2xx"} 41
# HELP pfaengine_http_request_duration_seconds HTTP request latency in seconds by service, route and method.
# TYPE pfaengine_http_request_duration_seconds histogram
pfaengine_http_request_duration_seconds_bucket{service="member-svc",route="/api/v1/members/{id}/balance",method="GET",le="0.005"} 38
pfaengine_http_request_duration_seconds_bucket{service="member-svc",route="/api/v1/members/{id}/balance",method="GET",le="0.01"} 40
pfaengine_http_request_duration_seconds_bucket{service="member-svc",route="/api/v1/members/{id}/balance",method="GET",le="+Inf"} 41
pfaengine_http_request_duration_seconds_sum{service="member-svc",route="/api/v1/members/{id}/balance",method="GET"} 0.017
pfaengine_http_request_duration_seconds_count{service="member-svc",route="/api/v1/members/{id}/balance",method="GET"} 41
# HELP pfaengine_http_requests_in_flight HTTP requests currently being served.
# TYPE pfaengine_http_requests_in_flight gauge
pfaengine_http_requests_in_flight{service="member-svc"} 0
```
