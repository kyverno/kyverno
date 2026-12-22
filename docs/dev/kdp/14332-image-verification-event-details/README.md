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
prs: []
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
- [Migration (optional)](#migration-optional)
- [Security considerations](#security-considerations)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Prior art](#prior-art)
- [Unresolved questions](#unresolved-questions)
- [CRD changes (optional)](#crd-changes-optional)

## Overview

Kyverno emits Kubernetes events for each `ImageValidatingPolicy` result, but the events carry only the verdict and an error message. This KDP adds the values of the policy's `auditAnnotations` to the event message. A policy author can then put image references, digests, attestors, and attestation fields into events with CEL. Any tool that collects Kubernetes events can use them without reading policy reports or Kyverno logs.

## Definitions

- `ImageValidatingPolicy` (ivpol): the CEL policy type in `policies.kyverno.io` that verifies image signatures and attestations.
- `auditAnnotations`: a list of keys and CEL value expressions in an ivpol spec. Kyverno evaluates them for each admission request.
- Rule properties: the key and value pairs on a rule response. Kyverno copies them into the `properties` field of a policy report result.
- Event consumer: a tool that collects Kubernetes events, for example Datadog, Grafana Loki, Splunk, or `kubectl get events`.

## Motivation

Many teams build security dashboards and alerts from Kubernetes events. Events are a standard Kubernetes API, and most monitoring agents collect them with no extra setup. Policy reports are Kyverno CRDs, so each consumer needs a custom integration to read them.

Today an ivpol result produces these events:

| Result | Event reason | Regarding | Message |
| --- | --- | --- | --- |
| Fail or error | `PolicyViolation` | The policy | `Pod ns/name: [policy] fail; <validation message>` |
| Fail, not blocked | `PolicyViolation` | The resource | `policy <name>/<rule> fail: <validation message>` |
| Pass, with `generateSuccessEvents` on | `PolicyApplied` | The policy | `Pod ns/name: pass` |

None of these events name the image, the digest, the attestor, or a value from the attestation. A consumer can count failures by policy, but it cannot answer "which images failed" or "which builder produced the images that we admitted".

A partial workaround exists for failures. An ivpol validation accepts a `messageExpression`. If that validation fails, the engine evaluates the expression and uses the result as the rule message (`pkg/image/verification/evaluator/policy.go`). The message goes into both `PolicyViolation` events, so an author can put the image reference or digest in it. The workaround has three limits:

1. It covers failures only. If a validation passes, the engine does not evaluate its `messageExpression`. The pass event always says `pass`.
2. It covers one validation only. The engine stops at the first failed validation, so the event carries only that message.
3. It often cannot read attestation data. If a signature or attestation check fails, `extractPayload` has no verified payload to read.

Issue #14332 shows the current workaround. The reporter's dashboard reads image results from Kyverno log lines, such as `image attestors verification succeeded` and `validation failed`. Log text is not a stable interface, and it changes between releases. The reporter first tried a `generate` rule that copied attestation data into an `Event`. That approach used the legacy `ClusterPolicy` API, which Kyverno 1.20 removed.

The expected outcome: a policy author decides which verification details matter, and every event consumer receives them in the event.

## Goals and non-goals

Goals:

- Put the values of ivpol `auditAnnotations` into the `PolicyViolation` and `PolicyApplied` events for that policy.
- Let a policy author choose the content with the CEL functions that ivpol already has: `getImageData`, `extractPayload`, `verifyImageSignatures`, and `verifyAttestationSignatures`.
- Keep the event format readable by any event consumer, with no dependency on one vendor.
- Keep the existing message prefix unchanged, so that current searches and parsers keep working.

Non-goals:

- Support for the legacy `ClusterPolicy` `verifyImages` rule. Kyverno 1.20 removed it.
- Sharing of data between two policies, for example from an ivpol to a `GeneratingPolicy`.
- A new field in the ivpol CRD for event templates. See [Alternatives](#alternatives).
- Changes to which results produce events. The `generateSuccessEvents` and `omitEvents` configuration stays as it is.
- Changes to policy reports. Reports already show the rule properties.

## Proposal

A policy author adds `auditAnnotations` to an ivpol. Each annotation has a key and a CEL `valueExpression`. Kyverno already evaluates them on a pass and on a validation failure, and it already writes the results to the policy report. With this proposal, Kyverno also appends them to the event message.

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
        images.containers.map(image, extractPayload(image, attestations.slsa).runDetails.builder.id).join(",")
```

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

In the failure example, the `builder` annotation is missing. If an expression fails, ivpol already reports an error for the policy. If data is absent, the expression must return an empty string. Kyverno drops empty values.

A consumer can then filter or parse events. For example, a Datadog event query for `"PolicyViolation" "images="` finds failed images, and a log pipeline can extract `key="value"` pairs into facets.

Users learn about the feature from the ivpol documentation for `auditAnnotations` and from the events documentation on kyverno.io.

## Implementation

The change is in the shared event builders, not in the ivpol engine. The ivpol engine already passes `result.AuditAnnotations` into `engineapi.RulePass` and `engineapi.RuleFail` as rule properties (`pkg/cel/policies/ivpol/engine/engine.go`). The `required` check in `enforceRequired` also keeps them.

1. Add a helper in `pkg/event` that formats rule properties as `key="value"` pairs. The helper sorts keys, quotes values with Go `%q`, and joins pairs with `, `. Sorting keeps messages stable for consumers and tests.
2. In `buildPolicyEventMessage` (`pkg/event/events.go`), append `; ` and the formatted properties after the existing message.
3. In `NewResourceViolationEvent`, append the properties the same way.
4. In `NewPolicyAppliedEvent`, read the properties of the passed rules in `engineResponse.PolicyResponse.Rules` and append them. An ivpol has one rule response, so the message has one set of properties.
5. Keep the existing 1024-byte message limit and its truncation at a rune boundary. Properties come last, so truncation removes them before it removes the verdict.
6. Gate the change behind the configuration described in [Unresolved questions](#unresolved-questions).

Tests:

- Unit tests in `pkg/event` for property ordering, quoting, empty maps, and truncation.
- Extend the chainsaw test `test/conformance/chainsaw/image-validating-policies/report/admission/`. It already has an `auditAnnotations` policy and an `events-assert.yaml` file. The test asserts that the event message contains `label="prod"`.

```mermaid
flowchart LR
    A[Admission request] --> B[ivpol engine]
    B -->|evaluate auditAnnotations| C[Rule response with properties]
    C --> D[Ephemeral report]
    C --> E[event builders in pkg/event]
    E -->|message + key=value pairs| F[Kubernetes Event]
    F --> G[Event consumers]
```

## Migration (optional)

N/A for the API. The event message for a policy with `auditAnnotations` gets a longer suffix. The prefix stays the same, so consumers that match the start of the message keep working. If the change is opt-in, existing clusters see no change until an operator turns it on.

## Security considerations

- Wider audience: In many clusters, more users can read events than policy reports. A namespace user with `get events` sees the annotation values for Pods in that namespace. Events on the policy go to the `default` namespace for a cluster-scoped ivpol. Policy authors must not put secrets or private predicate data in `auditAnnotations`.
- Author control: Only the policy author decides the content. The resource creator cannot add keys. If the author reads resource fields, those fields can appear in values. Quoting with `%q` keeps a value from injecting fake `key=value` pairs.
- Volume: The change adds bytes to each event, not new events. Success events stay behind `generateSuccessEvents`.
- RBAC, network calls, and admission failure behavior do not change. `auditAnnotations` already run today, so the change adds no new registry calls.

## Drawbacks

- Kubernetes caps an event message at 1 KiB, and Kyverno truncates longer messages. Policies with many images or long values lose data in the event. The policy report keeps the full values.
- Data in a text message is less structured than a report. Consumers must parse `key="value"` pairs.
- A cluster-scoped ivpol puts its policy events in `default`. Some consumers must collect that namespace to see them.
- The change touches events for every policy type that sets rule properties, not only ivpol. See [Unresolved questions](#unresolved-questions).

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

- Opt-in or always on: Kyverno can append properties always. Or, if a new key in the Kyverno ConfigMap is `true`, Kyverno appends them. Opt-in is safer because events reach a wider audience. Always on is simpler.
- Scope: The shared builders also serve `ValidatingPolicy` and other CEL policies that set `auditAnnotations`. The change can apply to all of them, or only to ivpol.
- Format: `key="value"` pairs joined by `, ` is the proposed format. Maintainers can prefer another format, for example compact JSON.

During implementation:

- Placement of truncation: at the limit, Kyverno can drop whole pairs or cut the last pair.
- Error results: If an expression errors, ivpol returns no `auditAnnotations`. The error event can add a note that properties are missing.

Out of scope:

- Events for background scans of ivpol.
- Events for results that a `PolicyException` skips.

## CRD changes (optional)

N/A. The proposal uses the existing `auditAnnotations` field.
