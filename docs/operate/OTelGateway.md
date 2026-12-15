---
title: Tenant OTel Gateway
parent: Operate & Manage
nav_order: 10
---

# Tenant-scoped OpenTelemetry gateway

The `splunk-enterprise` Helm chart can deploy a thin, stateless OpenTelemetry Collector (Splunk
distribution) into a tenant namespace. It is the single interface between that tenant's Splunk
workloads and the observability backend (Splunk Observability Cloud, Prometheus, or any OTLP/HTTP
endpoint). This is plain Helm; no OpenTelemetry operator is required or installed.

This is unrelated to [Splunk Operator Telemetry](Telemetry.md), which reports SOK usage.

## What it does

```
Spotlight / OTLP senders --> otel-gateway --> exporters (debug, prometheus, signalfx, otlphttp, otlp)
                              memory_limiter -> [filter/deny] -> k8sattributes -> resource/tenant -> batch
```

- Receives OTLP (gRPC `4317`, HTTP `4318`). Metrics pipeline only.
- Enriches telemetry with Kubernetes metadata via the `k8sattributes` processor (see below).
- Stamps the tenant on every resource (`tenant.id` by default, action `upsert`), so a sender can
  never override its tenant.
- Optionally drops metrics whose names match `otelGateway.filter.denyMetricNames`.
- Does no other processing; it is stateless and safe to scale horizontally.

## Enable

The gateway is disabled by default. At least one exporter must be enabled. The `debug` exporter is
enabled by default but can be disabled; `prometheus`, `signalfx`, `otlphttp`, and `otlp` are opt-in.
The image is `quay.io/signalfx/splunk-otel-collector`, pinned to `0.165.1` (override with
`otelGateway.image.tag` to upgrade).

```bash
helm upgrade --install tenant1 helm-chart/splunk-enterprise -n tenant1 \
  --set splunk-operator.enabled=false \
  --set otelGateway.enabled=true
```

The collector's exporters use TLS by default. As such the gRPC/HTTP endpoints must support TLS and present a 
certificate that is trusted by the collector. It is also important to note that leaving `authorizationSecret.name` 
only disabled the authentication header, it does not disable TLS.

### Upgrade an existing release

When enabling the gateway on an existing release, use
`--reset-then-reuse-values` so Helm loads the new chart defaults and then reapplies
the existing release values. This supplies the gateway's nested defaults when
setting only `otelGateway.enabled`.

```bash
helm upgrade tenant1 helm-chart/splunk-enterprise -n tenant1 \
  --reset-then-reuse-values \
  --set otelGateway.enabled=true
```

## Kubernetes metadata (k8sattributes)

Enabled by default (`otelGateway.k8sattributes.enabled`). It adds `k8s.pod.name`, `k8s.pod.uid`,
`k8s.namespace.name`, `k8s.node.name`, `k8s.deployment.name`, `k8s.statefulset.name` and
`k8s.daemonset.name` to telemetry from pods in the tenant namespace. Add pod labels or annotations
with `extractLabels` / `extractAnnotations`.

Senders are matched to pods by the `k8s.pod.uid` resource attribute, then `k8s.pod.ip`, then the
connection source address.

To stay tenant scoped the gateway receives a **namespaced** `Role` (get/list/watch on `pods` and
`replicasets` only) bound to its own ServiceAccount, and the processor watches only the gateway's
namespace. No `ClusterRole` is created. As a result, namespace and node labels/annotations are not
available. Disabling `k8sattributes` removes the Role and stops mounting the service account token.

Key values (see `helm-chart/splunk-enterprise/values.yaml` for all):

| Value | Purpose |
|---|---|
| `otelGateway.tenant` | Tenant stamped on telemetry. Defaults to the namespace. Lowercase letters, digits, hyphens. Keep identical to the tenant configured on the Splunk stack. |
| `otelGateway.tenantAttributeKey` | Resource attribute carrying the tenant. Default `tenant.id`. |
| `otelGateway.image.tag` | Splunk OTel Collector release. Default `0.165.1`. |
| `otelGateway.k8sattributes.*` | Kubernetes metadata enrichment (default on, namespaced RBAC). |
| `otelGateway.filter.denyMetricNames` | List of regular expressions of metric names to drop. |
| `otelGateway.exporters.*` | `debug` (default on, verbosity basic, can be disabled), `prometheus`, `signalfx`, `otlphttp`, and `otlp` (all others default off). |
| `otelGateway.networkPolicy.enabled` | Restrict ingress to pods in the tenant namespace. Enabled by default; set to `false` only when another network boundary enforces tenant isolation. |

When the prometheus exporter is enabled and `otelGateway.replicaCount` is greater than `1` the Prometheus scrape must be configured for each gateway
pod endpoint separately. Scraping the `ClusterIP` as a single target will result in only one replica being
reached per scrape so any data held by the others will be missed.

The gateway NetworkPolicy is enabled by default so only pods in its namespace can send telemetry to
the tenant gateway. Configure `otelGateway.networkPolicy.additionalIngressFrom` to allow additional
peer selectors when needed. Set `otelGateway.networkPolicy.enabled=false` only if an equivalent
network control already limits who can reach the gateway.

Both OTLP exporters require an endpoint when enabled. `otlphttp.endpoint` is an OTLP/HTTP URL;
`otlp.endpoint` is the OTLP/gRPC `host:port`. Either exporter can read the complete Authorization
header value from a Kubernetes Secret using its `authorizationSecret` setting. Sink credentials are
passed as environment variables and never appear in the rendered ConfigMap. Changing the rendered
collector config rolls the pods automatically.

The default `debug` exporter is configured for basic verbosity. If greater detail is required or specific
metrics need to be inspected at runtime the debug verbosity can be increased to `detailed` which will result
in metric information being logged. `detailed` verbosity will apply to all incoming metrics that the
collector receives.

For example, enable OTLP/gRPC and provide a Secret containing the full Authorization header value:

```bash
helm upgrade --install tenant1 helm-chart/splunk-enterprise -n tenant1 \
  --set splunk-operator.enabled=false \
  --set otelGateway.enabled=true \
  --set otelGateway.exporters.otlp.enabled=true \
  --set otelGateway.exporters.otlp.endpoint=otel-backend:4317 \
  --set otelGateway.exporters.otlp.authorizationSecret.name=otlp-auth
```

Leave `authorizationSecret.name` empty for an unauthenticated OTLP/gRPC endpoint. The Secret key
defaults to `authorization`; override `otelGateway.exporters.otlp.authorizationSecret.key` if needed.

## Verify with curl

Increase the `debug` exporters verbosity to `detailed` so we can observe the incoming metrics:

```bash
helm upgrade <release-name> <chart-path-or-repo> \
  --namespace <namespace> \
  --reuse-values \
  --set otelGateway.exporters.debug.verbosity=detailed
```

From a pod in the tenant namespace (the Service is `otel-gateway` by default):

```bash
curl -sS -X POST http://otel-gateway:4318/v1/metrics \
  -H 'Content-Type: application/json' \
  -d '{"resourceMetrics":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"curl-test"}}]},"scopeMetrics":[{"metrics":[{"name":"sok.test.counter","sum":{"aggregationTemporality":2,"isMonotonic":true,"dataPoints":[{"asInt":"1","timeUnixNano":"'$(date +%s)'000000000"}]}}]}]}]}'
```

Expect `{"partialSuccess":{}}` with HTTP 200. With the default `debug` exporter, check the gateway
logs for the `sok.test.counter` data point and a `tenant.id` resource attribute equal to the tenant:

```bash
kubectl -n tenant1 logs deploy/otel-gateway | grep -A12 sok.test.counter
```

To confirm tenants cannot be spoofed, repeat the request with a `tenant.id` resource attribute set to
another value; the logged value is still the configured tenant. When you have finished verifying the 
collectors operation be sure to revert the `debug` exporter's verbosity back to `basic`.
