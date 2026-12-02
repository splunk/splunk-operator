---
title: Deploy PostgreSQL
nav_order: 10
has_children: true
---

# Deploy PostgreSQL

Use this guide to enable shared PostgreSQL on a Kubernetes cluster you administer or have permission to use. Start with an existing cluster. This guide does not cover a Splunk-operated database service.

## Shared responsibility model

TODO: Publish the shared responsibility model after review and agreement. The deployment steps below describe actions, not support commitments or ownership assignments.

## Follow the deployment path

Before you install, review the [deployment configuration](#choose-the-deployment-configuration). Keep the chart defaults where they fit your cluster.

1. [Prepare the controllers](install.md). Make sure that the operator webhook has a certificate. Use the chart's CloudNativePG controller unless you already run a compatible installation.
2. Make sure that capacity, storage, and placement fit your cluster. Choose a [backup policy](provision.md#configure-backups-before-enabling-the-cluster). Helm requires you to configure backups or set `sharedPostgres.backup.acknowledgeNoBackups: true`. Use that setting only for disposable data. Then [enable shared PostgreSQL](provision.md#enable-the-shared-helm-cluster) in the same Helm release.
3. [Check the shared deployment](verify.md). Make sure that the cluster reports `Ready`.

If you enabled backups, check the backup and run an isolated restore drill. If you configured monitoring, make sure that your collector receives metrics. The [deployment checks](verify.md) cover both tasks.

If both controllers are ready, start at step 2. If the Helm-owned cluster already exists, start at step 3. Do not create a separate cluster or application database as part of Deploy.

## Choose the deployment configuration

| Decision | When needed | What to configure |
| --- | --- | --- |
| Tools and permissions | Required | Install Helm, `kubectl`, and `jq` on the machine you use to deploy. Use `jq` to find the cluster name after provisioning. Make sure that `kubectl` points to the target cluster. You need permission to install the required Kubernetes resources, including custom resource definitions (CRDs). |
| Release images | Required | Make sure that the target cluster can pull the images. Use [Splunk's published artifacts](install.md#use-splunks-published-artifacts) by default. |
| Mirror and registry credentials | Optional | If you need a [mirror](install.md#use-a-mirror), choose it before installation. If your registry requires authentication, create image pull Secrets in the namespaces that use them. |
| Controllers | Required | Use the bundled CloudNativePG (CNPG) controller by default. If you already run a [compatible installation](install.md#use-an-existing-cnpg-installation), reuse it. If the Splunk Operator already runs, update its Helm release. |
| Webhook certificate | Required | Use cert-manager or [supply your own certificate](../../deploy/Helm.md#prerequisite-cert-manager). Kubernetes uses this certificate to verify the webhook that checks resource requests. |
| PostgreSQL server certificate | Default | The shared cluster uses CNPG certificates for database connections. No action is needed. |
| Backup policy | Required | [Configure backups or acknowledge that you do not need them](provision.md#configure-backups-before-enabling-the-cluster). Choose before you enable the shared cluster. Retention on deletion is not a backup. |
| Barman setup | Required if you enable backups | Include Barman when you install the controllers. Prepare an S3-compatible destination and credentials. Choose when to run backups and how long to keep them. |
| Initial capacity | Required | [Review the chart defaults](cluster-policy.md#size-the-cluster-before-provisioning) for instance count, CPU, memory, storage, and connections. Change them if they do not fit your workload. |
| Storage and placement | Required | Make sure that a suitable StorageClass and enough eligible nodes are available. If the defaults do not fit, [set storage and placement in Helm](cluster-policy-reference.md#choose-shared-cluster-policy). |
| PgBouncer configuration | Optional | The chart enables PgBouncer by default. Keep the defaults unless your deployment needs a different configuration. If you use one PostgreSQL instance, set `sharedPostgres.connectionPooler.readOnly: false`. |
| Monitoring | Optional | If you need to collect metrics, prepare a collector. See the [dashboard requirements](../operate/observability/postgresql-observability-dashboard.md#assumptions) and [custom-metrics guide](../operate/observability/custom-metrics.md). |

Use the [release catalog and verification guide](public-artifacts.md) when you need exact versions or verification steps.

## After deployment

After the shared cluster is ready and the applicable checks pass, use [Operate PostgreSQL](../operate/index.md) to maintain it. If setup fails, start with the diagnostics on the page for the failed step.
