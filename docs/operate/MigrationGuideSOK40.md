---
title: 4.0 Migration Guide
parent: Operator Upgrades
grand_parent: Operate & Manage
nav_order: 1
---

# Migration guide: Splunk Operator 4.0

SOK 4.0 introduces Postgres-backed KVService. Migration from splunk-embedded KVStore is required and it can be performed in 2 paths:
1. While the deployment stays on Splunk Enterprise 10.9
2. During the rollout to 10.9

Upgrading Splunk in SOK 4.0 requires configured KVService in each namespace with Splunk nodes.


**Staged path** · Stay on Splunk Enterprise 10.9

```mermaid
%%{init: {"flowchart": {"rankSpacing": 32, "curve": "linear"}}}%%
flowchart LR
    accTitle: Staged KV Store migration on Splunk Enterprise 10.9
    accDescr: Start on SOK 3.3 and Splunk Enterprise 10.9. Upgrade SOK to 4.0 while keeping Splunk Enterprise at 10.9. Prepare PostgreSQL and KVService, then migrate KV Store.

    start("SOK 3.3<br/>Splunk 10.9") --> operator("Upgrade SOK to 4.0")
    operator --> prepare("Prepare PostgreSQL<br/>and KVService")
    prepare --> migrate("Migrate KV Store")

    classDef step fill:#f5f2ff,stroke:#9c8cd5,color:#302757,stroke-width:1.5px
    class start,operator,prepare,migrate step
    linkStyle default stroke:#605877,stroke-width:1.7px
```

**Combined path** · Upgrade to Splunk Enterprise 10.9

```mermaid
%%{init: {"flowchart": {"rankSpacing": 32, "curve": "linear"}}}%%
flowchart LR
    accTitle: Combined Splunk 10.9 upgrade and KV Store migration
    accDescr: Start on SOK 3.x and Splunk 10.2 through 10.6. Upgrade SOK to 4.0, then prepare PostgreSQL and KVService. Upgrade Splunk to 10.9 and migrate KV Store in the same workload rollout.

    start("SOK 3.X<br/>Splunk 10.2-10.6") --> operator("Upgrade SOK to 4.0")
    operator --> prepare("Prepare PostgreSQL<br/>and KVService")
    prepare --> rollout("One Step:<br/>- upgrade to Splunk 10.9<br/> - migrate KV Store<br/>")

    classDef step fill:#edf4ff,stroke:#7e9dca,color:#183760,stroke-width:1.5px
    class start,operator,prepare,rollout step
    linkStyle default stroke:#605877,stroke-width:1.7px
```

## 1. Upgrade SOK to 4.0

**Owner** · SOK

## 2. Prepare PostgreSQL

**Owner** · PostgreSQL

## 3. Set up KVService

**Owner** · KVService

## 4. Migrate MongoDB-backed KV Store

**Owner** · KVService

### Option A: Migrate while staying on Splunk Enterprise 10.9

**Owner** · KVService

###  Option B: Upgrade to Splunk Enterprise 10.9 and migrate in the same rollout

**Owner** · KVService

## 5. Verify KV Store migration

**Owner** · KVService
