---
kdp: 19350
issue: https://github.com/kyverno/kyverno/issues/19350
title: Build-time CEL engine extensibility
authors:
  - "@JimBugwadia"
status: draft
created: 2026-12-19
updated: 2026-12-19
supersedes: []
superseded_by: null
prs:
  - https://github.com/kyverno/kyverno/pull/19352
---

# KDP 19350: Build-time CEL engine extensibility

- [Overview](#overview)
- [Definitions](#definitions)
- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [Proposal](#proposal)
- [Implementation](#implementation)
- [Migration (optional)](#migration-optional)
- [Security considerations](#security-considerations)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Prior art](#prior-art)
- [Unresolved questions](#unresolved-questions)
- [CRD changes (optional)](#crd-changes-optional)

## Overview

Kyverno's CEL policy engines use a fixed set of CEL libraries, a fixed set of
evaluation modes, and startup code that other programs can't import. To add a
CEL function or a payload type today, you either change Kyverno itself or copy
large parts of it into a separate server.

This KDP makes the Kyverno SDK (`github.com/kyverno/sdk`) the single place
where CEL environments, libraries, policy compilers, and engine components are
defined, and makes each of them extensible when you compile a binary. You can
then build your own Kyverno distribution that adds CEL libraries and payload
types, and that reuses the standard policy types, the CLI, and the admission
and reporting components. The stock `kyverno` binary becomes the default
distribution, built through the same extension points.

## Definitions

- Library: a named, versioned set of CEL functions, types, and variables that
  can be added to a CEL environment, for example `http`, `resource`, or a
  third-party `karta` library.
- Registry: the set of libraries and payload types available to a
  distribution.
- Dependencies: runtime services that a library needs, such as a Kubernetes
  client, the global context store, or image data. A host supplies them.
- Payload type: what a policy evaluates, together with the CEL declarations of
  `object` and related variables. Kubernetes resources and JSON are the two
  payload types that exist today, as evaluation modes.
- Host: the process that runs an engine, such as the admission controller, the
  background controller, or the CLI.
- Distribution: a binary built from the SDK with a specific registry.
- Engine class: a policy field that names the distribution that owns a policy,
  similar to `IngressClass` or `GatewayClass`.

## Motivation

### Integrations copy the engine

Several integrations need CEL functions or payload types that Kyverno doesn't
have:

- kyverno-authz evaluates HTTP and Envoy requests with its own Go types,
  library, evaluation mode, compiler, and server.
- The nono approval prototype repeats that pattern.
- Workload-map asks for CEL helpers that read workload structure across custom
  resources ([#18547](https://github.com/kyverno/kyverno/issues/18547)).
- [KDP 18479](../18479-schema-driven-cel-processing/README.md) needs a new
  payload type.

Each integration either asks for its library to be added to Kyverno core, or
builds and maintains a copy of large parts of Kyverno. Neither scales. Adding
ecosystem libraries to core increases Kyverno's dependencies, attack surface,
and release coupling. Copies drift from Kyverno's cost limits, guards, and
policy semantics.

### The current code blocks extension

The `main` branches of `kyverno/kyverno` and `kyverno/sdk` have these
obstacles:

1. Library lists are hardcoded for each policy type. For example,
   `createBaseVpolEnv` in `pkg/cel/policies/vpol/compiler/compiler.go` lists
   every library, and the `mpol`, `dpol`, and `gpol` compilers repeat similar
   lists.
2. Library dependencies come from global state. `libs.Context` in
   `pkg/cel/libs/context.go` combines the context interfaces of every built-in
   library, so a third-party library can't add its own. The context is reached
   through the global `libs.LibraryContext`, which the CLI reassigns in several
   places. Registry settings come from `registryconfig.Global()`.
3. There are two base environments. `extensions/cel/compiler/env.go` in the SDK
   has diverged from `pkg/cel/compiler/env.go` in Kyverno. The SDK version has
   no versioned `Lists` or `Strings` options, no cost library, and no `orValue`
   compatibility. Cost limits, request budgets, external call guards, and the
   tracing guard for functions that must not run twice exist only in Kyverno.
4. Policy compilers and engines live in Kyverno. The compilers and engines for
   `ValidatingPolicy`, `MutatingPolicy`, `DeletingPolicy`, `GeneratingPolicy`,
   and `ImageValidatingPolicy` are under `pkg/cel/policies/`, so a separate
   program can't reuse the standard policy types.
5. Evaluation modes are a closed list. The `ValidatingPolicy` compiler accepts
   `Kubernetes` and `JSON`, and rejects any other mode.
6. Startup code can't be imported. The webhook server, certificate handling,
   policy cache, and reports are wired in `cmd/kyverno` and `cmd/internal`.

## Goals and non-goals

Goals:

- Let you add CEL libraries and payload types to a Kyverno build with Go code,
  without changing Kyverno.
- Let a custom distribution reuse the standard policy types, CLI, and host
  components.
- Let stock Kyverno and custom distributions run in the same cluster without
  conflicts.
- Keep the behavior of the stock `kyverno` binary unchanged.
- Prepare the registry for runtime extensions in a later KDP.

Non-goals:

- Loading libraries at runtime, including `CELFunctions` resources, WASM
  modules, and Go plugins, which a later KDP covers.
- Adding any third-party library, such as a Karta library, to Kyverno core.
- Defining the schema-driven payload type, which
  [KDP 18479](../18479-schema-driven-cel-processing/README.md) covers.
- Changing the semantics of existing policy types.

## Proposal

### How the pieces fit

```mermaid
flowchart TB
    subgraph SDK["kyverno/sdk"]
        R[Registry]
        L1[Built-in libraries]
        P1[Built-in payload types]
        C[Policy compilers and engines]
        H[Host components]
        L1 --> R
        P1 --> R
        R --> C
        C --> H
    end
    K["kyverno binary (default distribution)"] --> H
    X["Custom distribution"] --> H
    XL[Third-party libraries] --> X
    XP[Third-party payload types] --> X
```

### Build a distribution

You write a small Go program that adds your libraries to the built-in registry
and starts a host:

```go
package main

import (
    "github.com/kyverno/sdk/builtin"
    "github.com/kyverno/sdk/extensions/cel/library"
    "github.com/kyverno/sdk/host/admission"

    karta "github.com/example/karta-kyverno/lib"
)

func main() {
    registry := library.NewRegistry(
        builtin.Libraries()...,           // what stock Kyverno has
    ).With(karta.Library())               // your additions

    admission.Run(
        admission.WithRegistry(registry),
        admission.WithEngineClass("karta"),
    )
}
```

You build a matching CLI the same way, so `kyverno test` and `kyverno apply`
compile the same policies as your controller:

```go
cli.Execute(cli.WithRegistry(registry))
```

The package names in these examples are illustrative. The final layout is
decided during implementation.

### Write a library

A library implements one interface. The built-in libraries implement the same
interface:

```go
type Library interface {
    Name() string                    // "karta"
    Version() *version.Version
    Applies(PolicyType, PayloadType) bool
    Traits() Traits
    EnvOptions(Dependencies) ([]cel.EnvOption, error)
}

type Traits struct {
    ReadOnly      bool // never writes to the cluster or external systems
    ExternalCalls bool // counts against the request budget
    NotRepeatable bool // excluded from trace re-runs
    Cost          checker.CostEstimator
}
```

`Traits` declares behavior that Kyverno's compiler enforces today through
hardcoded checks. For example, a library that makes external calls is charged
against the request budget, and a library that must not run twice is skipped
when a trace re-runs an expression.

A library asks for dependencies by key, and the host supplies them:

```go
client, ok := deps.Lookup(library.KubernetesClient)
```

### Declare libraries and the engine in a policy

A policy names the distribution that owns it and the libraries it needs beyond
the built-in ones:

```yaml
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: allowed-workload-images
spec:
  evaluation:
    engine: karta
    libraries:
      - name: karta
        version: v1
  matchConstraints:
    resourceRules:
      - apiGroups: [kubeflow.org]
        apiVersions: [v1]
        resources: [pytorchjobs]
        operations: [CREATE, UPDATE]
  validations:
    - expression: >-
        karta.podTemplates(object).all(t,
          t.spec.containers.all(c, c.image.startsWith('ghcr.io/example/')))
```

Each controller evaluates only the policies whose `engine` matches its own
engine class. Policies without `engine` belong to stock Kyverno, so existing
policies keep working.

A controller reports a clear status instead of a raw compile error when it
can't compile a policy:

```yaml
status:
  conditions:
    - type: Ready
      status: "False"
      reason: LibraryNotFound
      message: library "karta" version v1 is not registered in engine "karta"
```

The CLI reports the same error.

### Adoption

- Integration authors build distributions from the SDK instead of copying
  Kyverno code.
- Policy authors use the standard policy types, and add `engine` and
  `libraries` only when a policy needs a custom distribution.
- Cluster operators can run stock Kyverno and custom distributions side by
  side. Each one owns the policies for its engine class.

## Implementation

The work is split into phases. Each phase can ship on its own, and phase A
changes no behavior. This KDP specifies phases A and B in detail. Phases C and
D are outlined, and can move to their own KDPs if their open questions need
separate review.

### Phase A: registry and environment builder

1. Add the `Library` interface, `Traits`, and `Dependencies` to the SDK.
2. Wrap each built-in library in the interface. The existing libraries already
   expose `LibraryName`, `CompileOptions`, and `ProgramOptions`, so each
   wrapper is small. The `readOnly` option recently added to the `resource`
   and `http` libraries maps to `Traits.ReadOnly`.
3. Add a `Registry` and an environment builder. A registry can notify
   subscribers when it changes. Nothing changes a registry in this KDP, but a
   later KDP for runtime extensions uses the notifications to recompile
   policies.
4. Move the base environment from `pkg/cel/compiler` into the SDK as the only
   copy, including versioned environment sets, the cost library, the request
   budget, external call guards, and tracing support. Remove the divergent SDK
   copy.
5. Change the Kyverno compilers to build their environments from a registry
   that they receive, instead of from hardcoded lists. `builtin.Libraries()`
   returns the current set.
6. Replace `libs.Context` and `libs.LibraryContext` with `Dependencies` for
   each engine, and pass registry settings explicitly instead of through
   `registryconfig.Global()`.

Proof: existing unit, conformance, and Chainsaw tests pass without changes,
and CEL cost estimates for existing test policies don't change.

### Phase B: policy compilers in the SDK, engine class, and CLI

1. Move the compiler and engine for `ValidatingPolicy` from
   `pkg/cel/policies/vpol` into the SDK, together with the matching, autogen,
   and exception packages they use. Kyverno imports them back.
2. Add `spec.evaluation.engine` and `spec.evaluation.libraries` to the policy
   APIs (see [CRD changes](#crd-changes-optional)), with the status reasons
   described above.
3. Export the CLI root command with options, so a distribution builds its own
   CLI, and remove the global context assignments from the CLI.

At the end of phase B, a distribution can add libraries to `ValidatingPolicy`
and test those policies with its own CLI.

### Phase C: other policy types and payload types

1. Move the compilers and engines for `MutatingPolicy`, `DeletingPolicy`,
   `GeneratingPolicy`, and `ImageValidatingPolicy` into the SDK.
2. Replace the closed list of evaluation modes with a `PayloadType` interface
   that provides a name, the CEL declarations for `object` and related
   variables, a decoder, and match semantics. `Kubernetes` and `JSON` become
   built-in payload types. The payload type from
   [KDP 18479](../18479-schema-driven-cel-processing/README.md) becomes
   another implementation, which a distribution can register when it's built.

### Phase D: host components, releases, and tooling

1. Export reusable host components from the SDK: the admission handler, the
   policy source and cache, the webhook configuration controller, certificate
   handling, reports, and metrics. Kyverno's `cmd` packages compose them.
2. Tag semantic-version SDK releases, and document which packages are stable
   extension APIs. Kyverno currently consumes the SDK as a pseudo-version.
3. Document the `cel-go` and `k8s.io/apiserver` versions that each SDK release
   supports, so libraries built against them stay compatible.
4. Provide a conformance test kit for libraries. It checks determinism, cost
   estimates, behavior when a trace re-runs an expression, and that declared
   traits such as `ReadOnly` hold.
5. Optionally, provide a builder that generates a distribution, its CLI, an
   image, and a Helm chart from a manifest of library modules.

## Migration (optional)

- Policy authors: no changes. Policies without `spec.evaluation.engine` behave
  as they do today.
- Cluster operators: no changes for stock Kyverno.
- SDK consumers, such as kyverno-authz: Go APIs move between packages, and the
  global library context is removed. Each phase lists the moved packages in
  its release notes, and the old packages remain as deprecated aliases for one
  minor release where practical.

## Security considerations

- Stock Kyverno: phase A only restructures code, so the stock binary keeps the
  same libraries, cost limits, and guards. The phase A proof checks that cost
  estimates don't change.
- Third-party code: a custom distribution runs third-party Go code in the
  admission path. Kyverno doesn't review it, and operators must trust the
  distribution they install, as they do for any admission controller.
- Permissions: a library receives only the dependencies its host supplies. The
  Kubernetes client it gets carries the RBAC of the distribution's service
  account, so a distribution's Helm chart must grant only what its libraries
  need.
- Cost and time limits: libraries written in Go can do work that CEL's static
  cost estimator can't see. Hosts keep the per-expression runtime cost limit
  and the request deadline for every library, and the conformance kit checks
  that a library honors context cancellation.
- Declared traits: `ReadOnly` and `ExternalCalls` are claims made by library
  authors. The compiler uses them to apply the same guards it applies to
  built-in libraries, and the conformance kit tests them, but it can't prove
  them for arbitrary code.
- Engine class: a policy with an `engine` value that no controller serves is
  not enforced. Creating a policy already requires permission to create it,
  and that permission is the same as permission to leave a policy out, so the
  field adds no new way to avoid enforcement. Controllers report policies for
  unknown engine classes so that a typo doesn't go unnoticed.
- Admission failure behavior: each distribution registers its own webhook
  configurations with its own failure policy. A distribution that is down
  affects only the policies of its engine class.

## Drawbacks

- The SDK becomes a public extension API. Kyverno maintainers commit to
  versioning it and keeping it compatible.
- Moving the policy compilers into the SDK is a large refactor across several
  releases, and it touches code that makes security decisions.
- Distributions must match the `cel-go` and Kubernetes versions of the SDK,
  which can cause dependency conflicts for library authors.
- Running several distributions adds webhook calls and operational overhead
  for clusters that use them.

## Alternatives

- Do nothing: integrations keep copying Kyverno code, and requests to add
  ecosystem libraries to core keep coming.
- Add each ecosystem library to core: simplest for users, but increases
  dependencies and attack surface, and couples Kyverno releases to other
  projects.
- Start with runtime extensions, such as a `CELFunctions` resource or WASM:
  these need the same registry, dependency, and trait foundations, plus
  answers about supply chain trust and cost estimates for code Kyverno can't
  inspect. Building the foundations first lowers the risk.
- Go plugins: they work only on Linux with cgo, need identical toolchain and
  dependency versions, and can't be unloaded.
- External calls: an integration exposes an HTTP service that policies call.
  This works today, but adds latency and an availability dependency at
  admission, and can't add typed CEL functions.

## Prior art

- OpenTelemetry Collector Builder: builds a collector distribution from a
  manifest of component modules.
- Caddy `xcaddy` and k6 `xk6`: build custom binaries with Go modules added at
  build time.
- CoreDNS: selects plugins at build time through `plugin.cfg`.
- Kubernetes scheduler framework: out-of-tree plugins are compiled into a
  custom scheduler binary.
- Open Policy Agent: custom built-in functions are registered in Go and
  compiled into a custom OPA binary.
- `cel-go`: the `cel.Library` interface and versioned extension libraries,
  which this KDP builds on.

## Unresolved questions

Before acceptance:

- Should phases C and D stay in this KDP, or move to separate KDPs once phases
  A and B are accepted?
- The name and placement of the engine class field, and whether it belongs in
  `spec.evaluation` or at the top level of the policy spec.
- Whether built-in libraries stay implicit for every policy, or whether
  policies eventually declare every library they use.
- Whether host components live in the SDK or in exported packages of
  `kyverno/kyverno`.

During implementation:

- The final package layout of the SDK.
- How policy reports identify the distribution that produced a result.
- How cost estimates work for libraries that can't provide a precise
  estimator.

Out of scope:

- Runtime extensions, including `CELFunctions` resources and WASM modules.
- Any specific third-party library.

## CRD changes (optional)

Add two optional fields to the `evaluation` configuration of
`ValidatingPolicy`, `MutatingPolicy`, `DeletingPolicy`, `GeneratingPolicy`,
`ImageValidatingPolicy`, and their namespaced variants:

```yaml
spec:
  evaluation:
    # Optional. The engine class that owns this policy. When empty, the
    # policy belongs to the default engine.
    engine: karta
    # Optional. Libraries the policy needs in addition to the built-in
    # libraries of its engine.
    libraries:
      - name: karta
        version: v1
```

Add the `LibraryNotFound` and `PayloadTypeNotFound` reasons to the `Ready`
condition. A controller doesn't update the status of a policy that belongs to
another engine class.
