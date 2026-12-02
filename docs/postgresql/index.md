---
title: PostgreSQL
parent: Operate & Manage
nav_order: 9
has_children: true
permalink: /docs/postgresql/
---

# PostgreSQL with the Splunk Operator

## Why PostgreSQL in the Splunk Operator?

Some Splunk features use PostgreSQL to store application data. PostgreSOK is the part of the Splunk Operator that sets up and manages a shared PostgreSQL cluster on Kubernetes. Use the official Splunk Operator Helm chart to enable the cluster or change its capacity. You do not need to configure each PostgreSQL instance separately.

## How it works

Helm applies the shared cluster configuration. The PostgreSOK controllers pass it to CloudNativePG. CloudNativePG runs the PostgreSQL instances on Kubernetes.

```mermaid
flowchart LR
    subgraph SOK["Splunk Operator"]
        PostgreSOK["PostgreSOK controllers"]
    end
    PostgreSOK -->|Passes cluster configuration to| CNPG["CloudNativePG"]
    CNPG -->|Runs and manages| DB["Shared PostgreSQL cluster"]
    Services["Splunk services"] -->|Connect to| DB
```

If you enable backups, Barman stores backups and the database changes needed for recovery in S3-compatible object storage.

## Plan your deployment (Day 0)

Use the [planning checklist in Deploy](deploy/index.md#choose-the-deployment-configuration). Before you install, plan cluster capacity and choose the controllers you need. Make sure that you have the required Kubernetes permissions. For exact chart and image versions, see the [public artifacts catalog](deploy/public-artifacts.md).

## Install and verify (Day 1)

Follow the [Deploy workflow](deploy/index.md#follow-the-deployment-path) to prepare the controllers. Enable the shared cluster in the same Helm release. Make sure that the cluster reports `Ready`. Run the backup, recovery, and monitoring checks that apply to your deployment. When those checks pass, use Operate to maintain the cluster.

## Operate PostgreSQL (Day 2)

If the cluster is running, use [Operate PostgreSQL](operate/index.md) or choose a task:

| What you need to do | Where to start |
| --- | --- |
| Check a running cluster or investigate a failure | [Monitor and diagnose](operate/observability/index.md) |
| Check backups, test a restore, or recover data | [Protect and recover data](operate/protection/index.md) |
| Change capacity or plan an upgrade | [Scale and upgrade](operate/maintenance/index.md) |
| Fix a connection, login, or permissions problem | [Manage database access](operate/access/index.md) |

## Shared responsibility model

TODO: Link to the public shared responsibility model
