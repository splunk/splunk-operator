---
title: NACK CRD setup
parent: Deploy & Configure
nav_order: 8
---

# Install NACK CRDs

Use the published Splunk Operator Helm chart to register the NATS JetStream
APIs. The [release manifest](release-manifest.json) identifies the pinned
definitions. You can install the definitions before starting the controller.

## Choose who manages the definitions

- If none of the five required NACK CRDs are installed, enable
  `nack.crds.create` and keep it enabled on future upgrades. The SOK Helm
  release manages these definitions.
- If any of the five required NACK CRDs already exist outside this SOK release,
  leave `nack.crds.create: false`. Have the existing owner verify the installed
  definitions against the pinned release and complete the set before enabling
  NACK. Helm refuses to import definitions from another owner.

Helm updates release-owned definitions during upgrades and retains them when
you disable CRD creation or uninstall. Coordinate ownership before
reinstalling. Removing a CRD deletes the custom resources of that type.

### Verify externally managed CRDs

Use the [release manifest](release-manifest.json) for the Splunk Operator Helm
chart version you plan to deploy. For another published SOK release that
includes NACK, open `docs/messaging/nack/release-manifest.json` at its tag in
[Splunk Operator releases](https://github.com/splunk/splunk-operator/releases).
Download the archive at `chart.url`, save it as `nack.tgz`, and run
`helm show crds ./nack.tgz`.

For each required CRD listed below, inspect the live definition with
`kubectl get crd <name> -o yaml`.
Compare the `spec.versions` entries, including served and storage flags, schemas,
and subresources. Ask the owner to resolve differences before [checking registration](#verify-registration).

## Apply the Helm configuration

Follow the [Splunk Operator Helm guide](../../deploy/Helm.md) to add the
`splunk` repository, select a chart version that includes NACK, and prepare the
matching SOK CRDs and webhook prerequisites. Review the
[Splunk General Terms instructions](../../README.md#splunk-general-terms-acceptance)
and check the cluster context before applying the values.

For Helm-managed NACK CRDs, save this as `nack-crds.yaml`.

```yaml
nack:
  crds:
    create: true
```

Apply this file alongside your usual SOK values. For an existing
release, keep its name, namespace, and other enabled features. Omit this step
if another installation manages the NACK CRDs.

```bash
: "${CHART_VERSION:?Set the approved Splunk Operator chart version}"
: "${SPLUNK_GENERAL_TERMS:?Supply your own terms value after reading the terms instructions}"
export RELEASE=splunk-operator
export RELEASE_NAMESPACE=splunk-operator
helm upgrade --install "$RELEASE" splunk/splunk-operator \
  --version "$CHART_VERSION" --namespace "$RELEASE_NAMESPACE" --create-namespace \
  --values operator-values.yaml --values nack-crds.yaml \
  --set-string splunkOperator.splunkGeneralTerms="$SPLUNK_GENERAL_TERMS" \
  --wait --timeout 10m
```

For the Enterprise chart, nest the NACK values under `splunk-operator:`.

## Verify registration

```bash
kubectl wait --for=condition=Established --timeout=60s \
  -o 'jsonpath={.metadata.name}{"\tdeletionTimestamp="}{.metadata.deletionTimestamp}{"\n"}' \
  crd/accounts.jetstream.nats.io crd/consumers.jetstream.nats.io \
  crd/keyvalues.jetstream.nats.io crd/objectstores.jetstream.nats.io \
  crd/streams.jetstream.nats.io
```

Continue only if the wait succeeds and all five lines end in
`deletionTimestamp=`. A timestamp after the equals sign means Kubernetes is
deleting that CRD. Ask the CRD owner to resolve the pending
deletion before continuing.

Confirm that the resource types appear in API discovery.

```bash
kubectl api-resources --api-group=jetstream.nats.io
```

The SOK chart installs the five CRDs above. An existing `StreamTemplate` CRD
can stay in the cluster. Helm retains it when upgrading from a SOK release
that installed it.
