#!/usr/bin/env bash
# Render checks for the optional NACK dependency. Requires helm, yq (v4), jq and tar.
# Render tests do not prove API-server acceptance or the Helm lifecycle.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
op="$root/helm-chart/splunk-operator"
manifest="$root/docs/messaging/nack/release-manifest.json"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok: $*"; }

archive="$op/charts/nack-$(jq -er .chart.packageVersion "$manifest").tgz"
[ -f "$archive" ] || fail "missing $archive; run make helm-dependencies first"
tar -xzOf "$archive" nack/files/crds.yaml > "$work/pinned-crds.yml"
yq -o=json -I=0 '.' "$work/pinned-crds.yml" | jq -cs 'sort_by(.metadata.name)' > "$work/pinned.json"

nack_crds() { # stdin: rendered manifests -> sorted JSON of jetstream.nats.io CRDs
  yq -o=json -I=0 'select(.kind == "CustomResourceDefinition" and .spec.group == "jetstream.nats.io")' - \
    | jq -cs 'sort_by(.metadata.name)'
}
# 1. Default-off: no NACK objects or definitions.
helm template sok "$op" -n platform --include-crds > "$work/default.yaml"
grep -qi 'jetstream' "$work/default.yaml" && fail "default operator render mentions jetstream"
pass "operator chart renders no NACK objects by default"

# 2. Check composition; detailed controller, RBAC and guard cases live in Helm unit tests.
check_composition() { # rendered manifest file
  nack_crds < "$1" > "$work/rendered.json"
  [ "$(jq length "$work/rendered.json")" = 5 ] || fail "expected five NACK CRDs"
  cmp -s "$work/rendered.json" "$work/pinned.json" || fail "rendered CRDs differ from the pinned archive"
  yq -o=json -I=0 '.' "$1" | jq -s -e '
    map(select(.metadata.labels["app.kubernetes.io/name"] == "nack")) as $nack
    | all(["Deployment", "ServiceAccount"][]; . as $kind
        | [$nack[] | select(.kind == $kind)] as $objects
        | ($objects | length) == 1 and $objects[0].metadata.namespace == "nack-ns")
  ' > /dev/null || fail "expected exactly one NACK Deployment and ServiceAccount in nack-ns"
  if yq 'select(.kind == "StatefulSet" or .kind == "Service") | .metadata.name' "$1" | grep -qi 'nats'; then
    fail "NATS server object rendered"
  fi
}
helm template sok "$op" -n platform --include-crds \
  --set nack.enabled=true --set nack.crds.create=true --set nack.namespaceOverride=nack-ns > "$work/enabled.yaml"
check_composition "$work/enabled.yaml"
yq -o=json -I=0 'select(.kind == "ClusterRole" and .metadata.labels["app.kubernetes.io/name"] == "nack") | .rules' "$work/enabled.yaml" \
  | jq -s -e --argjson rules "$(jq -ce .runtimeRules "$manifest")" '. == [$rules]' > /dev/null \
  || fail "NACK ClusterRole rules differ from the release manifest"
pass "operator composes five pinned CRDs, one controller and ServiceAccount, and no NATS server"
helm template sok "$op" -n platform --is-upgrade \
  --set nack.enabled=true --set nack.namespaceOverride=nack-ns > "$work/external.yaml"
nack_crds < "$work/external.yaml" | jq -e 'length == 0' >/dev/null
yq -o=json -I=0 'select(.kind == "Deployment" and .metadata.name == "nack") | .spec' "$work/external.yaml" |
  jq -s -e --arg image "$(jq -er .image.reference "$manifest")" \
    'length == 1 and .[0].strategy.type == "Recreate" and .[0].template.spec.containers[0].image == $image' >/dev/null
pass "upgrade render omits external CRDs and uses the Recreate strategy"

# 3. Render a packaged Enterprise chart with the packaged operator nested inside.
mkdir -p "$work/pkg" "$work/enterprise"
helm package "$op" --destination "$work/pkg" > /dev/null
helm package "$root/helm-chart/splunk-universalforwarder" --destination "$work/pkg" > /dev/null
cp -R "$root/helm-chart/splunk-enterprise/." "$work/enterprise/"
mkdir -p "$work/enterprise/charts"
cp "$work"/pkg/*.tgz "$work/enterprise/charts/"
helm package "$work/enterprise" --destination "$work/pkg" > /dev/null
enterprise_archive="$work/pkg/splunk-enterprise-$(yq -r .version "$work/enterprise/Chart.yaml").tgz"
tar -tzf "$enterprise_archive" > "$work/pkg.list"
grep -q 'splunk-enterprise/charts/splunk-operator/charts/nack/files/crds.yaml' "$work/pkg.list" || fail "Enterprise package lacks nested nack chart"
helm template ent "$enterprise_archive" -n platform --include-crds > "$work/ent-default.yaml"
grep -qi 'jetstream' "$work/ent-default.yaml" && fail "default Enterprise render mentions jetstream"
pass "packaged Enterprise chart keeps nested NACK off by default"
cat > "$work/enterprise-credentials.yaml" <<'YAML'
splunk-operator:
  nack:
    enabled: true
    crds: {create: true}
    namespaceOverride: nack-ns
    credentialSecrets:
      - {namespace: nack-ns, name: nats-connection}
YAML
helm template ent "$enterprise_archive" -n platform --include-crds \
  --values "$work/enterprise-credentials.yaml" > "$work/ent.yaml"
check_composition "$work/ent.yaml"
yq -o=json -I=0 '.' "$work/ent.yaml" | jq -s -e '
  any(.[]; .kind == "Deployment" and .metadata.name == "nack"
      and any(.spec.template.spec.volumes[]; .name == "broker-credentials"
        and any(.projected.sources[]; .secret.name == "nats-connection" and .secret.optional)))
' > /dev/null || fail "nested Enterprise credential values did not reach the NACK mount"
pass "packaged Enterprise composes NACK and mounts named credentials"

echo "all NACK render checks passed"
