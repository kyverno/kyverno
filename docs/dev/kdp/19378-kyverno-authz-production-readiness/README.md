---
kdp: 19378
issue: https://github.com/kyverno/kyverno/issues/19378
title: Kyverno Authz production readiness
authors:
  - "@JimBugwadia"
status: proposed
created: 2026-12-20
updated: 2026-12-22
supersedes: []
superseded_by: null
prs:
  - https://github.com/kyverno/kyverno/pull/19423
---

# KDP 19378: Kyverno Authz production readiness

> This KDP is a point-in-time design record, current as of its `updated`
> date. The code may have changed since; the code and its tests are the
> source of truth. See [Maintaining a KDP](../README.md#maintaining-a-kdp).

- [Overview](#overview)
- [Definitions](#definitions)
- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [Proposal](#proposal)
- [Implementation](#implementation)
- [Migration](#migration)
- [Security considerations](#security-considerations)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Prior art](#prior-art)
- [Unresolved questions](#unresolved-questions)
- [CRD changes](#crd-changes)

## Overview

[Kyverno Authz](https://github.com/kyverno/kyverno-authz) evaluates
`ValidatingPolicy` resources against requests from Envoy-compatible gateways
and from plain HTTP. It works for demos, but it fails open in several cases,
can leak credentials into decision records, and writes reports that grow with
the number of pods. This KDP defines what "production ready" means for Kyverno
Authz and proposes changes to get there. Some changes affect only Kyverno
Authz. Others affect `kyverno/api`, the Kyverno chart, and how Kyverno and
Kyverno Authz share policies in one cluster, so Kyverno maintainers need to
agree on them too.

This KDP asks reviewers to agree on three things, in this order:

1. **The findings.** Each finding cites code, so you can check it
   independently.
2. **The goals and the definition of done.**
3. **The proposals.** Each proposal lists alternatives and names who decides
   it. Detailed designs, such as bounded decision reports, follow in separate
   KDPs after the direction is agreed.

## Definitions

- **`ext_authz`:** the Envoy external authorization gRPC protocol. The gateway
  sends request metadata, and the server allows or denies the request.
- **`ext_proc`:** the Envoy external processing gRPC protocol. The gateway
  streams headers and bodies, and the server can inspect or change requests
  and responses.
- **agentgateway:** a gateway for AI agent traffic, such as MCP and A2A, that
  speaks the Envoy `ext_authz` and `ext_proc` protocols.
- **Evaluation mode:** the `spec.evaluation.mode` field of a policy or policy
  exception. It selects the input type and the CEL libraries, and decides
  which controller owns the resource.
- **Decision record:** a decision log line, Kubernetes Event, or report entry
  that Kyverno Authz writes for an authorization decision.

## Motivation

Users want one policy language for admission control and for authorization of
API, service, and agent traffic. Kyverno Authz provides that, but these gaps
block production use.

Severity: **P0** blocks production use, **P1** is needed for GA, and **P2**
can follow GA. Paths are in `kyverno/kyverno-authz` unless noted.

### Security findings

| # | Sev | Finding | Evidence | Status |
| --- | --- | --- | --- | --- |
| S1 | P0 | Requests that match no policy are allowed. That includes an empty or unsynced cache, a deleted policy, and an exception that skips a policy. | `pkg/authz/envoy/service.go`; HTTP authorizer `if result == nil` | Partly addressed. https://github.com/kyverno/kyverno-authz/pull/259 handles the empty or unsynced cache. The other cases stay allowed until P2 is decided. |
| S2 | P0 | Credentials leak into stdout, Kubernetes Events, and reports, because the whole request is serialized, including `authorization`, cookies, and the body. | `pkg/events/writer.go`, `pkg/events/openreports.go` | https://github.com/kyverno/kyverno-authz/pull/262 |
| S3 | P0 | Any user who can create a `PolicyException` in any namespace can exempt any authorization policy. | `pkg/engine/sources` exception handling | Open |
| S4 | P0 | `spec.expiresAt` on exceptions is never enforced, and an exception with no `matchConditions` exempts every request. | No references to `ExpiresAt` under `pkg/` | Open |
| S5 | P0 | You can bypass `ext_proc` response policies: multi-chunk and compressed bodies skip evaluation, body buffering has no cap, and policies can rewrite any header. | `pkg/authz/extproc` in https://github.com/kyverno/kyverno-authz/pull/249 and https://github.com/kyverno/kyverno-authz/pull/250 | Open |
| S6 | P1 | JWKS is fetched on every evaluation, with no cache and no timeout. | `pkg/cel/libs/jwk/impl.go` | Open |
| S7 | P1 | Policies that call the API server, such as SubjectAccessReview, run with the authz service account's permissions. | `resource.Post` in the CEL libraries | Open |
| S8 | P1 | The HTTP authorizer reads the request body with no size limit. | `pkg/cel/libs/authz/http/types.go` | Open |

### Correctness findings

| # | Sev | Finding | Status |
| --- | --- | --- | --- |
| C1 | P0 | The kube source deadlocks when it fetches a missing policy, because it returns while still holding the lock. | https://github.com/kyverno/kyverno-authz/pull/256 |
| C2 | P1 | An exception that arrives before its policy is dropped, and references removed by an update are never unlinked. | https://github.com/kyverno/kyverno-authz/pull/256 |
| C3 | P1 | The report ring buffer has a data race. | Fixed in https://github.com/kyverno/kyverno-authz/pull/257 |
| C4 | P1 | One policy that fails to compile fails every request. | https://github.com/kyverno/kyverno-authz/pull/259 |
| C5 | P1 | The kube source ignores `ext_proc` policies, so you can only load them from files or OCI. | Open |
| C6 | P2 | `NewResultAccessor.MustGet` panics on an unknown result type. | Open |

### Operations findings

| Finding | Evidence |
| --- | --- |
| The gRPC server has no TLS, keepalive, or message-size settings. | `grpc.NewServer()` with no options in `pkg/authz/envoy/server.go` |
| Metric labels include the raw `path` and `host`, so the number of label values has no limit. | Label lists in `pkg/metrics/envoy.go` and `pkg/metrics/http.go` |
| There is no OpenTelemetry tracing. | No OpenTelemetry tracer setup under `pkg/` or `cmd/` |
| RBAC is broader than needed. The server can patch and update every `ValidatingWebhookConfiguration`, has full access to `openreports.io` reports, and can create and delete Secrets in its namespace. | No `resourceNames` in `charts/kyverno-authz-server/templates/rbac/cluster-role.yaml`; Secrets rule in `charts/kyverno-authz-server/templates/rbac/role.yaml` |
| The chart has no values for TLS or `ext_proc`, and no PodDisruptionBudget, ServiceMonitor, or NetworkPolicy. | `charts/kyverno-authz-server/values.yaml`; only `authz-server`, `rbac`, and `validation-webhook` under `templates/` |
| The e2e jobs install the `ValidatingPolicy` CRD from the `kyverno/kyverno` `main` branch instead of a released version. Several examples and docs do the same. | `install-vpol` target in `Makefile` |

## Goals and non-goals

### Goals

- Support Envoy, Envoy Gateway, Istio, and agentgateway through the
  `ext_authz` and `ext_proc` gRPC protocols.
- Run the same binary and configuration as a central Deployment or as an
  injected sidecar.
- Select policies and policy exceptions from the cluster, as well as from
  files and OCI artifacts.
- Write authorization decision reports to the cluster with a bounded size.
- Coexist with the Kyverno admission controller in the same cluster.

### Definition of done

Kyverno Authz is production ready when all of these are true:

- There are no open P0 findings.
- The server doesn't evaluate requests before its policies load, and its
  readiness probe reflects that.
- Decision logs, events, and reports never contain credential headers, query
  strings, or request bodies, and you can keep credentials in path segments
  out of them too (P3).
- Report storage has a documented upper bound that doesn't grow with replica
  count.
- Kyverno and Kyverno Authz can run in the same cluster, and a CI job tests
  that.
- The e2e suite runs with every chart default that ships.
- The supported gateways and deployment models each have an e2e test.

### Non-goals

- A full audit log. Reports give a bounded, recent view of decisions. For a
  complete audit trail, export decisions to a log pipeline.
- Replacing the MCP authorization built into agentgateway.
- Moving the authz evaluation modes to schema-based CEL, which
  [KDP 18479](../18479-schema-driven-cel-processing/README.md) covers.
- Fixing bugs that need no design decision, such as C1, C2, C3, and S2. Those
  land as regular pull requests in `kyverno/kyverno-authz`.

## Proposal

Each proposal names who decides it. "Kyverno Authz maintainers" means the
`kyverno/kyverno-authz` maintainers.

| # | Proposal | Decided by | Tracking |
| --- | --- | --- | --- |
| P1 | Gate request evaluation on policy readiness | Kyverno Authz maintainers | https://github.com/kyverno/kyverno-authz/pull/259 |
| P2 | Default decision for requests that match no policy | Kyverno Authz maintainers | This KDP |
| P3 | Allow-list redaction for decision records | Kyverno Authz maintainers | https://github.com/kyverno/kyverno-authz/pull/262 |
| P4 | Exception namespace and expiry | Kyverno Authz maintainers, aligned with Kyverno | This KDP |
| P5 | Each controller manages only its own policies | Kyverno and Kyverno Authz maintainers | Kyverno side merged in https://github.com/kyverno/kyverno/pull/18645 |
| P6 | Evaluation mode names | Kyverno and Kyverno Authz maintainers, then `kyverno/api` | https://github.com/kyverno/kyverno/issues/18611#issuecomment-6864534858 |
| P7 | Bounded decision reports | Kyverno Authz maintainers, with reports-server maintainers | A follow-up KDP |
| P8 | `ext_proc` as a supported feature | Kyverno Authz maintainers | This KDP |
| P9 | Deployment and sidecar models | Kyverno Authz maintainers | This KDP |
| P10 | Optional install from the Kyverno chart | Kyverno maintainers | This KDP |
| P11 | Convert demos to samples with runbooks | Kyverno Authz maintainers | This KDP |

### P1: Gate request evaluation on policy readiness

The server doesn't evaluate requests until every configured policy source
completes its first load. Until then, readiness fails, the gRPC health service
reports `NOT_SERVING`, and `Check` returns `UNAVAILABLE`, so the gateway's own
failure mode applies. Requests fail closed only if the gateway does too, for
example Envoy with `failure_mode_allow: false`, which is Envoy's default. The
Kyverno Authz docs and samples need to configure the gateway that way. Requests evaluate against an immutable policy snapshot,
and a policy that fails to compile is excluded instead of failing every
request.

Excluding a policy removes its protection. A request that only the excluded
policy matches gets the default decision from P2, so with `allow` it's
allowed. Kyverno Authz makes that visible, and lets you narrow the gap:

- By default, the server logs the compile error and sets the
  `authz_policy_compile_errors` metric for the excluded policy.
- With `--strict`, any compile error is a failed load. The server doesn't
  become ready at startup, and after startup it keeps serving the last
  snapshot that compiled cleanly. That fails closed only at startup. After
  startup, a new restrictive policy that fails to compile never takes effect,
  so requests that the previous snapshot allows stay allowed.
- With `--default-decision=deny` (P2), a request is denied only when no
  remaining policy matches it. If another policy, such as a fallback allow
  policy, also matches a request that the excluded policy covered, that
  policy's result applies.

**Alternative:** keep the current behavior and document it. That leaves S1
and C4 open.

### P2: Default decision for requests that match no policy

Add `--default-decision=allow|deny`, and a matching chart value. The open
question is the default.

| Option | Pros | Cons |
| --- | --- | --- |
| Keep `allow` and make `deny` opt-in | No breaking change | An empty or misconfigured policy set allows everything |
| Change the chart default to `deny` | Fails closed | Breaking change. An exception that skips the only matching policy also denies, so you need a fallback allow policy. |
| `allow` for one release with a warning, then `deny` | Gives users time to migrate | Two releases of migration work |

https://github.com/kyverno/kyverno-authz/pull/259 keeps `allow` as the
default. Before any change to the default, the e2e suite needs a job that runs
with `deny`.

### P3: Allow-list redaction for decision records

Decision logs, events, and reports record only an allow-list of request
properties, such as method, host, path, and a configurable set of headers. You
can't add credential headers to the list. Stdout decision logs are off by
default.

The redaction applies before a decision reaches any sink, so logs, Events,
and reports get the same safe record. The path never includes the query
string or fragment, which is where most credentials in URLs live. Allowed
headers that carry a URL, such as `Referer` and `Origin`, are recorded without
their query string and fragment too. Some APIs
also put credentials in path segments, such as `/reset/<token>`. For those
routes, you choose one of these, set for each policy:

- Record the path (default).
- Record only the policy's matched route, such as `/reset/*`.
- Omit the path.

**Unresolved:** whether the default records the path or the matched route.
Recording the path is more useful for debugging, and the matched route is
safer.

**Alternative:** a deny-list of sensitive fields. A deny-list misses fields
that you don't know about, such as JWT claims in `metadata_context`.

### P4: Exception namespace and expiry

Accept authorization exceptions only from a configured namespace, like
Kyverno's `--exceptionNamespace` flag. Also enforce `spec.expiresAt`, and
reject exceptions that have no `matchConditions` unless you allow them
explicitly.

| Option | Pros | Cons |
| --- | --- | --- |
| Separate namespace from Kyverno's | RBAC can give authz exceptions different approvers | Two places to audit |
| Shared namespace with Kyverno | One place to audit | RBAC can't separate admission exceptions from authz exceptions without an extra admission policy |

**Recommendation:** a separate namespace by default, with a shared namespace
as an option.

### P5: Each controller manages only its own policies

Kyverno and Kyverno Authz both read `ValidatingPolicy` and `PolicyException`
objects. Each controller selects, validates, and reports on only the modes it
owns, so neither can block or change the other's policies.

The Kyverno side is done: https://github.com/kyverno/kyverno/pull/18645 makes
Kyverno process only policies and exceptions with an empty, `Kubernetes`, or
`JSON` mode, and scopes its webhooks with `matchConditions`.

The remaining work is in Kyverno Authz:

- The authz validation webhook matches every `ValidatingPolicy` with
  `failurePolicy: Fail`, so an authz outage blocks writes of Kyverno admission
  policies. Scope it with `matchConditions` on the modes Kyverno Authz owns.
- Validate `PolicyException` objects for the authz modes.
- Ignore exceptions with an empty `evaluationMode`. Kyverno owns them: it
  applies an exception without a mode to every Kyverno policy, so existing
  exceptions keep working. Authz already matches exceptions by exact mode in
  `pkg/engine/sources/kube.go`, so an exception without a mode never exempts
  an authorization policy. Keep that behavior, cover it with a test, and
  document it.
- Add a CI job with both controllers installed.

### P6: Evaluation mode names

The `ext_proc` work adds a new mode, `EnvoyProcessor`. Current values:

| Value | Defined in | Used by |
| --- | --- | --- |
| `Kubernetes` | `kyverno/api` | Kyverno |
| `JSON` | `kyverno/api` | Kyverno, `kyverno-json` |
| `Envoy` | `kyverno-authz` `apis/constants.go` | Kyverno Authz (`ext_authz`), Kyverno CLI |
| `HTTP` | `kyverno-authz` `apis/constants.go` | Kyverno Authz, Kyverno CLI |
| `EnvoyProcessor` | Unmerged `ext_proc` branches only | Kyverno Authz (`ext_proc`) |

Options for the `ext_proc` mode:

- **Prefix proxy-specific modes with the proxy name (recommended):**
  `EnvoyExtAuthz`, keeping `Envoy` as a deprecated alias, and `EnvoyExtProc`,
  with `HTTP` unchanged. This is proposed in
  https://github.com/kyverno/kyverno/issues/18611#issuecomment-6864534858,
  along with moving all mode constants to `kyverno/api`. agentgateway speaks
  the Envoy protocols, so it uses these modes too.
- **Name modes after the protocol only:** `ExtAuthz` and `ExtProc`. These are
  shorter, but they don't say which protocol family they come from.
- **Keep `Envoy` and add `EnvoyExtProc`.** This needs no rename, but `Envoy`
  stays ambiguous once there are two Envoy protocols.
- **Keep `Envoy` and add a phase field.** This avoids a new mode, but mixes
  two protocols with different inputs and outputs.

Nothing uses the recommended names yet. After maintainers confirm them:

- Add all mode constants to `kyverno/api` `modes.go`.
- Rename `Envoy` to `EnvoyExtAuthz` in Kyverno Authz, and accept `Envoy` as a
  deprecated alias with an admission warning.
- Use `EnvoyExtProc` in the reworked `ext_proc` server instead of
  `EnvoyProcessor`. Don't merge `EnvoyProcessor` before then.

In the longer term, schema-driven CEL processing
([KDP 18479](../18479-schema-driven-cel-processing/README.md)) could define
new payload types from a schema instead of a dedicated mode. Keep the number
of new modes small, and make them easy to deprecate.

### P7: Bounded decision reports

Requirements:

- A total size bound that doesn't grow with replica count.
- Recent decisions, filtered by result (`fail` and `error` by default),
  attributed to a policy.
- No credentials or request bodies (P3).
- No added latency on the request path.

| Option | Pros | Cons |
| --- | --- | --- |
| Per-pod report with a ring buffer (current) | Simple | Total size grows with replicas, and reports are orphaned when pods go away |
| One summary report per policy, written by a leader | Fixed size, survives pod churn | Holds counts and a few recent denials, not a log |
| Store reports in reports-server | Moves reports out of the Kubernetes API server's etcd, and is already an optional part of the Kyverno chart | Needs reports-server installed. Must confirm it serves `openreports.io`. Still needs a capacity bound, because reports-server can use an embedded etcd or PostgreSQL backend. |
| An append-only log API in reports-server | Best fit for a log | Needs a new API in reports-server |

**Suggested direction:** start with per-policy summaries, and use
reports-server for storage when it's installed. A follow-up KDP covers the
details.

### P8: `ext_proc` as a supported feature

Support response-path policy through `ext_proc`. The existing implementation,
in https://github.com/kyverno/kyverno-authz/pull/249 and
https://github.com/kyverno/kyverno-authz/pull/250, needs rework before it
merges, to fix S5:

- Support streamed bodies up to a size limit.
- Deny oversize or compressed bodies by default.
- Protect headers such as `authorization` and pseudo-headers from policy
  changes.
- Load `ext_proc` policies from the cluster (C5).

**Alternative:** keep `ext_proc` in the samples only, and support only
`ext_authz`.

### P9: Deployment and sidecar models

Run the same binary as a Deployment, with gRPC over TCP and TLS, or as a
sidecar, with a Unix domain socket by default. The sidecar runs as the app's
service account, which then needs permission to read policies. See
[Unresolved questions](#unresolved-questions).

### P10: Optional install from the Kyverno chart

The Kyverno chart already installs its CRDs through optional sub-charts,
including `kyverno-api` for `policies.kyverno.io`. Kyverno Authz could become
an optional dependency, off by default. Kyverno Authz would never install
`policies.kyverno.io` CRDs itself, so uninstalling it never removes CRDs that
Kyverno uses. Until Kyverno maintainers agree, Kyverno Authz stays a separate
chart.

### P11: Convert demos to samples with runbooks

Move the Agent Router demos to `samples/` in `kyverno/kyverno-authz`, remove
the slides, keep demo-specific code out of `pkg/`, and add a runbook to each
sample that you can follow step by step. CI runs the runbooks on a schedule so
they don't drift.

## Implementation

Each item gets an issue in the repository that owns it before any pull
request. This order assumes agreement on the proposals:

1. Fix the bugs that need no design decision: C1, C2, C3, and S2.
2. Readiness gating (P1), then the default decision (P2).
3. Exception rules (P4) and authz webhook scoping (P5).
4. Mode names (P6), after maintainers confirm the recommended names.
5. The bounded reports KDP (P7).
6. The reworked `ext_proc` (P8), and agentgateway and Envoy Gateway e2e tests.
7. TLS, tracing, chart hardening, and the sidecar model (P9).
8. Samples (P11), and the Kyverno chart integration (P10).

### Agent Router branches

The two draft Agent Router pull requests,
https://github.com/kyverno/kyverno-authz/pull/249 and
https://github.com/kyverno/kyverno-authz/pull/250, implement some of the same
features in different ways. Instead of merging either branch, each feature
lands once, in its own pull request:

| Feature | Lands in |
| --- | --- |
| Report buffer mutex | Merged in https://github.com/kyverno/kyverno-authz/pull/257 |
| Policy attribution and `--reports-filter` | Merged in https://github.com/kyverno/kyverno-authz/pull/258 |
| Kube source deadlock and exception fixes | https://github.com/kyverno/kyverno-authz/pull/256 |
| Request redaction | https://github.com/kyverno/kyverno-authz/pull/262 |
| `ext_proc` server | A reworked pull request, if maintainers agree to P8 |
| Demos | Samples, if maintainers agree to P11 |

When every feature has landed or has its own pull request, the two draft pull
requests close.

## Migration

- **Default decision (P2):** with `allow` as the default, nothing changes. If
  maintainers choose `deny`, users who rely on unmatched requests being
  allowed need a fallback allow policy before they upgrade.
- **Mode names (P6):** `Envoy` stays a deprecated alias for `EnvoyExtAuthz`,
  and the admission webhook warns when a policy uses it. Existing policies
  keep working.
- **Exception namespace (P4):** exceptions outside the configured namespace
  stop applying. The release notes and an admission warning tell users to move
  them.
- **Redaction (P3):** decision records lose request fields that aren't on the
  allow-list. Users who parse those fields need to add safe headers to the
  list.

## Security considerations

This KDP mainly reduces risk:

- P1 stops the server from allowing requests before its policies load, and
  stops one bad policy from failing every request (S1, C4). An excluded policy
  still fails open while the default decision is `allow`. `--strict` fails
  closed only at startup, and only when the gateway also fails closed, for
  example Envoy with `failure_mode_allow: false`. `--default-decision=deny` applies only when no
  remaining policy matches the request.
- P2 lets you fail closed for every request that matches no policy (S1).
- P3 keeps credential headers, query strings in the path and in URL-valued
  headers, and bodies out of logs, Events, and reports (S2). Other allowed
  header values are recorded as sent, so the allow-list must not include
  headers that carry secrets. Credentials in path segments stay in decision records
  unless the policy records only the matched route or omits the path.
- P4 limits who can exempt authorization policies, and enforces expiry (S3,
  S4).
- P5 stops an authz outage from blocking writes of Kyverno admission policies.
- P8 closes `ext_proc` bypasses before `ext_proc` is supported (S5).

New risks:

- A sidecar (P9) runs as the app's service account. Giving that account
  permission to read policies widens its access. A dedicated service account
  avoids that but needs a separate token mount.
- Policies that call the API server (S7) run with the authz service account's
  permissions. The chart reduces that service account's RBAC as part of the
  operations work.
- Reports-server storage (P7) moves decision summaries out of etcd, so access
  control depends on reports-server.

## Drawbacks

- One KDP covers many proposals, so review takes longer than for a single
  feature. Each proposal is independent enough to accept or reject on its
  own.
- P6 renames a mode that the Kyverno CLI and existing policies use, which
  costs a deprecation cycle.
- P10 couples Kyverno Authz releases to the Kyverno chart.

## Alternatives

- **Do nothing.** Kyverno Authz stays suitable for demos only, and users who
  run it in production carry the fail-open and credential-leak risks.
- **Keep the proposal in `kyverno/kyverno-authz`.** An earlier draft lived in
  https://github.com/kyverno/kyverno-authz/pull/255. P5, P6, and P10 change
  `kyverno/api`, the Kyverno chart, and Kyverno itself, so Kyverno maintainers
  need to review them here.
- **One KDP for each proposal.** The proposals depend on each other, for
  example reports depend on redaction. One KDP gives reviewers the full
  picture first, and larger designs, such as P7, follow as separate KDPs.

Each proposal also lists its own alternatives.

## Prior art

- Kyverno's `--exceptionNamespace` flag limits where policy exceptions can
  live. P4 follows it.
- Envoy's `ext_authz` filter has `failure_mode_allow`, which decides what
  happens when the authorization server is unavailable. P1 relies on it
  instead of adding a separate setting.
- The OPA Envoy plugin lets a policy set a default decision, and supports
  masking fields in decision logs. P2 makes the default decision a server
  setting, and P3 uses an allow-list instead of masking.
- [KDP 18479](../18479-schema-driven-cel-processing/README.md) proposes
  schema-driven payload types, which could eventually replace dedicated
  evaluation modes such as `Envoy` and `HTTP`.

## Unresolved questions

Must be resolved before acceptance:

1. **Default decision:** keep `allow`, switch to `deny`, or warn for one
   release first? (P2)
2. **Exception namespace:** separate from Kyverno's, or shared? (P4)
3. **Mode names:** do maintainers confirm `EnvoyExtAuthz` and
   `EnvoyExtProc`? (P6)
4. **`ext_proc`:** a supported feature, or samples only? (P8)

Can be resolved during implementation:

1. **Reports:** are per-policy summaries enough, or do users need a recent
   decision log? (P7)
2. **reports-server:** does the version in the Kyverno chart serve the
   `openreports.io` APIs? (P7)
3. **Sidecar identity:** bind RBAC to the app's service account, or use a
   dedicated one? (P9)
4. **Path in decision records:** record the path or only the matched route by
   default? (P3)

## CRD changes

This KDP changes no CRD schemas. P6 adds evaluation mode constants to
`kyverno/api` `modes.go`, and P5 changes which values of the existing
`spec.evaluation.mode` field each controller processes.
