---
title: Upgrade to a new major version
parent: Scale and upgrade PostgreSQL
grand_parent: Operate PostgreSQL
nav_order: 4
---

## PostgreSQL Major Version Upgrades

Use this procedure for a supported major transition on an independently managed cluster. If Helm owns the shared cluster, [see the chart limits](index.md#if-helm-owns-the-shared-cluster) before choosing a strategy.

For a patch within one major version, use the [minor upgrade procedure](minor-version-upgrade.md).

### How major upgrades work

A PostgreSQL major version upgrade changes the database catalog version and on-disk layout. The operator treats this as an explicit workflow, not as normal steady-state drift.

Major upgrades are requested by setting `PostgresCluster.spec.postgresVersion`
to the target version and explicitly allowing the major-upgrade workflow with
`PostgresCluster.spec.postgresMajorUpgradeConfig.allow=true`:

```yaml
apiVersion: platform.splunk.com/v1alpha1
kind: PostgresCluster
metadata:
  name: postgresql-cluster-prod
spec:
  images:
    postgresql:
      "17": ${TEST_PG17_IMAGE}
      "18": ${TEST_PG18_IMAGE}
    pgbouncer: ${TEST_PGBOUNCER_IMAGE}
    # Optional Secrets must exist in this PostgresCluster's namespace.
    # imagePullSecrets:
    #   - name: registry-reader
  class: postgresql-prod
  postgresVersion: "18"
  postgresMajorUpgradeConfig:
    allow: true
```

When `allow: true` is present and `postgresVersion` requests a new major version:

- the operator records upgrade progress in `status.postgresMajorUpgradeStatus`
- the operator verifies rollback protection before starting destructive work
- CNPG performs the PostgreSQL upgrade workflow
- the operator verifies the upgraded system and records completion

Do not edit the underlying CNPG `Cluster` directly to perform a major version upgrade.

Changing `spec.postgresVersion` across a major version without
`postgresMajorUpgradeConfig.allow=true` does not start the upgrade. The
operator keeps the managed PostgreSQL cluster on its current major version and
reports that an explicit major-upgrade confirmation is required.

After the upgrade is complete, keep `spec.postgresVersion` at the completed
target version and remove `spec.postgresMajorUpgradeConfig` from the tracked
manifest. If the operator used multiple upgrade hops, wait until all status
entries for the requested upgrade are `Completed`.

The supported major transition is PostgreSQL 17 to 18. Downgrades and unsupported
majors are rejected. Add the pinned PG18 reference under `spec.images.postgresql["18"]`
in the same update as `postgresVersion: "18"`, or prepare that entry in advance.
A version-only update with no PG18 mapping is rejected. The upgrade resolves the
exact target from this mapping, and ordinary reconciliation keeps PG17 in place
until the existing backup/preflight gates permit the upgrade.

Set `TEST_PG17_IMAGE`, `TEST_PG18_IMAGE`, and `TEST_PGBOUNCER_IMAGE` to approved
`tag@sha256` references before rendering the examples. PostgreSQL tags must begin
with the mapped numeric major. Use `envsubst` to render standalone YAML templates;
existing `spec.images.imagePullSecrets` must be retained if the registry needs them.
The operator never constructs a public image or chooses an implicit PgBouncer image.

Minor upgrades change the pinned reference within the same major mapping and are
documented in [Minor Version Upgrades](minor-version-upgrade.md).

### Blue/green strategy

Select `strategy: blueGreen` to prepare a separate target-major environment with
logical replication and an explicitly gated endpoint handoff. See
[Blue/green major upgrades](blue-green-upgrade.md) for its controls, commit
boundary, recovery behavior, and current completion boundary. The remaining
procedure in this document describes the default in-place `pgUpgrade` strategy.

### Safety model

Before the upgrade starts, the operator must establish rollback capability. This usually means a valid backup or recovery artifact exists for the old PostgreSQL major version.

If rollback capability is not ready, the upgrade remains in `PreUpgradeBackup` and retries while the backup is pending or temporarily unavailable. A failed backup gate records a terminal failure. Credential repair alone does not reset an immutable failed request.

For a `blueGreen` source-backup failure, status names the failed Backup. Correct the cause, verify its ownership and request spec, delete only that failed request, then request a one-time retry. In-place `pgUpgrade` reports `UpgradeFlowFailed` without naming the Backup in status: find the failed request in the operator logs or list CNPG Backups in the cluster namespace (`kubectl get backups.postgresql.cnpg.io -n <namespace>`) and inspect the owner reference, `spec.cluster.name`, request spec, and failed phase before deleting the exact failed request and retrying.

For a committed `blueGreen` target-backup failure, retain the failed request and request a fresh target Backup with a newer retry timestamp. Green remains authoritative; whole-attempt retry is unavailable. See [Retry after a failure](blue-green-upgrade.md#retry-after-a-failure) for the distinct prerequisite, source-backup, and target-backup actions.

Terminal failures are different. If the operator records a terminal `Failed` condition, it will not retry automatically until an operator explicitly requests retry.

### Upgrade procedure

Before starting the upgrade:

- make sure the operator runs with `PostgresController` enabled
- make sure the cluster is healthy and `Ready`
- confirm backup configuration is enabled and healthy
- confirm application clients tolerate a write outage during the upgrade window
- review PostgreSQL release notes for extension, collation, and compatibility changes
- ensure no superuser secret rotation is planned within one week of the upgrade
  in either direction (see [Secret rotation and upgrades](#secret-rotation-and-upgrades))

Example variables:

```bash
export NS=test
export CLUSTER=postgresql-cluster-prod
```

Update the tracked `PostgresCluster` manifest:

```yaml
apiVersion: platform.splunk.com/v1alpha1
kind: PostgresCluster
metadata:
  name: postgresql-cluster-prod
spec:
  images:
    postgresql:
      "17": ${TEST_PG17_IMAGE}
      "18": ${TEST_PG18_IMAGE}
    pgbouncer: ${TEST_PGBOUNCER_IMAGE}
    # Optional Secrets must exist in this PostgresCluster's namespace.
    # imagePullSecrets:
    #   - name: registry-reader
  class: postgresql-prod
  postgresVersion: "18"
  postgresMajorUpgradeConfig:
    allow: true
```

Apply the manifest:

```bash
kubectl apply -n $NS -f path/to/postgrescluster.yaml
```

For ad hoc testing or an emergency change window, you can patch the existing
`PostgresCluster` instead:

```bash
kubectl patch postgrescluster $CLUSTER -n $NS \
  --type=merge \
  -p "$(jq -n --arg image "${TEST_PG18_IMAGE:?Set the approved target image}" '{
    "spec": {
      "postgresVersion": "18",
      "images": {"postgresql": {"18": $image}},
      "postgresMajorUpgradeConfig": { "allow": true }
    }
  }')"
```

Prefer the tracked manifest for production changes so the requested target
version and explicit upgrade allow are reviewed together.

Watch progress:

```bash
kubectl get postgrescluster -n $NS $CLUSTER -w
kubectl get events -n $NS --sort-by=.lastTimestamp
```

Inspect the upgrade status:

```bash
kubectl get postgrescluster -n $NS $CLUSTER \
  -o jsonpath='phase={.status.phase}{"\n"}{range .status.postgresMajorUpgradeStatus[*]}majorUpgrade source={.sourcePgVersion} target={.targetPgVersion} phase={.phase}{"\n"}{range .conditions[*]}  {.type} {.status} {.reason}: {.message}{"\n"}{end}{end}'
```

If the operator reports that major-upgrade confirmation is required, review the
target version. If the major upgrade is intentional, add
`postgresMajorUpgradeConfig.allow=true` and apply the manifest again.

### What to monitor during the upgrade

At the `PostgresCluster` level, expect `status.postgresMajorUpgradeStatus[n].phase` to move through:

- `Scheduled`
- `PreUpgradeBackup`
- `Preflight`
- `Upgrading`
- `Verifying`
- `PostUpgradeBackup`
- `Completed`

The `phase` field and the conditions in `status.postgresMajorUpgradeStatus[n].conditions` are independent. While the phase is `PreUpgradeBackup` or `PostUpgradeBackup` and the backup has not yet completed, the active condition is `MajorUpgradeRetryableFailure` (the operator is waiting for the backup, not failing). The phase advances to the next step only after the backup is confirmed.

Each status entry can include these conditions:

| Condition | Meaning |
| --- | --- |
| `MajorUpgradeProgressing` | upgrade is actively making forward progress (image patch applied, upgrade job running, verification in progress) |
| `MajorUpgradeRetryableFailure` | a dependency is not ready — pre-upgrade backup pending, backup storage full, state temporarily unavailable — the operator will keep retrying automatically |
| `MajorUpgradeTerminalFailure` | operator will not retry automatically; manual action is required before requesting retry |
| `MajorUpgradeRetryConsumed` | the message records the latest consumed retry timestamp; reusing that value cannot authorize another retry |
| `MajorUpgradeCompleted` | matching upgrade intent completed |

`MajorUpgradeProgressing` and `MajorUpgradeRetryableFailure` are both set with `Retry: true` and both require no user action. The distinction is intent: `Progressing` means the upgrade is moving forward normally; `RetryableFailure` means the operator is blocked on a prerequisite and waiting for it to resolve. If `MajorUpgradeRetryableFailure` persists for an extended period, inspect the condition message to identify the blocked dependency (for example, a backup that cannot complete due to storage pressure).

For terminal failures, review the message in status and operator logs before retrying.

### Retrying after terminal failure

Do not use a permanent `retry: true` field in the spec. For terminal failures, request a one-time retry with an annotation:

```bash
kubectl annotate postgrescluster $CLUSTER \
  platform.splunk.com/major-upgrade-retry-at="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -n $NS --overwrite
```

Use this only after the cause of the terminal failure has been corrected. Retryable failures such as temporary backup unavailability do not require this annotation.

The annotation value must be an RFC3339 UTC timestamp. It must be newer than both the `MajorUpgradeTerminalFailure` condition timestamp and the latest retry value consumed by the matching attempt. The operator records the consumed value in the message of its `MajorUpgradeRetryConsumed` condition, preserving subsecond precision across status reloads. If the annotation is absent, invalid, or not newer than either timestamp, the failed attempt remains stopped.

This makes retry edge-triggered. Reapplying the same annotation value does not retry a newer failure, including when the client clock is ahead of the controller clock. To retry again after another terminal failure, overwrite the annotation with a newer current timestamp.

A `blueGreen` attempt that the operator can no longer prove valid ignores retry timestamps; see [Retry after a failure](blue-green-upgrade.md#retry-after-a-failure).

Kubernetes annotations are string key-value metadata stored under `metadata.annotations`. They are not part of the desired spec and they are not used for resource identity or selection. Updating an annotation still changes the Kubernetes object, so the operator receives a watch event and reconciles the cluster.

### Secret rotation and upgrades

Do not rotate the superuser secret during a major-version upgrade. Plan at least **one week** of separation between any secret rotation and the upgrade in either direction.

A major-version upgrade blocks cluster reconciliation for its entire duration — which can span many passes over minutes to hours. If a rotation triggers a reconciliation change (for example an ESO-managed secret being replaced with a new object reference) while that window is open, the new credentials may not propagate in time. If the old secret is deleted or revoked before the upgrade completes, CNPG superuser authentication breaks for the duration of the upgrade and manual intervention is required to restore it before the upgrade can continue.

### After completion

After the upgrade reports `Completed` for the requested target version:

- verify application reads and writes through the normal endpoint
- confirm backup status for the upgraded cluster
- remove `spec.postgresMajorUpgradeConfig` from the tracked manifest

Example final manifest shape after a completed `17 -> 18` upgrade:

```yaml
apiVersion: platform.splunk.com/v1alpha1
kind: PostgresCluster
metadata:
  name: postgresql-cluster-prod
spec:
  images:
    postgresql:
      "17": ${TEST_PG17_IMAGE}
      "18": ${TEST_PG18_IMAGE}
    pgbouncer: ${TEST_PGBOUNCER_IMAGE}
    # Optional Secrets must exist in this PostgresCluster's namespace.
    # imagePullSecrets:
    #   - name: registry-reader
  class: postgresql-prod
  postgresVersion: "18"
```

The completion record remains in status. Keeping `postgresMajorUpgradeConfig` after completion is not required once `spec.postgresVersion` already reflects the new steady-state PostgreSQL version.

### Backup artifacts

The operator creates two named backups during a successful upgrade. Their names are recorded in `status.postgresMajorUpgradeStatus[n].backupNames`:

- `preUpgrade` — taken before any CNPG mutation; the recovery anchor if the upgrade fails
- `postUpgrade` — taken after the upgrade completes; the new baseline for the upgraded cluster

To find the backup names for the current upgrade and inspect them:

```bash
PRE_UPGRADE_BACKUP=$(kubectl get postgrescluster "${CLUSTER}" -n "${NS}" \
  -o jsonpath='{range .status.postgresMajorUpgradeStatus[*]}{.backupNames.preUpgrade}{"\n"}{end}' \
  | grep -v '^$' | tail -1)

POST_UPGRADE_BACKUP=$(kubectl get postgrescluster "${CLUSTER}" -n "${NS}" \
  -o jsonpath='{range .status.postgresMajorUpgradeStatus[*]}{.backupNames.postUpgrade}{"\n"}{end}' \
  | grep -v '^$' | tail -1)

kubectl get backups.postgresql.cnpg.io "${PRE_UPGRADE_BACKUP}" -n "${NS}" -o yaml
kubectl get backups.postgresql.cnpg.io "${POST_UPGRADE_BACKUP}" -n "${NS}" -o yaml
```

To watch backup objects as they are created during an upgrade:

```bash
kubectl get backups.postgresql.cnpg.io -n "${NS}" -w
```

Retain both backup artifacts according to your operational retention policy. The pre-upgrade backup is the only recovery path if a problem is found after the upgrade.

### Recovery from a failed upgrade

The operator does not implement an automated rollback path. If the upgrade fails at any point — including after `pg_upgrade` starts — recovery is a manual restore from the pre-upgrade backup.

The pre-upgrade backup name is recorded in `status.postgresMajorUpgradeStatus[n].backupNames.preUpgrade` before the operator makes any changes to the CNPG cluster. A `Failed` condition with reason `UpgradeUnrecoverablePreConversion` or `UpgradeUnrecoverablePostConversion` means CNPG reported an unrecoverable state during the upgrade job itself; the message on the condition explains which phase was reached.

In all cases the recovery instruction is the same: restore the cluster from the named pre-upgrade backup.

For object-storage (Barman) backups, see [Backup and restore with object storage](../protection/backup-object-storage.md).

For volume-snapshot backups, see [Restore from volume snapshot](../protection/restore-from-volume-snapshot.md).
