---
kdp: 14332
issue: https://github.com/kyverno/kyverno/issues/14332
title: Image verification details in Kubernetes events
authors:
  - "@mubarak-j"
status: draft
created: 2026-12-22
updated: 2026-12-22
supersedes: []
superseded_by: null
prs:
  - https://github.com/kyverno/kyverno/pull/19437
---

# KDP 14332: Image verification details in Kubernetes events

> This KDP is a point-in-time design record, current as of its `updated`
> date. The code may have changed since; the code and its tests are the
> source of truth. See [Maintaining a KDP](../README.md#maintaining-a-kdp).

- [Overview](#overview)
- [Definitions](#definitions)
- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [Proposal](#proposal)
- [Implementation](#implementation)
- [Edge cases](#edge-cases)
- [Migration (optional)](#migration-optional)
- [Security considerations](#security-considerations)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Prior art](#prior-art)
- [Unresolved questions](#unresolved-questions)
- [CRD changes (optional)](#crd-changes-optional)

## Overview

Kyverno emits Kubernetes events for each `ImageValidatingPolicy` result, but the events carry only the verdict and an error message. This KDP adds the values of the policy's `auditAnnotations` to the event message. The feature is opt-in, and it is off by default. A policy author can then put image references, digests, attestors, and attestation fields into events with CEL. Any tool that collects Kubernetes events can use them without reading policy reports or Kyverno logs.

## Definitions

- `ImageValidatingPolicy` (ivpol): the CEL policy type in `policies.kyverno.io` that verifies image signatures and attestations.
- `auditAnnotations`: a list of keys and CEL value expressions in an ivpol spec. Kyverno evaluates them for each admission request.
- Rule properties: the key and value pairs on a rule response. Kyverno copies them into the `properties` field of a policy report result. Engines can also add their own keys, for example `cel.validationIndex`.
- Event consumer: a tool that collects Kubernetes events, for example Datadog, Grafana Loki, Splunk, or `kubectl get events`.

## Motivation

Many teams build security dashboards and alerts from Kubernetes events. Events are a standard Kubernetes API, and most monitoring agents collect them with no extra setup. Policy reports are Kyverno CRDs, so each consumer needs a custom integration to read them.

Today an ivpol result produces these events:

| Result | Event reason | Regarding | Message |
| --- | --- | --- | --- |
| Fail or error | `PolicyViolation` | The policy | `Pod ns/name: [policy] <status>; <message>` |
| Fail or error, not blocked | `PolicyViolation` | The resource | `policy <name>/<rule> <status>: <message>` |
| Pass, with `generateSuccessEvents` on | `PolicyApplied` | The policy | `Pod ns/name: pass` |

`<status>` is `fail` for a failed validation and `error` for an evaluation error. `<message>` is the validation message or the error text.

The following table lists the code behind these statements, as of the `updated` date:

| Behavior | Source |
| --- | --- |
| The ivpol handler builds events from engine responses | `pkg/webhooks/resource/ivpol/handler.go:300` |
| Policy and resource events are built from the rule status and message only | `pkg/event/events.go:16`, `pkg/event/events.go:46`, `pkg/event/events.go:115` |
| The pass event message is fixed | `pkg/event/events.go:70` |
| A blocked request gets no event on the resource | `pkg/webhooks/utils/event.go:28` |
| Success events need `generateSuccessEvents` | `pkg/event/controller.go:97` |
| The admission event builders do not read the configuration | `pkg/webhooks/utils/event.go:9` |
| The background caller reads `generateSuccessEvents` before it builds events | `pkg/controllers/report/utils/events.go:14` |
| The event controller reads the configuration, then builds and queues an `*eventsv1.Event` | `pkg/event/controller.go:97`, `pkg/event/controller.go:252` |
| The ivpol engine stores `auditAnnotations` as rule properties on pass and fail | `pkg/cel/policies/ivpol/engine/engine.go:878`, `pkg/cel/policies/ivpol/engine/engine.go:888` |
| An `auditAnnotations` error drops every annotation and fails the evaluation | `pkg/image/verification/evaluator/policy.go:678` |
| Empty annotation values are dropped | `pkg/image/verification/evaluator/policy.go:680` |
| The vpol engine adds its own `cel.validationIndex` property | `pkg/cel/policies/vpol/engine/engine.go:497` |
| Event messages are truncated at 1024 bytes | `pkg/event/controller.go:224` |
| Background scans use the same event builders | `pkg/controllers/report/utils/events.go:10` |

None of these events name the image, the digest, the attestor, or a value from the attestation. A consumer can count failures by policy, but it cannot answer "which images failed" or "which builder produced the images that we admitted".

A partial workaround exists for failures. An ivpol validation accepts a `messageExpression`. If that validation fails, the engine evaluates the expression and uses the result as the rule message (`pkg/image/verification/evaluator/policy.go:414`). The message goes into both `PolicyViolation` events, so an author can put the image reference or digest in it. The workaround has three limits:

1. It covers failures only. If a validation passes, the engine does not evaluate its `messageExpression`. The pass event always says `pass`.
2. It covers one validation only. The engine stops at the first failed validation, so the event carries only that message.
3. It often cannot read attestation data. If an attestation check fails, `extractPayload` raises a CEL error because no verified payload exists (`pkg/cel/libs/imageverify/impl.go:842`).

Issue #14332 shows the current workaround. The reporter's dashboard reads image results from Kyverno log lines, such as `image attestors verification succeeded` and `validation failed`. Log text is not a stable interface, and it changes between releases. The reporter first tried a `generate` rule that copied attestation data into an `Event`. That approach used the legacy `ClusterPolicy` API, which Kyverno 1.20 removed.

The expected outcome: a policy author decides which verification details matter, and every event consumer receives them in the event.

## Goals and non-goals

Goals:

- Put the values of ivpol `auditAnnotations` into the `PolicyViolation` and `PolicyApplied` events for that policy.
- Put only `auditAnnotations` into events, never other rule properties that an engine adds.
- Keep the change opt-in. If an operator does not turn it on, events stay exactly as they are today.
- Let a policy author choose the content with the CEL functions that ivpol already has: `getImageData`, `extractPayload`, `verifyImageSignatures`, and `verifyAttestationSignatures`.
- Keep the event format readable by any event consumer, with no dependency on one vendor.
- Keep the existing message prefix unchanged, so that current searches and parsers keep working.

Non-goals:

- Support for the legacy `kyverno.io` policy types, including the `ClusterPolicy` `verifyImages` rule. Kyverno 1.20 removed their execution.
- Backports to Kyverno 1.19 or earlier. The feature targets the first release after 1.20. Users of legacy `verifyImages` on 1.19 must move to `ImageValidatingPolicy` to use it.
- Sharing of data between two policies, for example from an ivpol to a `GeneratingPolicy`.
- A new field in the ivpol CRD for event templates. See [Alternatives](#alternatives).
- Changes to which results produce events. The `generateSuccessEvents` and `omitEvents` configuration stays as it is.
- Changes to policy reports. Reports already show the rule properties.
- `ValidatingPolicy` and other CEL policy types in the first release. They can opt in later with the same mechanism.
- CLI changes. `kyverno apply` and `kyverno test` do not emit Kubernetes events, so the feature has no CLI part.

## Proposal

A policy author adds `auditAnnotations` to an ivpol. Each annotation has a key and a CEL `valueExpression`. Kyverno already evaluates them on a pass and on a validation failure, and it already writes the results to the policy report. With this proposal, Kyverno also appends them to the event message.

An operator turns the feature on in the Kyverno ConfigMap:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kyverno
  namespace: kyverno
data:
  auditAnnotationsInEvents: "true"
```

If the key is absent or `false`, Kyverno emits events exactly as it does today. The name `auditAnnotationsInEvents` is a working name.

Example policy:

```yaml
apiVersion: policies.kyverno.io/v1beta1
kind: ImageValidatingPolicy
metadata:
  name: verify-slsa-provenance
spec:
  validationActions: [Audit]
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: ["v1"]
        operations: ["CREATE", "UPDATE"]
        resources: ["pods"]
  matchImageReferences:
    - glob: "ghcr.io/example/*"
  attestors:
    - name: cosign
      cosign:
        keyless:
          identities:
            - issuer: https://token.actions.githubusercontent.com
              subjectRegExp: https://github.com/example/.*
  attestations:
    - name: slsa
      intoto:
        type: https://slsa.dev/provenance/v1
  validations:
    - expression: >-
        images.containers.map(image, verifyAttestationSignatures(image, attestations.slsa, [attestors.cosign])).all(e, e > 0)
      message: image does not have a signed SLSA provenance attestation
  auditAnnotations:
    - key: images
      valueExpression: >-
        images.containers.map(image, getImageData(image).resolvedImage).join(",")
    - key: builder
      valueExpression: >-
        images.containers.map(image,
          verifyAttestationSignatures(image, attestations.slsa, [attestors.cosign]) > 0
            ? extractPayload(image, attestations.slsa).runDetails.builder.id
            : ""
        ).filter(b, b != "").join(",")
```

The `builder` expression calls `extractPayload` only for an image whose attestation verified. A failed attestation check returns a count of zero, not an error, so the guard works. CEL evaluates only the chosen branch of `? :`.

If the Pod passes and `generateSuccessEvents` is on, Kyverno emits this event on the policy:

```text
Pod default/web-7d9f: pass; builder="https://github.com/actions/runner", images="ghcr.io/example/web@sha256:3f1a..."
```

If the Pod fails, Kyverno emits this event on the policy:

```text
Pod default/web-7d9f: [verify-slsa-provenance] fail; image does not have a signed SLSA provenance attestation; images="ghcr.io/example/web@sha256:3f1a..."
```

If the Pod fails and the policy does not block it, Kyverno also emits this event on the Pod:

```text
policy verify-slsa-provenance/verify-slsa-provenance fail: image does not have a signed SLSA provenance attestation; images="ghcr.io/example/web@sha256:3f1a..."
```

In the failure examples, the `builder` annotation is missing. The guard returned an empty string, and the engine already drops empty values. Without the guard, `extractPayload` raises an error, and the engine drops every annotation. See [Edge cases](#edge-cases).

A consumer can then filter or parse events. For example, a Datadog event query for `"PolicyViolation" "images="` finds failed images, and a log pipeline can extract `key="value"` pairs into facets.

Users learn about the feature from the ivpol documentation for `auditAnnotations` and from the events documentation on kyverno.io.

## Implementation

The ivpol engine already passes `result.AuditAnnotations` into `engineapi.RulePass` and `engineapi.RuleFail` as rule properties. The `required` check in `enforceRequired` also keeps them. But rule properties can hold keys that an engine adds, so the event builders must not read the whole properties map.

1. Add an `eventAnnotations` field to `engineapi.RuleResponse` (`pkg/engine/api/ruleresponse.go`), with a `WithEventAnnotations` setter and a getter. The field is separate from `properties`.
2. In the ivpol engine, set the field from `result.AuditAnnotations` on the pass, fail, and `required` failure paths. No other engine sets it, so other policy types keep their events as they are.
3. Add a helper in `pkg/event` that formats the field as `key="value"` pairs. The helper sorts keys, quotes values with Go `%q`, and joins pairs with `, `. Sorting keeps messages stable for consumers and tests.
4. Add an `Annotations string` field to `event.Info` (`pkg/event/info.go`). The field holds the pairs already formatted, so the builders sort and quote them once, and the controller only appends text.
5. In `NewPolicyFailEvent`, `NewResourceViolationEvent`, and `NewPolicyAppliedEvent`, set `Info.Annotations` from the helper. The builders do not change `Info.Message`, and their signatures stay the same. `NewPolicyAppliedEvent` reads the field from the passed rules in `engineResponse.PolicyResponse.Rules`. An ivpol has one rule response, so the event has one set of pairs.
6. Add the `auditAnnotationsInEvents` key to `pkg/config`, next to `generateSuccessEvents`, with a default of `false`.
7. In `emitEvent` (`pkg/event/controller.go`), the controller already holds the configuration. If the key is `true` and `Info.Annotations` is not empty, the controller appends `; ` and the pairs to the message. If the key is `false`, the controller ignores the field, and the message is the same as today.
8. The controller appends the pairs before the existing 1024-byte truncation. The pairs come last, so truncation removes them before it removes the verdict.

The controller is the only place that reads the new key. Admission and background callers keep calling the same builders with the same arguments, so no caller changes.

Tests:

- Unit tests in `pkg/event` for ordering, quoting, and empty maps in the helper.
- Unit tests for the controller: the key turned off leaves the message unchanged, the key turned on appends the pairs, and truncation cuts the pairs first.
- A unit test that a `ValidatingPolicy` event does not contain `cel.validationIndex`.
- Extend the chainsaw test `test/conformance/chainsaw/image-validating-policies/report/admission/`. It already has an `auditAnnotations` policy and an `events-assert.yaml` file. The test turns the configuration key on and asserts that the event message contains `label="prod"`.

```mermaid
flowchart LR
    A[Admission request] --> B[ivpol engine]
    B -->|evaluate auditAnnotations| C[Rule response: properties + eventAnnotations]
    C -->|properties| D[Ephemeral report]
    C -->|eventAnnotations| E[event builders: Info.Annotations]
    E --> H[event controller]
    H -->|if auditAnnotationsInEvents is true: message + key=value pairs| F[Kubernetes Event]
    F --> G[Event consumers]
```

## Edge cases

| Case | Behavior |
| --- | --- |
| An `auditAnnotations` expression raises an error | The engine drops every annotation and reports an error for the policy. The error event has no pairs. Authors must guard calls that can fail, as the example shows. |
| A registry or network call fails inside a guarded expression | The call still raises an error, so the result is the same as the previous row. |
| An expression returns an empty string | The engine drops that key. The other keys stay. |
| `validationActions` is `Deny` and the request is blocked | Kyverno emits only the event on the policy, with `(blocked)` in the message. The pairs are in that event. No event goes to the resource. |
| `validationActions` is `Audit` | Kyverno emits the event on the policy and the event on the resource. Both carry the pairs. |
| The policy applies to a Deployment through autogen | The event names the Deployment as the related object. The pairs come from the same `auditAnnotations`. |
| Several ivpol policies match one Pod | Each policy has its own engine response and its own events. Kyverno does not merge pairs across policies. |
| `validationConfigurations.required` turns a pass into a failure | The failure keeps the annotations, because `enforceRequired` passes them on. |
| A `PolicyException` skips the policy | The skip event has no pairs. Exception events are out of scope. |
| A background scan evaluates the policy | The background scanner uses the same event builders, so its events carry the pairs too. |
| `generateSuccessEvents` is off | Pass results emit no event, so the pairs appear only on failures. |
| The message exceeds 1024 bytes | Kyverno truncates the end of the message, so it removes pairs first. The policy report keeps the full values. |

## Migration (optional)

N/A for the API. The feature is off by default, so existing clusters see no change after an upgrade. If an operator turns it on, the event message for an ivpol with `auditAnnotations` gets a longer suffix. The prefix stays the same, so consumers that match the start of the message keep working.

## Security considerations

- Wider audience: In many clusters, more users can read events than policy reports. A namespace user with `get events` sees the annotation values for Pods in that namespace. Events on the policy go to the `default` namespace for a cluster-scoped ivpol. Policy authors must not put secrets or private predicate data in `auditAnnotations`.
- Author control: Only the policy author decides the content. The resource creator cannot add keys. If the author reads resource fields, those fields can appear in values. Quoting with `%q` keeps a value from injecting fake `key=value` pairs.
- Opt-in: An operator decides to expose annotation values in events. Policy authors cannot turn the feature on for themselves.
- Engine data stays out: Only `auditAnnotations` reach events. Keys that an engine adds to rule properties do not.
- Volume: The change adds bytes to each event, not new events. Success events stay behind `generateSuccessEvents`.
- RBAC, network calls, and admission failure behavior do not change. `auditAnnotations` already run today, so the change adds no new registry calls.

## Drawbacks

- Kubernetes caps an event message at 1 KiB, and Kyverno truncates longer messages. Policies with many images or long values lose data in the event. The policy report keeps the full values.
- Data in a text message is less structured than a report. Consumers must parse `key="value"` pairs.
- A cluster-scoped ivpol puts its policy events in `default`. Some consumers must collect that namespace to see them.
- `RuleResponse` gets one more field, and the ivpol engine must set it on every result path.
- An author must write guards for calls that can fail. Without a guard, one failing annotation removes all of them.

## Alternatives

New `events` field in the ivpol spec. A field with CEL expressions for message, reason, and type gives full control. It needs a CRD change in `github.com/kyverno/api` and a new API review. `auditAnnotations` already give authors the data, so a second mechanism adds surface for little gain.

Cross-policy data, for example an ivpol feeding a `GeneratingPolicy` that creates events. This matches the original request most closely. It needs a new data channel between policy types and a defined order of evaluation. Closed PR #15158 tried this for the legacy engine. The size of the change is out of proportion to the need.

Structured annotations on the `Event` object. Kyverno can also write each property as an annotation on the event. Many event consumers, including Datadog, do not read event annotations, so the message stays the primary carrier. This can be added later without a breaking change.

Do nothing, and use policy reports. Users can export `PolicyReport` results through Policy Reporter or a custom collector. This needs an extra component for each consumer. The motivation for this KDP is to avoid that.

Kyverno logs. Logs carry some image details today, but log text is not a stable interface.

Validation `messageExpression`. Authors can put image details in the failure message today, with no change to Kyverno. This approach has the three limits in [Motivation](#motivation): failures only, one validation only, and no attestation data after a failed check. If admission is denied, users read the same message, so the workaround mixes data for consumers into that text. `auditAnnotations` carry the data on pass and fail, and they keep it apart from the user-facing message.

## Prior art

- Kubernetes `ValidatingAdmissionPolicy` `auditAnnotations` write CEL values into the API server audit log. This proposal reuses the same field and idea for Kubernetes events.
- The legacy `ClusterPolicy` had `reportProperties` for policy reports, with no event output.
- PR #15158 persisted attestation data across legacy rules. Maintainers closed it, and Kyverno 1.20 removed the legacy engine.

## Unresolved questions

Before acceptance:

- Annotation errors: This KDP keeps the current behavior. If one expression fails, the engine drops every annotation and reports an error for the policy. The error event has no pairs. Dropping only the failing key and keeping the verdict is a separate change, because it also changes reports. A maintainer can ask to include it, or to track it in a new issue.
- Configuration name: `auditAnnotationsInEvents` is a working name. Maintainers can prefer a per-policy switch instead of a cluster-wide key.
- Format: `key="value"` pairs joined by `, ` is the proposed format. Maintainers can prefer another format, for example compact JSON.

During implementation:

- Placement of truncation: at the limit, Kyverno can drop whole pairs or cut the last pair.
- Repeated calls: The guard in the example calls `verifyAttestationSignatures` a second time. Implementation must make sure that the request cache makes the second call cheap.

Out of scope:

- `ValidatingPolicy` and other CEL policy types.
- Events for results that a `PolicyException` skips.

## CRD changes (optional)

N/A. The proposal uses the existing `auditAnnotations` field.
