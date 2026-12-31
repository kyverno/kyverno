---
name: create-kdp
description: Draft or update a Kyverno Design Proposal (KDP) in docs/dev/kdp/. Use when asked to write, start, draft, or revise a KDP, design proposal, or architecture proposal for kyverno/kyverno.
---

Follow [`docs/dev/kdp/README.md`](../../../docs/dev/kdp/README.md) and the template in
[`docs/dev/kdp/0000-template/README.md`](../../../docs/dev/kdp/0000-template/README.md). They are the source of truth;
don't restate them here.

1. Find the KDP issue. A new KDP needs an open issue in kyverno/kyverno with the `kdp-required` label
   (`gh issue view <n> --json labels`). If there's no issue, or it lacks the label, stop and tell the user to open a
   [KDP issue](https://github.com/kyverno/kyverno/issues/new?template=kdp.yaml) and wait for maintainers. Don't pick a
   number yourself: the issue number is the KDP number.
2. Copy the template to `docs/dev/kdp/<issue>-<short-name>/`, where `<short-name>` is lowercase kebab-case.
3. Fill in the front matter: `kdp` and `issue` must match the folder number, `authors` lists GitHub handles, and
   `status` starts as `draft`.
4. Draft each section from the issue and the user's context. Keep rejected designs in Alternatives, keep open
   decisions in Unresolved questions instead of deciding them silently, and fill in Security considerations. Use
   Mermaid for diagrams.
5. Add the KDP to the index table in `docs/dev/kdp/README.md`.
6. Confirm the folder name matches the issue number, every front matter field in the README's *Front matter* section
   is filled in, and every template section is present or marked "N/A". The **Check KDPs** pull request check
   validates the submitted folder and front matter; `node .github/tests/check-kdp.test.mjs` only tests the checker
   itself.

Don't update user documentation or code because a KDP was drafted; that belongs with the implementation.
