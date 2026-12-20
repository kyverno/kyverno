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
- [Future work](#future-work)

## Overview

Kyverno's CEL policy engines use a fixed set of CEL libraries, a fixed set of
evaluation modes, and startup code that other programs can't import. To add a
CEL function or a payload type today, you either change Kyverno itself or copy
large parts of it into a separate server.

This KDP lets you build your own Kyverno distribution: the standard Kyverno
controllers and CLI, compiled with extra CEL libraries and payload types that
you write in Go. The stock Kyverno binaries become the default distribution,
built through the same extension points. Your distribution replaces stock
Kyverno in a cluster. This KDP doesn't change any policy API.

### Key concepts

A Kyverno distribution is a set of binaries (the controllers and the CLI) that
you build with one extension set. The extension set holds libraries and
payload types. A library is a versioned bundle of CEL types, variables,
constants, and functions, and each function overload declares its effects,
which the host uses to apply request budgets, trace re-run rules, and runtime
cost limits. The host supplies the dependencies that a library needs, such as
a Kubernetes client. A payload type defines what `object` is and how it's
decoded and matched. `Kubernetes` and `JSON` are built in, and schema-driven
types from [KDP 18479](../18479-schema-driven-cel-processing/README.md) plug in
the same way. For each policy, the environment builder combines the base
environment with the libraries that apply to the policy's scope, and the
policy type's compiler and evaluator use the result.

## Definitions

- Library: a named, versioned set of CEL functions, types, variables, and
  constants, for example `http`, `resource`, or a third-party `karta` library.
- Extension set: the libraries and payload types that a distribution is built
  with. It's an in-memory Go value, not a container registry.
- Scope: what the environment builder knows about the policy it builds an
  environment for: the policy type, payload type, policy namespace, and
  compatibility version.
- Effects: what a function overload does beyond computing a value: nothing,
  reads, external calls, or writes.
- Dependencies: runtime services that a library needs, such as a Kubernetes
  client, the global context store, or image data. A host supplies them.
- Payload type: what a policy evaluates, together with the CEL declarations of
  `object` and related variables. Kubernetes resources and JSON are the two
  payload types that exist today, as evaluation modes.
- Host: a process that compiles and evaluates policies, such as the admission
  controller, the background controller, the reports controller, the cleanup
  controller, or the CLI.
- Distribution: the set of host binaries built with one extension set.
- Engine: the compiler and evaluator for one policy type, such as
  `ValidatingPolicy`.

There are three kinds of version in this KDP:

- Library version: the version of a library's own API, such as `karta` v1.
- Compatibility version: the existing `KyvernoVersion` gate in
  `pkg/cel/compiler/env.go`, which `VersionedEnvOptions` uses to keep stored
  expressions compiling across Kyverno releases.
- SDK version: the semantic version of the `kyverno/sdk` module.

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
   places. Image registry settings come from `registryconfig.Global()`.
3. There are two base environments. `extensions/cel/compiler/env.go` in the SDK
   has diverged from `pkg/cel/compiler/env.go` in Kyverno. The SDK version has
   no versioned `Lists` or `Strings` options, no cost library, and no `orValue`
   compatibility. Runtime cost limits, request budgets, external call guards,
   and the tracing guard for functions that must not run twice exist only in
   Kyverno, and the two repositories use different `cel-go` versions.
4. Guards are keyed by function name. The guard decorator in
   `pkg/cel/compiler/guards.go` and the `notRepeatableCalls` list in
   `pkg/cel/compiler/external_calls.go` name built-in functions, so a
   third-party function gets no guards.
5. Evaluation modes are a closed list. The `ValidatingPolicy` compiler accepts
   `Kubernetes` and `JSON`, and rejects any other mode.
6. Startup code can't be reused. Each binary under `cmd/` builds its own
   library context and wiring in `main`, so a distribution can't start a
   standard controller with different libraries.

## Goals and non-goals

Goals:

- Let you add CEL libraries and payload types to a Kyverno build with Go code,
  without changing Kyverno.
- Let a distribution run the standard controllers and CLI, with the standard
  policy types, as soon as the first phase ships.
- Apply Kyverno's cost limits, request budgets, and trace guards to every
  library, including third-party libraries.
- Keep the behavior of the stock Kyverno binaries unchanged.

Non-goals:

- Running a custom distribution next to stock Kyverno in the same cluster.
  See [Future work](#future-work).
- Changing any policy API. This KDP adds no fields and no resources.
- Loading libraries at runtime, including `CELFunctions` resources, WASM
  modules, and Go plugins.
- Adding any third-party library, such as a Karta library, to Kyverno core.
- Defining the schema-driven payload type, which
  [KDP 18479](../18479-schema-driven-cel-processing/README.md) covers.
- Moving the policy compilers and engines into the SDK.

## Proposal

### How the pieces fit

```mermaid
flowchart TB
    subgraph SDK["kyverno/sdk (experimental extension API)"]
        I[Library and PayloadType interfaces]
        B[Environment builder and base environment]
        G[Guards and runtime cost]
    end
    subgraph KY["kyverno/kyverno"]
        BL[Built-in libraries]
        E[Policy engines]
        M["cmd/* Main(opts...)"]
    end
    BL --> I
    E --> B
    B --> G
    M --> E
    S["Your extension set: built-ins + your libraries"] --> M
    D["Your distribution: controllers + CLI"] --> M
```

### Build a distribution

Each Kyverno binary exports its `main` as a function that takes options. You
write one small program for each binary that you need, all with the same
extension set:

```go
package main

import (
    "github.com/kyverno/kyverno/cmd/kyverno/app"
    "github.com/kyverno/kyverno/pkg/builtin"
    "github.com/kyverno/sdk/extensions"

    karta "github.com/example/karta-kyverno/lib"
)

func main() {
    set := extensions.NewSet(builtin.Extensions()...).
        WithLibrary(karta.Library())

    app.Main(app.WithExtensions(set))
}
```

You build the background, reports, and cleanup controllers, and the CLI, the
same way. Every host in a distribution must use the same extension set, or
background scans and reports fail to compile policies that admission accepts.
The SDK provides `extensions.Set.Fingerprint()`, and each host reports it at
startup so that a mismatch is visible.

Your distribution replaces stock Kyverno: you install it with the Kyverno Helm
chart and your own images. Your policies use the standard policy types, with
no new fields:

```yaml
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: allowed-workload-images
spec:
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

A host that lacks the `karta` library rejects this policy with a compile
error, as it does today for any unknown function.

The package names in these examples are illustrative. The final layout is
decided during implementation.

### Write a library

Phase A defines one interface for libraries. The built-in libraries implement
it first:

```go
type Library interface {
    Name() string                                  // "karta"; also the function prefix
    Version() *version.Version                     // library version
    Requires() []DependencyKey                     // checked at startup
    Applies(Scope) bool
    Functions(Scope) []FunctionTraits              // effects and cost, by overload ID
    EnvOptions(Scope, Dependencies) ([]cel.EnvOption, error)
}

type Scope struct {
    PolicyType    PolicyType
    PayloadType   PayloadType
    Namespace     string           // empty for cluster-scoped policies
    Compatibility *version.Version // compatibility version
}

type FunctionTraits struct {
    Function   string
    OverloadID string
    Effects    Effects             // required; the builder rejects EffectsUnset
    Repeat     Repeat              // required; the builder rejects RepeatUnset
    Cost       RuntimeCost         // optional; nil uses the generic cost rule
}

type Effects int

const (
    EffectsUnset Effects = iota
    Pure                 // computes a value only
    Reads                // reads cluster or cached state
    ExternalCalls        // calls outside the process; counts against the request budget
    Writes               // changes cluster or external state
)

// Repeat says whether a trace re-run may call the overload again.
type Repeat int

const (
    RepeatUnset   Repeat = iota
    Repeatable           // same inputs give the same result, with no side effects
    NotRepeatable        // may return a different result or have side effects
)
```

`Effects` and `Repeat` are separate because a function can read without side
effects and still not be repeatable. The built-in libraries map to the
current behavior: every function in today's not-repeatable list
(`http.Get`, `http.Post`, `resource.Get`, `resource.List`, `resource.Post`,
`image.GetMetadata`, the image verification functions, `random`, and
`time.now`) is `NotRepeatable`.

A library still returns `cel.EnvOption` values, so the built-in libraries,
which use native types, closures, and registration order, wrap without
rewrites. The environment builder adds the rules that the library can't
bypass:

- Traits table: every function that a library's options register must have an
  entry in `Functions` for each overload. After it builds an environment, the
  builder lists every overload in the environment with `cel.Env.Functions()`,
  including overloads that an option closure registered, and fails if any
  overload has no entry, or has `EffectsUnset` or `RepeatUnset`. A forgotten
  or hidden function fails closed.
- Names: a third-party library's functions and variables must start with the
  library name, such as `karta.podTemplates`. The builder rejects duplicate
  names across libraries. Built-in libraries keep their current names.
- Guards: guards don't wrap handlers. The guard decorator is an interpreter
  decorator, so it sees every function call in a compiled program, however
  the function was registered. The builder feeds the traits table into the
  decorator and the not-repeatable list that today name built-in functions.
  `ExternalCalls` counts against the request budget, and `NotRepeatable`
  overloads aren't called again when a trace re-runs an expression.
- Runtime cost: `RuntimeCost` plugs into Kyverno's runtime cost estimator
  (`pkg/cel/compiler/cost.go`), not into the static checker. A library can
  price a call higher than the generic rule, but never lower.
- Ordering: the builder owns the order of options. Library options are added
  before the cost library, which must stay the last function-registering
  option.
- Request context: the guard decorator injects the request context into every
  overload, including global functions such as `karta.podTemplates(object)`,
  and not only member functions on bound variables, which is how request
  values reach functions today.

A library gets dependencies through typed keys, and the host checks
`Requires()` at startup so that a missing dependency fails before any policy
compiles:

```go
var KubernetesClient = extensions.NewDependencyKey[dynamic.Interface]("kubernetes-client")

client := extensions.Get(deps, KubernetesClient)
```

The CLI supplies the same keys, backed by its existing fake and offline
implementations.

A library that wants functions to return typed values, such as a
`PodTemplate` whose fields type-check, supplies them through its environment
options, as a type provider or as `DeclType` values from `k8s.io/apiserver`.
Without them, its functions return `dyn`.

### Effects and policy types

`Effects` describes what a function does. It doesn't, by itself, decide which
policy types can call it. The built-in libraries keep their current
availability, including `resource.Post` in `ValidatingPolicy`, and the
`readOnly` options on the `resource` and `http` libraries keep working as they
do today. Whether the environment builder should reject `Writes` functions in
some policy types is an [unresolved question](#unresolved-questions), because
it changes behavior.

### Payload types

Phase C replaces the closed list of evaluation modes with a `PayloadType`
interface: a name, the CEL declarations for `object` and related variables, a
decoder, and match semantics. `Kubernetes` and `JSON` become built-in payload
types, and the payload type from
[KDP 18479](../18479-schema-driven-cel-processing/README.md) becomes another
implementation. `spec.evaluation.mode` keeps selecting the payload type, and
ownership by mode, in `pkg/cel/policies/mode.go`, doesn't change.

## Implementation

Each phase ships on its own. Phases A1 through A3 change no behavior. The
extension API stays in an experimental package until the SDK publishes tagged
releases.

### Phase A1: extension API in the SDK

1. Add `Library`, `Scope`, `FunctionTraits`, `Effects`, `RuntimeCost`,
   dependency keys, and `extensions.Set` to an experimental SDK package.
2. Add the environment builder, with the traits table check, name rules, and
   option ordering.

Proof: unit tests for the builder, including a library with an undeclared
overload, a library with `EffectsUnset`, and a duplicate name.

### Phase A2: one base environment

1. Align the `cel-go` versions of `kyverno/sdk` and `kyverno/kyverno`.
2. Move the base environment from `pkg/cel/compiler` into the SDK as the only
   copy, with the versioned environment sets, the cost library, the runtime
   cost estimator, the request budget, the guard decorator, and the external
   call guards. Remove the divergent SDK copy.
3. Make the guard decorator and the not-repeatable list read the traits table,
   and make the decorator inject the request context into every overload.

Proof: existing unit, conformance, and Chainsaw tests pass without changes,
and runtime cost results for the existing cost regression tests don't
change.

### Phase A3: Kyverno adopts the extension API

1. Wrap each built-in library in the `Library` interface, with its traits
   table.
2. Change the Kyverno compilers to build their environments from an extension
   set and a scope, instead of from hardcoded lists. `builtin.Extensions()`
   returns the current set.
3. Replace `libs.Context` and `libs.LibraryContext` with dependency keys, and
   pass image registry settings explicitly instead of through
   `registryconfig.Global()`.

Proof: the same as phase A2.

### Phase B: distributions

1. Export each binary under `cmd/` as `Main(opts...)`, with an option for the
   extension set, and remove the global context assignments from the CLI.
2. Report the extension set fingerprint at startup in each host.
3. Document how to build a distribution and install it with the Kyverno Helm
   chart and custom images.
4. Provide a conformance test kit for libraries. It checks determinism, the
   traits table, runtime cost, and behavior when a trace re-runs an
   expression.

At the end of phase B, a distribution can add libraries to every CEL policy
type, run in a cluster, and test its policies with its own CLI.

### Phase C: payload types

1. Add the `PayloadType` interface, and make `Kubernetes` and `JSON` built-in
   payload types.
2. Let an extension set include payload types, so that a distribution can add
   the payload type from
   [KDP 18479](../18479-schema-driven-cel-processing/README.md).

## Migration (optional)

- Policy authors: no changes.
- Cluster operators: no changes for stock Kyverno.
- SDK consumers, such as kyverno-authz: Go APIs move between packages, and the
  global library context is removed. Each phase lists the moved packages in
  its release notes, and the old packages remain as deprecated aliases for one
  minor release where practical.

## Security considerations

- Stock Kyverno: phases A1 through A3 only restructure code, so the stock
  binaries keep the same libraries, cost limits, and guards. The proofs check
  that runtime cost results don't change.
- Third-party code: a distribution runs third-party Go code in the admission
  path. Kyverno doesn't review it, and operators must trust the distribution
  they install, as they do for any admission controller.
- Permissions: a library receives only the dependencies its host supplies. The
  Kubernetes client it gets carries the RBAC of the distribution's service
  accounts, so a distribution's Helm values must grant only what its libraries
  need.
- Declared effects: a library's traits table is a claim made by its author.
  The builder rejects missing or unset entries, and the interpreter decorator
  applies guards to every call, so a library can't skip guards by omission or
  by registering a function in an option closure. It can't prove that a
  function marked `Pure` or `Repeatable` behaves that way. The conformance kit tests the claims it can.
- Runtime cost: a library can raise the runtime cost of its functions but not
  lower it below the generic rule, so a library can't make an expression look
  cheaper than Kyverno would price it.
- Deadlines are cooperative. The host evaluates with the request deadline, and
  the guard decorator passes it to every overload, but it can't interrupt a
  native function that ignores its context, loops, or blocks. A faulty
  library can hold an admission request until the API server's webhook
  timeout applies the webhook's failure policy.
- Inconsistent hosts: if the hosts of a distribution use different extension
  sets, a policy can pass admission but fail in background scans. The
  startup fingerprint makes this visible, and the documented build uses one
  extension set for every host.

## Drawbacks

- The SDK becomes a public extension API. Kyverno maintainers commit to
  versioning it, starting with an experimental package.
- Phase A2 moves about 3,500 lines of cost and guard code that makes security
  decisions, across two repositories.
- Distributions must match the `cel-go` and Kubernetes versions of Kyverno,
  which can cause dependency conflicts for library authors.
- A distribution replaces stock Kyverno, so you can't try a library on a
  subset of policies in a cluster that already runs stock Kyverno.

## Alternatives

- Do nothing: integrations keep copying Kyverno code, and requests to add
  ecosystem libraries to core keep coming.
- Add each ecosystem library to core: simplest for users, but increases
  dependencies and attack surface, and couples Kyverno releases to other
  projects.
- Side-by-side distributions now: an ownership field on every policy type, a
  cluster-scoped class resource, and liveness checks. The first user doesn't
  need it, and it changes v1 policy APIs. See [Future work](#future-work).
- Move the policy compilers and engines into the SDK: lets a program reuse
  them without importing `kyverno/kyverno`, but drags in the engine API,
  metrics, toggles, and report packages, with two-repository changes against
  an untagged SDK. Exported `Main` functions give distributions the same
  reuse for less.
- Data-only library declarations: the host builds every function from data,
  so no library can register code outside the traits table. It's stricter
  than the traits table check, but the built-in libraries can't adopt it
  without rewrites. It can become a stricter tier for runtime extensions.
- Start with runtime extensions, such as a `CELFunctions` resource or WASM:
  these need the same environment builder, dependency, and trait
  foundations, plus answers about supply chain trust and cost for code
  Kyverno can't inspect.
- Go plugins: they work only on Linux with cgo, need identical toolchain and
  dependency versions, and can't be unloaded.
- External calls: an integration exposes an HTTP service that policies call.
  This works today, but adds latency and an availability dependency at
  admission, and can't add typed CEL functions.

## Prior art

- OpenTelemetry Collector Builder: builds a collector distribution from a
  manifest of component modules.
- Caddy `xcaddy` and k6 `xk6`: build custom binaries with Go modules added at
  build time, through an exported main.
- CoreDNS: selects plugins at build time through `plugin.cfg`.
- Kubernetes scheduler framework: out-of-tree plugins are compiled into a
  custom scheduler binary that replaces the default one.
- Open Policy Agent: custom built-in functions are registered in Go and
  compiled into a custom OPA binary.
- `cel-go`: the `cel.Library` interface and versioned extension libraries,
  which this KDP builds on.

## Unresolved questions

Before acceptance:

- Should the environment builder reject functions with `Writes` effects in
  some policy types, such as `ValidatingPolicy`? This changes behavior for
  `resource.Post` and needs its own deprecation path.
- Should the experimental extension package live in `kyverno/sdk` or in
  `kyverno/kyverno` until the SDK publishes tagged releases?

During implementation:

- The final package layout.
- Whether the built-in libraries adopt function prefixes in a later
  compatibility version.

## Future work

These need their own KDPs, and build on this one:

- Side-by-side distributions: running a distribution next to stock Kyverno,
  with an ownership field on policies and policy exceptions, extending the
  ownership check in `pkg/cel/policies/mode.go`. It must also cover webhook
  failure behavior, background scans, reports, cleanup, and
  `ValidatingAdmissionPolicy` generation.
- Policy library requirements: a policy field that lists the libraries and
  versions a policy needs, for runtime extensions where the library set can
  change.
- Runtime extensions: `CELFunctions` resources and WASM modules, possibly with
  a data-only declaration tier.
- Moving the policy engines into the SDK, if programs outside the Kyverno
  binaries need them.
- A builder that generates a distribution, its images, and Helm values from a
  manifest of library modules.
