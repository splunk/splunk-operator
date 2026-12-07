#!/usr/bin/env bash
# Package the pinned NACK controller and Helm-managed CRDs.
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
tar -xOf "$archive" nack/Chart.yaml | awk -v version="$version" '
  /^version: / { print "version: " version; count++; next }
  { print }
  END { if (count != 1) exit 1 }
' > "$chart/Chart.yaml"
{
  printf 'enabled: false\ncrds:\n  create: false\ncredentialSecrets: []\n'
  tar -xOf "$archive" nack/values.yaml
} > "$chart/values.yaml"

tar -xOf "$archive" nack/templates/_helpers.tpl > "$chart/templates/_helpers.tpl"
cat > "$stage/volumes.tpl" <<'HELM'
      {{- with .Values.credentialSecrets }}
      - name: broker-credentials
        projected:
          sources:
          {{- range . }}
            - secret:
                name: {{ .name | quote }}
                optional: true
                items:
                  - key: nats.creds
                    path: {{ printf "%s/nats.creds" .name | quote }}
                  - key: ca.crt
                    path: {{ printf "%s/ca.crt" .name | quote }}
          {{- end }}
      {{- end }}
HELM
cat > "$stage/mount.tpl" <<'HELM'
          {{- if .Values.credentialSecrets }}
          - name: broker-credentials
            mountPath: /etc/nack/credentials
            readOnly: true
          {{- end }}
HELM

for template in NOTES.txt deployment-jetstream-controller.yml rbac-jetstream-controller.yml; do
  {
    printf '{{- if .Values.enabled }}\n'
    if [ "$template" = deployment-jetstream-controller.yml ]; then
      # Install credential mounts and stop the old cluster-wide watcher before
      # starting its replacement. The pinned controller has no leader election.
      tar -xOf "$archive" "nack/templates/$template" |
        awk -v volumes="$stage/volumes.tpl" -v mount="$stage/mount.tpl" '
          /^spec:$/ { print; print "  strategy:"; print "    type: Recreate"; strategy++; next }
          /^  strategy:/ { unexpected = 1 }
          /if [.]Values[.]additionalVolumes / {
            while ((getline line < volumes) > 0) print line
            volume++
          }
          /if [.]Values[.]additionalVolumeMounts / {
            while ((getline line < mount) > 0) print line
            volumeMount++
          }
          { print }
          END { if (unexpected || strategy != 1 || volume != 1 || volumeMount != 1) exit 1 }
        '
    else
      tar -xOf "$archive" "nack/templates/$template"
    fi
    printf '\n{{- end }}\n'
  } > "$chart/templates/$template"
done

# The chart archive does not contain license files. Preserve upstream text in
# the copied files and identify the changes made in the derived package.
cp "$(dirname "$0")/../../LICENSE" "$chart/LICENSE"
cat > "$chart/NOTICE" <<'NOTICE'
NACK Helm chart by The NATS Authors (Apache-2.0)
Source: https://github.com/nats-io/k8s

Splunk made the controller optional, configured credential mounts and the
Deployment replacement strategy, and made the five served CRDs Helm-managed.
NOTICE
# Omit the legacy StreamTemplate, which has no served API version.
jq -Rsj '
  ltrimstr("---\n") | split("\n---\n")
  | map(select(contains("\nmetadata:\n  name: streamtemplates.jetstream.nats.io\n") | not))
  | "---\n" + join("\n---\n")
' "$stage/upstream-crds.yaml" | awk '
  /^metadata:$/ {
    print
    print "  annotations:"
    print "    helm.sh/resource-policy: keep"
    count++
    next
  }
  /^  annotations:/ { unexpected = 1 }
  { print }
  END { if (unexpected || count != 5) exit 1 }
' > "$chart/files/crds.yaml"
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
