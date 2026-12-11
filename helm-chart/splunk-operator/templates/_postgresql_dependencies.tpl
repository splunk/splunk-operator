{{/* Render a dependency resource without mutating the shared subchart context. */}}
{{- define "splunk-operator.postgresDependencyResource" -}}
{{- $child := deepCopy (index .ctx.Subcharts .name) -}}
{{- $base := printf "%s/charts/%s/templates" (trimSuffix "/templates" .ctx.Template.BasePath) .name -}}
{{- $_ := set $child "Template" (dict "Name" (printf "%s/%s" $base .file) "BasePath" $base) -}}
{{- include (printf "%s/%s" $base .file) $child -}}
{{- end -}}

{{/* releaseOnly detects unsafe handoffs even after a managed-by label was removed. */}}
{{- define "splunk-operator.postgresDependencyOwned" -}}
{{- $annotations := .object.metadata.annotations | default dict -}}
{{- $labels := .object.metadata.labels | default dict -}}
{{- if and (or .releaseOnly (eq (index $labels "app.kubernetes.io/managed-by") "Helm")) (eq (index $annotations "meta.helm.sh/release-name") .ctx.Release.Name) (eq (index $annotations "meta.helm.sh/release-namespace") .ctx.Release.Namespace) -}}true{{- end -}}
{{- end -}}

{{- define "splunk-operator.postgresDependencyConflict" -}}
{{- $id := printf "%s/%s" (.object.metadata.namespace | default "") .object.metadata.name | trimPrefix "/" -}}
{{- fail (printf "bundled %s conflicts with existing %s %s outside this release's controller identity; set %s.enabled=false to use the externally managed installation; do not adopt or delete its resources" .name .object.kind $id .name) -}}
{{- end -}}

{{- define "splunk-operator.postgresDependencies" -}}
{{- if or (index .Values "cloudnative-pg" "enabled") (index .Values "plugin-barman-cloud" "enabled") -}}
{{- $deployments := (lookup "apps/v1" "Deployment" "" "").items | default list -}}
{{- range $name, $crdName := dict "cloudnative-pg" "clusters.postgresql.cnpg.io" "plugin-barman-cloud" "objectstores.barmancloud.cnpg.io" -}}
{{- if index $.Values $name "enabled" -}}
{{- if not (index $.Subcharts $name) -}}
{{- fail (printf "bundled chart %s is untested or unavailable; restore pinned dependencies with make helm-dependencies" $name) -}}
{{- end -}}
{{- $target := include "splunk-operator.postgresDependencyResource" (dict "ctx" $ "name" $name "file" "deployment.yaml") | fromYaml -}}
{{- $error := dict "name" $name -}}
{{- range concat $deployments (list (lookup "apiextensions.k8s.io/v1" "CustomResourceDefinition" "" $crdName)) -}}
{{- with . -}}
{{- $labels := .metadata.labels | default dict -}}
{{/* CRDs were selected by exact name; Deployments must match the rendered identity. */}}
{{- $identity := or (eq .kind "CustomResourceDefinition") (and (eq .metadata.name $target.metadata.name) (eq .metadata.namespace $target.metadata.namespace)) -}}
{{- $app := index $labels "app.kubernetes.io/name" | default "" -}}
{{- $chart := index $labels "helm.sh/chart" | default "" -}}
{{- $ref := $.Values.postgresql.cnpgController -}}
{{- $selected := and (eq $name "cloudnative-pg") (eq .metadata.name $ref.name) (eq .metadata.namespace $ref.namespace) -}}
{{- if or $identity $selected (has $app (list $name (printf "postgresok-helm-%s" $name))) (regexMatch (printf "^(postgresok-helm-)?%s-v?[0-9]" $name) $chart) -}}
{{- if or (not $identity) (not (include "splunk-operator.postgresDependencyOwned" (dict "ctx" $ "object" .))) -}}
{{- include "splunk-operator.postgresDependencyConflict" (set $error "object" .) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and (eq $name "plugin-barman-cloud") (not (index $.Values "cert-manager" "enabled")) -}}
{{- $certificate := $.Capabilities.APIVersions.Has "cert-manager.io/v1/Certificate" -}}
{{- $issuer := or (not (index $.Subcharts $name).Values.certificate.createIssuer) ($.Capabilities.APIVersions.Has "cert-manager.io/v1/Issuer") -}}
{{- if not (and $certificate $issuer) -}}
{{- fail "plugin-barman-cloud.enabled=true requires cert-manager Certificate/Issuer APIs; install cert-manager first, set cert-manager.enabled=true, or set plugin-barman-cloud.enabled=false" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
