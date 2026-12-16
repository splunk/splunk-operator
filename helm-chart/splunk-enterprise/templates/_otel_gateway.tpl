{{/*
Helpers for the tenant-scoped OpenTelemetry gateway (values: .Values.otelGateway).

The gateway is a thin, stateless OpenTelemetry Collector deployment that sits between a
tenant's Splunk workloads and the observability backend. It receives OTLP, stamps the
tenant identity on every resource, optionally drops unwanted metrics, batches and exports.
*/}}

{{- define "splunk-enterprise.otelGateway.name" -}}
{{- default "otel-gateway" .Values.otelGateway.name | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{- define "splunk-enterprise.otelGateway.namespace" -}}
{{- default (include "splunk-enterprise.namespace" .) .Values.otelGateway.namespaceOverride -}}
{{- end }}

{{/*
Tenant identity stamped on all telemetry. Defaults to the gateway namespace, mirroring the
operator's own tenant fallback (namespace name when no explicit tenant is configured).
Must be a DNS-label-style value (lowercase letters, digits, hyphens).
*/}}
{{- define "splunk-enterprise.otelGateway.tenant" -}}
{{- $tenant := default (include "splunk-enterprise.otelGateway.namespace" .) .Values.otelGateway.tenant -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $tenant) -}}
{{- fail (printf "otelGateway.tenant %q is invalid: use lowercase letters, digits and hyphens, starting and ending with an alphanumeric character" $tenant) -}}
{{- end -}}
{{- $tenant -}}
{{- end }}

{{- define "splunk-enterprise.otelGateway.selectorLabels" -}}
app.kubernetes.io/name: {{ include "splunk-enterprise.otelGateway.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: otel-gateway
{{- end }}

{{- define "splunk-enterprise.otelGateway.labels" -}}
helm.sh/chart: {{ include "splunk-enterprise.chart" . }}
{{ include "splunk-enterprise.otelGateway.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: splunk-enterprise
platform.splunk.com/tenant: {{ include "splunk-enterprise.otelGateway.tenant" . | quote }}
{{- with .Values.otelGateway.additionalLabels }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{- define "splunk-enterprise.otelGateway.image" -}}
{{- $img := .Values.otelGateway.image -}}
{{- if not $img.tag -}}
{{- fail "otelGateway.image.tag is required when otelGateway.enabled=true (pin an explicit splunk-otel-collector version)" -}}
{{- end -}}
{{- printf "%s:%s" $img.repository $img.tag -}}
{{- end }}

{{/*
Names of the exporters that are enabled; fails when none are, since a gateway with nowhere
to send data is a misconfiguration.
*/}}
{{- define "splunk-enterprise.otelGateway.exporterNames" -}}
{{- $gw := .Values.otelGateway -}}
{{- $names := list -}}
{{- if $gw.exporters.debug.enabled }}{{ $names = append $names "debug" }}{{ end -}}
{{- if $gw.exporters.prometheus.enabled }}{{ $names = append $names "prometheus" }}{{ end -}}
{{- if $gw.exporters.signalfx.enabled }}{{ $names = append $names "signalfx" }}{{ end -}}
{{- if $gw.exporters.otlphttp.enabled }}{{ $names = append $names "otlphttp" }}{{ end -}}
{{- if $gw.exporters.otlp.enabled }}{{ $names = append $names "otlp" }}{{ end -}}
{{- if not $names -}}
{{- fail "otelGateway.enabled=true but no exporter is enabled (enable at least one of otelGateway.exporters.{debug,prometheus,signalfx,otlphttp,otlp})" -}}
{{- end -}}
{{- $names | toJson -}}
{{- end }}

{{/*
Collector configuration. Metrics pipeline only:
  otlp -> memory_limiter -> [filter/deny] -> [k8sattributes] -> resource/tenant -> batch -> exporters
resource/tenant uses action=upsert so a sender can never override its tenant.
*/}}
{{- define "splunk-enterprise.otelGateway.config" -}}
{{- $gw := .Values.otelGateway -}}
{{- $exporters := include "splunk-enterprise.otelGateway.exporterNames" . | fromJsonArray -}}
{{- if not (or $gw.receivers.otlp.grpc.enabled $gw.receivers.otlp.http.enabled) -}}
{{- fail "otelGateway.receivers.otlp: enable at least one of grpc or http" -}}
{{- end -}}
{{- $processors := list "memory_limiter" -}}
{{- if $gw.filter.denyMetricNames }}{{ $processors = append $processors "filter/deny" }}{{ end -}}
{{- if $gw.k8sattributes.enabled }}{{ $processors = append $processors "k8sattributes" }}{{ end -}}
{{- $processors = concat $processors (list "resource/tenant" "batch") -}}
extensions:
  health_check:
    endpoint: 0.0.0.0:{{ $gw.healthPort }}
receivers:
  otlp:
    protocols:
      {{- if $gw.receivers.otlp.grpc.enabled }}
      grpc:
        endpoint: 0.0.0.0:{{ $gw.receivers.otlp.grpc.port }}
      {{- end }}
      {{- if $gw.receivers.otlp.http.enabled }}
      http:
        endpoint: 0.0.0.0:{{ $gw.receivers.otlp.http.port }}
      {{- end }}
processors:
  memory_limiter:
    check_interval: {{ $gw.processors.memoryLimiter.checkInterval }}
    limit_percentage: {{ $gw.processors.memoryLimiter.limitPercentage }}
    spike_limit_percentage: {{ $gw.processors.memoryLimiter.spikeLimitPercentage }}
  {{- if $gw.filter.denyMetricNames }}
  filter/deny:
    error_mode: ignore
    metrics:
      metric:
        {{- range $gw.filter.denyMetricNames }}
        - {{ printf "IsMatch(name, %s)" (. | quote) | quote }}
        {{- end }}
  {{- end }}
  {{- if $gw.k8sattributes.enabled }}
  # Enriches telemetry with Kubernetes metadata for pods in this (tenant) namespace only; the
  # gateway is granted a namespaced Role, never cluster-wide access.
  k8sattributes:
    auth_type: serviceAccount
    passthrough: false
    filter:
      namespace: {{ include "splunk-enterprise.otelGateway.namespace" . | quote }}
    extract:
      metadata: {{ $gw.k8sattributes.extractMetadata | toJson }}
      {{- with $gw.k8sattributes.extractLabels }}
      labels: {{ . | toJson }}
      {{- end }}
      {{- with $gw.k8sattributes.extractAnnotations }}
      annotations: {{ . | toJson }}
      {{- end }}
    pod_association:
      - sources:
          - from: resource_attribute
            name: k8s.pod.uid
      - sources:
          - from: resource_attribute
            name: k8s.pod.ip
      - sources:
          - from: connection
  {{- end }}
  resource/tenant:
    attributes:
      - key: {{ $gw.tenantAttributeKey | quote }}
        value: {{ include "splunk-enterprise.otelGateway.tenant" . | quote }}
        action: upsert
  batch:
    timeout: {{ $gw.processors.batch.timeout }}
    send_batch_size: {{ $gw.processors.batch.sendBatchSize }}
exporters:
  {{- if $gw.exporters.debug.enabled }}
  debug:
    verbosity: {{ $gw.exporters.debug.verbosity }}
  {{- end }}
  {{- if $gw.exporters.prometheus.enabled }}
  prometheus:
    endpoint: 0.0.0.0:{{ $gw.exporters.prometheus.port }}
  {{- end }}
  {{- if $gw.exporters.signalfx.enabled }}
  signalfx:
    realm: {{ required "otelGateway.exporters.signalfx.realm is required when the signalfx exporter is enabled" $gw.exporters.signalfx.realm | quote }}
    access_token: ${env:SIGNALFX_ACCESS_TOKEN}
    {{- with $gw.exporters.signalfx.ingestUrl }}
    ingest_url: {{ . | quote }}
    {{- end }}
  {{- end }}
  {{- if $gw.exporters.otlphttp.enabled }}
  otlphttp:
    endpoint: {{ required "otelGateway.exporters.otlphttp.endpoint is required when the otlphttp exporter is enabled" $gw.exporters.otlphttp.endpoint | quote }}
    {{- if $gw.exporters.otlphttp.authorizationSecret.name }}
    headers:
      Authorization: ${env:OTLPHTTP_AUTHORIZATION}
    {{- end }}
  {{- end }}
  {{- if $gw.exporters.otlp.enabled }}
  otlp:
    endpoint: {{ required "otelGateway.exporters.otlp.endpoint is required when the otlp exporter is enabled" $gw.exporters.otlp.endpoint | quote }}
    {{- if $gw.exporters.otlp.authorizationSecret.name }}
    headers:
      Authorization: ${env:OTLP_AUTHORIZATION}
    {{- end }}
  {{- end }}
service:
  extensions: [health_check]
  pipelines:
    metrics:
      receivers: [otlp]
      processors: {{ $processors | toJson }}
      exporters: {{ $exporters | toJson }}
{{- end }}
