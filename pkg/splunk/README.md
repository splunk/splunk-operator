# pkg/splunk — Package Architecture

## Overview

Domain logic is organized **by concern** with a strict layered import
direction. The `enterprise/` package is legacy — it is being incrementally
decomposed into the packages described below.

```
pkg/splunk/
├── client/           1:1 external-API wrappers (Splunk REST, storage SDKs)
├── common/           Types, interfaces, constants — no business logic
├── enterprise/       LEGACY — shrinks over time, eventually deleted
├── reconcile/        Shared reconciliation policy and per-CR orchestration
├── workflow/         Multi-step, CR-agnostic state-change workflows
├── splunkconfig/     Splunk configuration builders — pure functions, no I/O, no K8s types
├── resources/        K8s object builders — pure functions, no I/O
├── k8sops/           K8s API read/apply/diff/merge
├── validation/       Admission webhooks and CR spec validation
│   └── versionpolicy/  Read-only Splunk image prerequisite evaluation
├── test/             Shared test helpers
└── util/             Stateless helpers — no CRD type imports
```

## Import Rules

Imports flow **downward only**. A package may import packages below it in this
table but never above it. Packages at the same level (e.g. two `reconcile/`
sub-packages) must never import each other.

```
 ┌─────────────────┐
 │  reconcile/<cr> │  Reads CR, builds objects, applies, delegates workflows
 └──┬───┬───┬───┬──┘
    │   │   │   │
    │   │   │   ▼
    │   │   │  workflow/<domain>   Multi-step stateful operations
    │   │   │   │
    │   │   ▼   ▼
    │   │  client/<system>        External API wrappers
    │   │
    │   ▼
    │  k8sops/                    K8s API CRUD, diff/merge, finalizers
    │   │
    ▼   ▼
   resources/                     K8s object construction (no I/O)
    │
    ▼
   util/                          Stateless helpers
    │
    ▼
   common/                        Types, interfaces, constants
```

Packages may also import the CRD types they operate on from `api/<group>/<version>`.

| Package | Purpose | Allowed imports from `pkg/splunk/` |
|---|---|---|
| `common/` | Types, interfaces, constants | _(none)_ |
| `util/` | Stateless helpers, naming, events | `common/` |
| `client/<system>/` | 1:1 external API wrappers | `common/`, `util/` |
| `splunkconfig/` | Splunk conf builders (pure functions) | `common/`, `util/` |
| `resources/` | K8s object builders (pure functions) | `common/`, `util/` |
| `k8sops/` | K8s API CRUD, diff/merge, finalizers | `common/`, `util/`, `resources/` |
| `workflow/<domain>/` | Multi-step stateful workflows and shared dependency resolution | `common/`, `util/`, `client/`, `resources/` |
| `workflow/config/` | Configuration dependency resolution and defaults delivery | `common/`, `util/`, `client/`, `resources/`, `k8sops/`, `splunkconfig/` |
| `validation/` | Admission webhooks and CR spec validation | `common/`, `util/`, `validation/versionpolicy/` |
| `validation/versionpolicy/` | Splunk image prerequisite evaluation | `common/`, `util/`, `k8sops/` |
| `reconcile/` | Reconciliation policy shared by multiple CRDs | `common/`, `util/`, `resources/`, `k8sops/`, `client/`, `workflow/`, `validation/versionpolicy/` |
| `reconcile/<cr>/` | Per-CR orchestration loop | `common/`, `util/`, `resources/`, `k8sops/`, `client/`, `workflow/`, `validation/versionpolicy/` |

## Package Details

### `reconcile/` and `reconcile/<cr>/`

The root package owns reconciliation policy shared by multiple Custom Resource
types. Each CR-specific sub-package owns a thin orchestration loop:

1. Read the CR and current cluster state
2. Build desired K8s objects via `resources/`
3. Apply them via `k8sops/`
4. Delegate multi-step operations to `workflow/<domain>/`
5. Write status and decide requeue

Sub-packages: `clustermanager/`, `indexercluster/`, `ingestorcluster/`,
`kvservice/`, `licensemanager/`, `monitoringconsole/`, `searchheadcluster/`, `standalone/`

### `workflow/<domain>/`

Multi-step, stateful operations that are consumed by one or more `reconcile/`
packages. These are CR-agnostic — they operate on domain concepts, not specific
CRD types.

| Sub-package | Scope |
|---|---|
| `appframework/` | Bundle discovery, staging, scheduling, push |
| `bootstrap/` | First-time init, admin secret seeding |
| `config/` | Configuration dependency resolution, immutable defaults delivery, garbage collection |
| `indexercluster/` | Peer decommission, rebalance wait, scale-down |
| `shc/` | Captain election, member join/drain |
| `telapp/` | SOK telemetry collection and sending |
| `upgrade/` | Rolling upgrade sequencing, version gating |

`appframework/` has two consumers: the legacy `reconcile/<cr>/` packages (driven by a CR's embedded `appRepo`/`AppFrameworkConfig` field) and `pkg/appmanagement/app/` (the `App` CRD, `apps.splunk.com/v1alpha1`), which reaches it through the `pkg/splunk/appframework.AppEngine` interface. Both share the same install pipeline: phase tracking, deploy status, and the `splunk install app` invocation on target pods. Package resolution/download for the `App`/`AppSource` path is separate, newer code in `pkg/appmanagement/providers/` (its own `Provider` per backend: S3, GCS, Azure Blob, Git, Splunkbase), independent of this package's own remote-data-client handling for the embedded path; the two currently coexist rather than sharing one implementation.

`workflow/config` owns shared Kubernetes-backed configuration dependency
resolution, including resolving a same-namespace NoahCluster and its credential
Secret. It also resolves namespace-selected KVService client settings and delivers
the generated entries through immutable defaults ConfigMaps. It may validate
connection inputs and construct an authenticated client
without making a Noah network request.

The resolved credential remains sensitive even when returned as a defensive
copy. Callers may use it only for Noah client construction or Secret-backed
workload provisioning; it must never enter ConfigMaps, status, events, logs, or
command arguments.

Noah HTTP calls, HMAC signing, response parsing, and protocol errors remain in
`client/noah`.
Indexer-specific membership and lifecycle decisions belong in
`workflow/indexercluster`; SHC-specific lifecycle decisions belong in
`workflow/shc`. Kubernetes object construction belongs in `resources`, while
Kubernetes mutation, status, conditions, events, and requeue decisions remain
with reconciliation.

### `resources/`

Pure-function builders for Kubernetes objects (StatefulSets, Services,
ConfigMaps, PVCs, volumes, probes, labels, env vars). Takes specs as input,
returns constructed objects. No `client.Create/Update`, no external API calls.

### `k8sops/`

Kubernetes API layer — read, create-or-update with diff/merge, and finalizer
execution.

### `client/<system>/`

1:1 wrappers around external APIs. Takes inputs, makes the call, returns the
parsed result. No scheduling, no multi-step logic, no K8s client I/O.

| Sub-package | Scope |
|---|---|
| `splunk/` | Splunk REST API (cluster, searchhead, indexer, license) |
| `noah/` | Noah membership, bucket-map, and lifecycle API |
| `storage/{aws,azure,gcp,minio}/` | Object storage SDKs |
| `queue/` | Queue / pub-sub (future) |

### `validation/`

Admission webhooks and CR spec validation.

### `validation/versionpolicy/`

Shared policy evaluation for admission and reconciliation. It resolves
applied images and retained workload state before calling the configured
`common.SplunkVersionPolicy`. Admission owns rejection responses, and
reconciliation owns status conditions, events, and retries.

### `enterprise/` (LEGACY)

The original monolithic package. Code migrates out incrementally — App Framework
files remain here until the App CR fully replaces them, at which point the
package is deleted.

## Where to Put New Code

| I'm writing... | Target package |
|---|---|
| Reconciliation policy shared by multiple CRDs | `reconcile/` |
| A new CRD reconciler | `reconcile/<cr>/` |
| A multi-step operation (upgrade, decommission, etc.) | `workflow/<domain>/` |
| Noah configuration dependency resolution | `workflow/config/` |
| An IndexerCluster- or SHC-specific Noah lifecycle decision | `workflow/indexercluster/` or `workflow/shc/` |
| A Noah HTTP/HMAC operation or protocol type | `client/noah/` |
| A Splunk configuration builder (role conf, queue stanzas) | `splunkconfig/` |
| A K8s object builder (StatefulSet, Service, etc.) | `resources/` |
| A Splunk REST API call | `client/splunk/` |
| An object-storage SDK call | `client/storage/<provider>/` |
| An admission webhook | `validation/` |
| A change to existing enterprise logic | `enterprise/` (for now — migrate in Phase 2) |

## Documentation Convention

Every package has a `doc.go` file documenting its purpose and allowed imports.
Run `go doc ./pkg/splunk/<package>` to see it.
