---
title: NACK Quickstart
parent: Deploy & Configure
---

# NACK quickstart

Use the published Splunk Operator Helm chart to install one optional NACK
controller with cluster-wide JetStream watches. The bundled controller uses
NACK control-loop mode. It can start before broker provisioning creates the
NATS server, credentials, and Account. See the
[release manifest](release-manifest.json) for the pinned chart and image.

## Prepare the Helm values

Follow the [Splunk Operator Helm guide](../../deploy/Helm.md) to select the
chart version and prepare the SOK CRDs and webhook prerequisites. Review the
[Splunk General Terms instructions](../../README.md#splunk-general-terms-acceptance)
and check the cluster context before applying the values. Use the
existing release name and namespace when upgrading and retain its values.

### Install the bundled controller

Save these values as `nack-values.yaml`. This example lets SOK manage the NACK
CRDs. If another installation owns any of the five required CRDs, follow the
[NACK CRD setup guide](crds.md#choose-who-manages-the-definitions) to set
`nack.crds.create` and verify the definitions before enabling the controller.

Create the controller namespace in advance if it differs from the release
namespace. Broker credential Secrets must use the controller namespace.

```yaml
nack:
  enabled: true
  crds:
    create: true
  namespaceOverride: splunk-operator
```

Declare the broker's credential Secret names in
[Helm values](../../deploy/Helm.md#nack-nats-jetstream-controller). Kubernetes mounts
`nats.creds` and `ca.crt` under `/etc/nack/credentials/<secret-name>/`. NACK reads
these files using the paths in its Account configuration. Its ServiceAccount
receives no Secret API permissions. Restrict writes to NACK Accounts, Streams,
and Consumers to platform controllers so they control which broker each
request uses.

### Use an existing NACK installation

Keep `nack.enabled` and `nack.crds.create` disabled for an existing installation.
Use `chart.appVersion` in the [release manifest](release-manifest.json) for
your SOK release as the minimum NACK controller version. Confirm compatibility
before using a newer version.
Find the controller and its image with `kubectl get deployments -A -o wide`.
Confirm cluster-wide watches, control-loop support, and credential file paths
with its owner.
[Verify the CRDs](crds.md#verify-externally-managed-crds) and run
`kubectl rollout status -n <namespace> deployment/<name>`.
Enable `messaging.nackResourceAccess.enabled` if SOK manages JetStream resources.

## Apply the Helm configuration

For the bundled controller, add the NACK values to the Helm install or upgrade.

```bash
: "${CHART_VERSION:?Set the approved Splunk Operator chart version}"
: "${SPLUNK_GENERAL_TERMS:?Supply your own terms value after reading the terms instructions}"
export RELEASE=splunk-operator
export RELEASE_NAMESPACE=splunk-operator
helm upgrade --install "$RELEASE" splunk/splunk-operator \
  --version "$CHART_VERSION" --namespace "$RELEASE_NAMESPACE" --create-namespace \
  --values operator-values.yaml --values nack-values.yaml \
  --set-string splunkOperator.splunkGeneralTerms="$SPLUNK_GENERAL_TERMS" \
  --wait --timeout 10m
```

For the Enterprise chart, nest the NACK and messaging values under
`splunk-operator:`.

Helm upgrades the release-owned controller in place. Deployment upgrades use
`Recreate` to stop the previous Pods before starting the replacement. Coordinate
with the owner before replacing a separately managed controller or moving the
controller to another namespace. Ensure the previous controller has stopped
before the replacement starts.

When upgrading a preview that used named Secret reads, use the new chart
defaults and set the credential Secret namespace to the controller namespace.
Coordinate the switch to file paths in existing Accounts with the broker owner.
With Helm 4, add `--server-side=false` if the existing NACK Deployment uses
`RollingUpdate`. Check [CRD ownership](crds.md#choose-who-manages-the-definitions)
before upgrading.

## Check the installation

[Verify CRD registration](crds.md#verify-registration). Use the namespace
configured in `nack.namespaceOverride` to check the bundled controller.

```bash
NACK_NAMESPACE=splunk-operator
kubectl rollout status -n "$NACK_NAMESPACE" deployment/nack --timeout=5m
kubectl logs -n "$NACK_NAMESPACE" deployment/nack -c jsc --since=10m
```

Check the controller logs for JetStream watch errors. Verify connectivity and
reconciliation after broker provisioning.
