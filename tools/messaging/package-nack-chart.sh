#!/usr/bin/env bash
# Package the pinned NACK CRDs as Helm-managed resources.
set -euo pipefail

manifest=$1
cache=$2
destination=$3
archive="$cache/nack-$(jq -er .chart.version "$manifest").tgz"
version=$(jq -er .chart.packageVersion "$manifest")
crd_path=$(jq -er .crds.archivePath "$manifest")

checksum() {
  if command -v sha256sum >/dev/null; then
    sha256sum < "$1" | cut -d' ' -f1
  else
    shasum -a 256 < "$1" | cut -d' ' -f1
  fi
}

verify_checksum() {
  local actual
  actual=$(checksum "$1")
  if [ "$actual" != "$2" ]; then
    printf '%s: expected SHA-256 %s, got %s\n' "$1" "$2" "$actual" >&2
    exit 1
  fi
}

mkdir -p "$cache" "$(dirname "$destination")"
stage=$(mktemp -d "$(dirname "$destination")/.nack-build.XXXXXX")
trap 'rm -rf "$stage"' EXIT
archive_checksum=$(jq -er .chart.archiveSha256 "$manifest")
if [ ! -f "$archive" ]; then
  curl --fail --silent --show-error --location "$(jq -er .chart.url "$manifest")" -o "$stage/upstream.tgz"
  verify_checksum "$stage/upstream.tgz" "$archive_checksum"
  mv "$stage/upstream.tgz" "$archive"
fi
verify_checksum "$archive" "$archive_checksum"

tar -xOf "$archive" "$crd_path" > "$stage/upstream-crds.yaml"
verify_checksum "$stage/upstream-crds.yaml" "$(jq -er .crds.sha256 "$manifest")"

chart="$stage/nack"
mkdir -p "$chart/templates" "$chart/files"
printf 'apiVersion: v2\nname: nack\nversion: %s\n' "$version" > "$chart/Chart.yaml"
printf 'crds:\n  create: false\n' > "$chart/values.yaml"
cp "$(dirname "$0")/../../LICENSE" "$chart/LICENSE"
cat > "$chart/NOTICE" <<'NOTICE'
NACK Helm chart by The NATS Authors (Apache-2.0)
Source: https://github.com/nats-io/k8s

Splunk moved the upstream CRDs into retained Helm templates.
NOTICE
# The pinned upstream documents have a single top-level metadata block and no
# annotations. Fail if that layout changes instead of writing duplicate keys.
awk '
  /^metadata:$/ {
    print
    print "  annotations:"
    print "    helm.sh/resource-policy: keep"
    count++
    next
  }
  /^  annotations:/ { unexpected = 1 }
  { print }
  END { if (unexpected || count != 6) exit 1 }
' "$stage/upstream-crds.yaml" > "$chart/files/crds.yaml"
cat > "$chart/templates/crds.yaml" <<'HELM'
{{- if .Values.crds.create -}}
{{ .Files.Get "files/crds.yaml" }}
{{- end -}}
HELM

# Publish the generated chart only after validating its inputs.
if [ -d "$destination" ]; then
  rm -rf "$destination"
fi
mv "$chart" "$destination"
