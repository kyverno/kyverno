# Kyverno Design Proposals

A Kyverno Design Proposal (KDP) records a substantial design decision before
implementation starts. It gives the community a consistent way to review the
design, build consensus, and keep the reasoning next to the code it shapes.

Every KDP starts as a GitHub issue. Maintainers decide from the issue whether
the idea needs a KDP. You write a KDP only after the issue has the
`kdp-required` label.

The archived [kyverno/KDP](https://github.com/kyverno/KDP) repository holds
proposals written before this process. Those proposals are historical
records; don't open new proposals or revisions there.

## When to write a KDP

Maintainers ask for a KDP when the discussion needs structure: several rounds
of feedback, competing tradeoffs, broad stakeholder input, or a durable design
record. Examples:

- A new policy type, rule type, or CRD, or a change to an existing CRD.
- A change to user-facing behavior of the admission, background, reports, or
  cleanup controllers.
- A new CLI command or a breaking change to an existing one.
- A cross-cutting architectural change, such as a new controller or a new
  storage backend.
- A change to a project process, such as release, CI, or governance
  automation.

You don't need a KDP for:

- Bug fixes.
- Small features scoped to one component that the issue and pull request can
  settle.
- Documentation changes.
- Dependency updates.
- Refactoring that doesn't change public interfaces.

## Where design information lives

| Artifact | Purpose | When to use |
| --- | --- | --- |
| GitHub issue | Scope a bug, feature request, or idea | Always start here |
| KDP issue | Propose an idea that may need a design review | You expect the change to need a KDP |
| KDP | Reach agreement on a cross-cutting design | The KDP issue has the `kdp-required` label |
| [Design note](../../designs/README.md) | Record the reasoning for a smaller change next to the code | The change doesn't need a KDP, but the reasoning is worth keeping |

## Process

```mermaid
flowchart LR
    A[KDP issue] -->|maintainers add kdp-required| B[KDP pull request]
    A -->|closed as not planned| R[Declined]
    B --> C[Review]
    C -->|core maintainer adds label| D[7-day final comment period]
    D -->|no open objection + 1 core maintainer approval| E[Merged: accepted]
    D -->|objection| C
```

### 1. Open a KDP issue

Open a [KDP issue](https://github.com/kyverno/kyverno/issues/new?template=kdp.yaml)
that describes the problem and your idea in brief. Keep it short: the issue
helps maintainers decide whether the idea is worth a full design, not review
the design itself.

### 2. Wait for a maintainer decision

Maintainers review KDP issues during triage:

- To accept the idea for design review, a maintainer adds the `kdp-required`
  label.
- To decline the idea, a maintainer closes the issue as not planned and
  explains why.
- If the change doesn't need a KDP, a maintainer says so and you continue with
  a regular pull request.

The issue number becomes the KDP number. Maintainers don't assign numbers
separately.

### 3. Write the KDP

Copy the template into a folder named after the issue number and a short
description:

```shell
cp -r docs/dev/kdp/0000-template docs/dev/kdp/<issue-number>-<short-name>
```

Use lowercase letters, digits, and hyphens for `<short-name>`, for example
`docs/dev/kdp/18479-schema-driven-cel-processing/`. Put the proposal in
`README.md`, and add diagrams or appendices to the same folder. Prefer
[Mermaid](https://mermaid.js.org/) diagrams to images.

Fill in the front matter. Set `status: draft` while you iterate, and
`status: proposed` when the KDP is ready for broad review.

### 4. Open a pull request

Open a pull request that adds the KDP folder and references the issue, for
example `Refs #18479`. The pull request is where the review happens.

The **KDP** check validates the front matter. For a new KDP, it also fails
unless the issue in the front matter has the `kdp-required` label. If a
maintainer adds the label after you open the pull request, re-run the check.

### 5. Review and accept

1. Incorporate feedback from the community and from automated reviews.
   AI reviewers, such as CodeRabbit and Copilot, comment on every KDP, but
   their reviews are advisory and never count as an approval.
2. When the KDP is ready, a member of
   [`@kyverno/kyverno-core-maintainers`](https://github.com/orgs/kyverno/teams/kyverno-core-maintainers)
   adds the `final-comment-period` label. This starts a seven-day final comment
   period (FCP) for objections.
3. During the FCP, any core maintainer can object by requesting changes on the
   pull request. An objection returns the KDP to review until it's resolved.
   Adding the label again restarts the FCP.
4. After the FCP, the author sets `status: accepted`. The **KDP check** fails
   a change to `accepted`, `implementing`, or `implemented` until the pull
   request has had the `final-comment-period` label for seven days.
5. One approval from a core maintainer merges the KDP. The required
   **KDP approval** status stays pending until someone listed in
   [`.github/KDP_APPROVERS`](../../../.github/KDP_APPROVERS) approves the
   latest commit, and [CODEOWNERS](../../../CODEOWNERS) assigns the review.
   The status updates shortly after each review, and a new push needs a new
   approval. A rejected KDP can also
   merge with `status: rejected`, so the reasoning stays on record.

Acceptance guides implementation, but it doesn't guarantee a release or a
delivery date, and it doesn't replace API review, tests, documentation, or
release notes.

### Stale KDP requests

If nobody opens a KDP pull request within 60 days of the `kdp-required`
label, automation adds the `kdp-stale` label and comments on the issue. A
comment on the issue resets the timer. After another 30 days without
activity, automation removes `kdp-required` and `kdp-stale`. The issue stays
open, and a maintainer can add `kdp-required` again when someone is ready to
write the KDP. Add `no-stale` to exempt an issue.

## Front matter

Every KDP `README.md` starts with YAML front matter:

```yaml
---
kdp: 18479
issue: https://github.com/kyverno/kyverno/issues/18479
title: Schema-driven CEL processing
authors:
  - "@github-handle"
status: draft
created: 2026-09-20
updated: 2026-09-22
supersedes: []
superseded_by: null
prs: []
---
```

- `kdp`: the issue number. It must match the folder name.
- `issue`: the KDP issue in this repository. For a new KDP, the issue must be
  open and have the `kdp-required` label.
- `title`: the KDP title.
- `created` and `updated`: dates in `YYYY-MM-DD` format.
- `authors`: GitHub handles of the authors, who own the KDP.
- `status`: one of the statuses below.
- `supersedes` and `superseded_by`: links between KDPs that replace each other.
- `prs`: the KDP pull request, followed by implementation pull requests.

## Status

| Status | Meaning |
| --- | --- |
| `draft` | The author is still developing the KDP. Expect major changes. |
| `proposed` | The KDP is ready for broad review. |
| `accepted` | The KDP passed review and the FCP. |
| `implementing` | Implementation is in progress. Link pull requests in `prs`. |
| `implemented` | The feature shipped. Record the release when practical. |
| `rejected` | Maintainers decided not to pursue the design. |
| `withdrawn` | The author or maintainers stopped before a decision. |
| `superseded` | Another KDP replaces this one. Set `superseded_by`. |

## Maintaining a KDP

A KDP is a point-in-time design record, not a description of the current
design. It records what was proposed and why, as of its `updated` date. The
code drifts from it over time, and that's expected.

When you need current behavior, use these sources, most authoritative first:

1. The code and its tests.
2. The API types in `api/` and the generated CRDs.
3. Developer docs in `docs/dev/` and active notes in `docs/designs/`.
4. User docs on [kyverno.io](https://kyverno.io).
5. KDPs, for the reasoning behind a design.

If a KDP disagrees with the code, the code is right. Don't change code to
match a KDP; fix the code only when the behavior is a bug on its own terms.

- Update an accepted KDP when an architectural or API decision changes
  materially during implementation.
- Don't edit an implemented KDP to track routine drift. Write a new KDP when a
  later change introduces a substantial new design or reverses a decision.
- If you change a KDP you didn't write, mention its authors in the pull
  request.

## Index

| KDP | Title | Status |
| --- | --- | --- |
| [14332](14332-image-verification-event-details/README.md) | Image verification details in Kubernetes events | Draft |
| [18479](18479-schema-driven-cel-processing/README.md) | Schema-driven CEL processing | Proposed |
