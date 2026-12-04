# Services API

This directory defines custom resources in `services.splunk.com`. KVService is
currently the only service. API types describe the Kubernetes contract; put
reconciliation, Kubernetes client operations, and resource construction in the
owning controller and SOK implementation packages.

## Layout and naming

Keep one Go package per API group/version, with service-prefixed files:

```text
api/services/
  README.md
  v1/
    groupversion_info.go
    kvservice_types.go
    kvservice_*_test.go
    suite_test.go
    zz_generated.deepcopy.go
```

Keep new kinds in their appropriate version package, rather than creating a
subpackage per kind. Prefix each kind's types, constants, and test files with
its service name. Reserve unprefixed files for genuinely shared package code.
An existing `v1` package does not require experimental kinds to start at `v1`;
choose each kind's version deliberately and preserve released API contracts.
API versions and feature-gate maturity are separate decisions.

## Dependencies and tests

Share types only when their semantics and validation apply to every consumer.
Do not make new services inherit KVService fields or Enterprise-specific
configuration automatically. KVService currently reuses selected workload,
probe, certificate, and phase definitions from `api/enterprise/v4`. Extracting
service-neutral types is a separate follow-up; preserve existing JSON fields,
defaults, and validation when doing so.

Keep dependencies one-way: do not add imports from `api/enterprise/v4` back to
`api/services`. Keep Enterprise-only tests in Enterprise packages. Place
KVService tests and comparisons with Enterprise types in the services package,
using `package v1`, so those comparisons do not create an import cycle.

## Ownership and adding a service

1. Add service-prefixed type and test files to the selected version package.
   Keep status, validation, and dependency semantics specific to that service.
2. Register its root and list types with that package's `SchemeBuilder`. For a
   new version package, also register its `AddToScheme` in the manager and
   applicable test schemes.
3. API-level changes require approval from SOK developers, as defined in
   [CODEOWNERS](../../.gitlab/CODEOWNERS). Keep the services API directory owned
   only by SOK. Consult the service team on its API contract and assign that
   team's ownership to its controller and runtime implementation paths.
4. Wire the controller and feature gate explicitly. Update the applicable
   admission registrations, RBAC, samples, Helm templates, OLM packaging, and
   operating documentation. Registering a type alone does not enable its controller.
5. Follow the [SOK contribution guide](../../docs/develop/CodeContributionGuide.md)
   for schema markers, defaults, compatibility, generation, and validation.
   Regenerate CRDs, DeepCopy code, RBAC, and the OLM bundle through the documented
   targets; do not edit generated output by hand. Cover schema/defaulting,
   serialization, and any supported status or scale subresources in tests.

Use the existing [SOK package boundaries](../../pkg/splunk/README.md) for runtime
logic. KVService's controller currently remains under
`internal/controller/enterprise`; moving it to the services controller package
is a separate organizational follow-up.
