---
kdp: 0000  # the KDP issue number; must match the folder name
issue: https://github.com/kyverno/kyverno/issues/0000
title: Your title
authors:
  - "@your-github-handle"
status: draft
created: YYYY-MM-DD
updated: YYYY-MM-DD
supersedes: []
superseded_by: null
prs: []
---

<!--
See docs/dev/kdp/README.md for the process, front matter, and statuses.
Don't write a KDP until its issue has the kdp-required label. Name the folder
<issue-number>-<short-name>, for example 18479-schema-driven-cel-processing.
Use Mermaid for diagrams. Mark any section that doesn't apply as "N/A".
-->

# KDP 0000: Your title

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

Provide a one-paragraph explanation of the feature.

## Definitions

Define terms that may be unfamiliar to Kyverno users or reviewers.

## Motivation

- Why should Kyverno make this change?
- Which use cases does it support?
- What outcome is expected?

## Goals and non-goals

- List the outcomes this KDP must achieve.
- List related problems, options, or details this KDP deliberately leaves out,
  such as work tracked by another issue or KDP. Use one sentence for each.

## Proposal

Provide a high-level, user-facing description of the feature.

- Define new terminology.
- Explain the feature primarily through examples.
- Include representative errors, warnings, and migration guidance where
  applicable.
- Describe how existing and new users will learn and adopt the feature.

## Implementation

Explain the technical design in sufficient detail to implement and review it.
Return to the examples in the proposal and show how the implementation makes
them work.

## Migration (optional)

Document public API or compatibility breaks and the steps required to migrate.

## Security considerations

Describe the effect on Kyverno's security posture: new permissions or RBAC,
new network calls or external data sources, changes to admission failure
behavior, and how a malicious policy or resource could abuse the feature.
Write "N/A" only if the KDP has no security effect.

## Drawbacks

Explain the costs, limitations, and reasons not to adopt the proposal.

## Alternatives

- Which other designs were considered?
- Why is this proposal preferable?
- What happens if Kyverno does nothing?

## Prior art

Discuss relevant prior art, including useful and unsuccessful approaches.

## Unresolved questions

- Which questions must be resolved before acceptance?
- Which questions can be resolved during implementation?
- Which related topics are intentionally out of scope?

## CRD changes (optional)

Document proposed changes to core CRDs or extensions.
