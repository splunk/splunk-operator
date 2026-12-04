#!/usr/bin/env bash
# Verify the released chart can register exactly the pinned NACK APIs.
set -euo pipefail

chart=helm-chart/splunk-operator
manifest=docs/messaging/nack/release-manifest.json
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT

jq '.chart.packageVersion = "0.0.0-test"' "$manifest" > "$stage/unlocked.json"
if make --no-print-directory helm-nack-dependency NACK_RELEASE_MANIFEST="$stage/unlocked.json" > "$stage/unlocked.log" 2>&1; then
  echo "Accepted a NACK version outside Chart.lock" >&2
  exit 1
fi
grep -q 'NACK catalog and Chart.lock versions disagree' "$stage/unlocked.log"

helm package "$chart" --destination "$stage"
package=$(find "$stage" -name 'splunk-operator-*.tgz')
helm show crds "$package" > "$stage/native.yaml"
if grep -q jetstream.nats.io "$stage/native.yaml"; then
  echo "NACK CRDs must be Helm templates" >&2
  exit 1
fi
for scenario in default crd-install crd-upgrade; do
  flags=(--namespace default)
  case "$scenario" in
    crd-install) flags+=(--set nack.crds.create=true) ;;
    crd-upgrade) flags+=(--set nack.crds.create=true --is-upgrade) ;;
  esac
  helm template nack-test "$package" "${flags[@]}" > "$stage/$scenario.yaml"
  yq -o=json -I=0 '.' "$stage/$scenario.yaml" | jq -s '
    map(select(.kind == "CustomResourceDefinition" and .spec.group == "jetstream.nats.io"))
    | sort_by(.metadata.name)
  ' > "$stage/$scenario.json"
done
jq -e 'length == 0' "$stage/default.json" >/dev/null
jq -e 'length == 6 and all(.[]; .metadata.annotations["helm.sh/resource-policy"] == "keep")' "$stage/crd-install.json" >/dev/null
jq -e --slurpfile manifest "$manifest" '
  map(.metadata.name) == ($manifest[0].crds.definitions | map(.name) | sort)
' "$stage/crd-install.json" >/dev/null
cmp "$stage/crd-install.json" "$stage/crd-upgrade.json"
if grep -q 'name: jsc' "$stage/crd-install.yaml"; then
  echo "CRD-only install must not render the NACK controller" >&2
  exit 1
fi
echo "Packaged NACK CRDs are off by default and rendered on install and upgrade"
