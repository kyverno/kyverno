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
        admission.WithController("example.com/karta-kyverno"),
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
    Declarations(Dependencies) (Declarations, error)
    Functions(Dependencies) ([]Function, error)
    Bindings(Dependencies) (Binder, error)            // request-scoped values
}

// Declarations holds data only. The host turns it into environment options.
type Declarations struct {
    Types     []*types.Type
    Variables []Variable  // name and type
    Constants []Constant  // name and value
}

// Binder supplies the values of a library's variables for one evaluation.
// Bind performs value lookup only: no I/O and no writes.
type Binder interface {
    Bind(req RequestContext) (map[string]any, error)
}

type Function struct {
    Name      string
    Overloads []Overload
}

type Overload struct {
    ID      string
    Args    []*cel.Type
    Result  *cel.Type
    Traits  Traits
    Handler func(context.Context, ...ref.Val) ref.Val
}

type Traits struct {
    ReadOnly      bool // never writes to the cluster or external systems
    ExternalCalls bool // counts against the request budget
    NotRepeatable bool // excluded from trace re-runs
    Cost          checker.FunctionEstimator
}
```

A library declares every function overload with its own `Traits`, and the
host, not the library, builds the `cel.Function` options. The host wraps each
handler, so the guards that Kyverno's compiler applies today through hardcoded
checks apply to every overload of every library:

- An overload with `ExternalCalls` is charged against the request budget.
- An overload with `NotRepeatable` is skipped when a trace re-runs an
  expression.
- Every handler receives a context that carries the request deadline. CEL
  native callbacks receive only `ref.Val` arguments, so the host binds the
  context to a hidden activation variable for each evaluation, the same way
  Kyverno binds request-scoped values today, and the wrapper passes it to
  the handler. The host also evaluates programs with `ContextEval` so that
  comprehensions stop at the deadline.
- `Cost` feeds the static cost estimate for that overload.

A library never passes a raw `cel.EnvOption` or `cel.ProgramOption` to the
host. `Declarations` is data only, so the only way to add executable code is
through `Functions`, where every overload carries traits.

`Bindings` returns the values of declared variables for each evaluation. A
binder only looks up values. Any operation with side effects, such as an HTTP
request or a resource read, is a declared function overload. For example,
the built-in `http` variable binds a client handle, and its methods, such as
`http.Get`, are overloads with `ExternalCalls`. The built-in libraries move
their current `ProgramOptions` and request-scoped globals (`http`, `json`,
`yaml`, `resource`, and `globalContext`) to this split without changing
behavior. Bind runs under the request deadline, and the conformance kit checks
that a binder makes no calls.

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
engine class. `engine` applies only within the evaluation modes that Kyverno
owns today: empty, `Kubernetes`, and `JSON`. Policies in other modes, such as
`Envoy`, stay with the controllers that own those modes, and the policy
validation webhook rejects `engine` on them. Within Kyverno-owned modes,
policies without `engine` belong to stock Kyverno, so existing policies keep
working.

#### Library versions

A policy requests a library by major version (`v1`) or by major and minor
version (`v1.2`). A registered library satisfies the request when its major
version is the same and its minor version is the same or higher. A registry
holds at most one version of each major version of a library, and
registration fails if a distribution registers two. A policy that requests a
version the registry can't satisfy is rejected at admission (see
[Engine ownership](#engine-ownership)).

#### Engine ownership

A distribution registers its engine class with a cluster-scoped `EngineClass`
resource, which works like `IngressClass`. The default engine class is
implicit and has no `EngineClass`.

A distribution has a stable controller name, set with
`admission.WithController`. It serves an engine class only when the
`EngineClass` with that name exists and its `spec.controller` equals the
distribution's controller name. `spec.controller` is immutable. The leader of the
matching controller renews a `coordination.k8s.io` `Lease` named in the `EngineClass`
status while it runs, and sets `Served=True` with the lease's renew time.
The engine validation webhook treats a class as served only when
`Served=True` and the lease was renewed within its duration, so a crashed,
OOM-killed, or removed distribution stops counting as served without a
clean shutdown. Only the matching controller writes that condition. A distribution whose name doesn't match serves no policies and
reports the mismatch only in its own logs, events, and readiness probe.
Replicas of one distribution share a controller name and use leader election
as Kyverno does today. Two different distributions can't both serve one
engine class, because only one controller name matches.

Ownership is enforced at these points:

- Engine validation: one engine-agnostic policy validation webhook, without
  an engine match condition, checks that `engine` is empty or names an
  `EngineClass` that is served, which means `Served=True` and a current
  lease. A typo such as `engine: typo`, or an
  engine class whose distribution was removed, is rejected even though no
  engine-specific webhook matches it. This KDP proposes that stock Kyverno
  owns this webhook with `failurePolicy: Fail`, so an outage of a custom
  distribution never blocks writes to stock policies. Which component owns
  this check when stock Kyverno isn't installed is an
  [unresolved question](#unresolved-questions).
- Policy compilation: each distribution also registers an engine-specific
  policy validation webhook, selected by a match condition on
  `spec.evaluation.engine` and by the existing condition on
  `spec.evaluation.mode`. It compiles the policy on create and update, and
  rejects it if the registry can't satisfy a library requirement
  (`LibraryNotFound`) or the policy doesn't compile.
- Immutability: `engine` is immutable after creation. To move a policy to
  another engine class, you delete and recreate it, which requires permission
  to delete the policy.
- Policy controllers: each controller loads and compiles only the policies of
  its own engine class. It builds its resource webhook configurations only
  from those policies, so stock Kyverno never compiles or applies a policy
  that names another engine class.

A policy can still fail to compile after admission, for example if a
distribution is downgraded to a build without a library. The controller then
keeps the policy's resource webhook rules and treats the policy as an error
according to its failure policy. With `Fail`, matching requests are rejected,
so a missing library never turns into a skipped policy. The controller also
sets `Ready=False` with the reason.

If an `EngineClass` is deleted while policies still name it, every controller
sets `Ready=False` with reason `EngineClassNotFound` on those policies. This is
the only status a controller writes for a policy outside its engine class.
The update is idempotent, so controllers don't conflict.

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

#### Policy exceptions

`PolicyException` gets the same optional, immutable `engine` field, and the
same webhook routing. An exception applies only to policies of its own engine
class, and each controller loads only the exceptions of its engine class. A
policy name in an exception resolves only within that engine class, so an
exception for stock Kyverno can't apply to a custom distribution's policy.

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

1. Add the `Library` interface, `Function`, `Overload`, `Traits`, and
   `Dependencies` to the SDK.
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

1. Move the compiler and engine for `ValidatingPolicy` and
   `NamespacedValidatingPolicy` from
   `pkg/cel/policies/vpol` into the SDK, together with the matching, autogen,
   and exception packages they use. Kyverno imports them back.
2. Add `spec.evaluation.engine` and `spec.evaluation.libraries` to
   `ValidatingPolicy`, `NamespacedValidatingPolicy`, and `PolicyException`,
   and add the `EngineClass` resource (see
   [CRD changes](#crd-changes-optional)), with the status reasons described
   above.
3. Add the engine class to the policy webhook match conditions and to the
   policy controllers, and validate `engine` against `EngineClass` resources,
   as described in [Engine ownership](#engine-ownership).
4. Export the CLI root command with options, so a distribution builds its own
   CLI, and remove the global context assignments from the CLI.

At the end of phase B, a distribution can add libraries to `ValidatingPolicy`
and test those policies with its own CLI.

### Phase C: other policy types and payload types

1. Move the compilers and engines for `MutatingPolicy`, `DeletingPolicy`,
   `GeneratingPolicy`, and `ImageValidatingPolicy` into the SDK, and add the
   `engine` and `libraries` fields to each policy type in the same release
   that a distribution can serve it. A field is never added to a policy type
   before its compiler is in the SDK.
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
- Engine class: the policy validation webhook rejects an `engine` value that
  has no `EngineClass`, and `engine` is immutable, so a principal can't
  disable an existing policy by moving it to an unserved engine class. Only
  cluster administrators should have permission to create and delete
  `EngineClass` resources. Deleting an `EngineClass` marks its policies
  `EngineClassNotFound` (see [Engine ownership](#engine-ownership)).
- Admission failure behavior: the API server calls every webhook whose
  configuration matches a request. Separate webhook configurations don't
  isolate outages by engine class. A distribution's resource webhooks match
  only the resources that its own policies select. If the distribution is
  unavailable, a webhook with `failurePolicy: Fail` rejects every request it
  matches, including requests that policies of other engine classes also
  govern. A webhook with `failurePolicy: Ignore` lets those requests through
  without the distribution's policies, which is fail-open. Operators choose
  the failure policy for each distribution with this tradeoff in mind, as
  they do for any admission controller.
- Undeclared functions: a library can add executable code only through
  declared function overloads with traits, because declarations and bindings
  are data only. A library can't bypass the request budget or trace guards.
- Deadline enforcement is cooperative. `ContextEval` stops CEL evaluation,
  but it can't interrupt a native handler that ignores its context, loops,
  or blocks. A faulty or untrusted library can still hold an admission
  request until the API server's webhook timeout applies the webhook's
  failure policy. The conformance kit tests that handlers honor
  cancellation, and operators should trust the code in a distribution as
  they trust any admission controller.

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

- Which component owns engine validation when stock Kyverno isn't installed:
  a small shared validator in the SDK, or a designated distribution.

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
`ValidatingPolicy` and `NamespacedValidatingPolicy` in phase B, and of
`MutatingPolicy`, `DeletingPolicy`, `GeneratingPolicy`,
`ImageValidatingPolicy`, and their namespaced variants in phase C:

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

Make `engine` immutable, including adding or removing it. A rule on the
field itself doesn't run when either value is absent, so the rule sits on
`spec`:

```yaml
x-kubernetes-validations:
  - rule: >-
      (has(self.evaluation) && has(self.evaluation.engine)) ==
      (has(oldSelf.evaluation) && has(oldSelf.evaluation.engine)) &&
      (!has(self.evaluation) || !has(self.evaluation.engine) ||
       self.evaluation.engine == oldSelf.evaluation.engine)
    message: spec.evaluation.engine is immutable
```

Add the same optional, immutable `spec.engine` field to `PolicyException`,
with the equivalent presence-aware rule on `spec`.

Add the `LibraryNotFound`, `PayloadTypeNotFound`, and `EngineClassNotFound`
reasons to the `Ready` condition. A controller doesn't update the status of a
policy that belongs to another engine class, except to set
`EngineClassNotFound`.

Add a cluster-scoped `EngineClass` resource:

```yaml
apiVersion: policies.kyverno.io/v1
kind: EngineClass
metadata:
  name: karta
spec:
  # The controller name of the distribution that serves this engine class.
  # It must match the name the distribution is built with. Immutable.
  controller: example.com/karta-kyverno
status:
  # The Lease the leader renews. The controller creates it in its own
  # namespace, named after the engine class.
  lease:
    namespace: karta-kyverno
    name: engineclass-karta
  conditions:
    - type: Served
      status: "True"
      reason: LeaseCurrent
      lastTransitionTime: "2026-12-19T00:00:00Z"
```

The engine validation webhook reads the `Lease` named in `status.lease`. It
treats the class as served when `Served=True` and
`spec.renewTime + spec.leaseDurationSeconds` of that `Lease` is later than the
current time. If `status.lease` is missing, or the `Lease` doesn't exist, the
class isn't served. The webhook's service account needs `get` on `Lease`
resources in the namespaces that `EngineClass` statuses name.
