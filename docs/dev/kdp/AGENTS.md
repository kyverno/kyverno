# AGENTS.md — Kyverno Design Proposals

Read this before you use anything in `docs/dev/kdp/` as context. To write or revise a KDP, use the
[`create-kdp`](../../../.github/skills/create-kdp/SKILL.md) skill and [README.md](./README.md).

## KDPs aren't the current design

A KDP records a proposal and its reasoning as of its `updated` date. Nobody updates it as the code changes, so
assume it has drifted.

- **Use KDPs for the why, not the what.** Read one to understand intent, rejected alternatives, and constraints.
  Don't use one to answer "how does this work now?"
- **The code wins.** If a KDP disagrees with the code, the code is right. Don't change code to match a KDP, and don't
  report a mismatch as a bug unless the behavior is wrong on its own terms.
- **Check the source order.** For current behavior, use the code and its tests, then the API types in `api/` and the
  generated CRDs, then `docs/dev/` and active notes in `docs/designs/`, then user docs on kyverno.io.

## Read the front matter first

| `status` | How to treat the KDP |
| --- | --- |
| `draft`, `proposed` | Not built. Describe it as a proposal, never as existing behavior. |
| `accepted`, `implementing` | Agreed design, possibly partly built. Check the code for what exists. |
| `implemented` | Shipped as of `updated`. The code has probably moved on since. |
| `rejected`, `withdrawn` | Not pursued. Useful only for its reasoning. |
| `superseded` | Replaced. Follow `superseded_by` instead. |

The `updated` date tells you how old the record is. The `prs` list links the implementation, which is a better guide
to what shipped than the KDP text.
