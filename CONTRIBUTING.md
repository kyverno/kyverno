# Contributor Guidelines for Kyverno

[Kyverno and its sub-projects](https://github.com/kyverno#projects) follow the contributor guidelines published at: https://github.com/kyverno/community/blob/main/CODE_OF_CONDUCT.md.

Please review the general guidelines before proceeding further to the project specific information below.

### Fix or Improve Kyverno Documentation

The [Kyverno website](https://kyverno.io), like the main Kyverno codebase, is stored in its own [git repo](https://github.com/kyverno/website). To get started with contributions to the documentation, [follow the guide](https://github.com/kyverno/website#contributing) on that repository.

### Developer Guides

To learn about the code base and developer processes, refer to the [development guide](/DEVELOPMENT.md).

### Good First Issues

Maintainers identify issues that are ideal for new contributors with a `good first issue` label.

View all Kyverno [good first issues](https://github.com/kyverno/kyverno/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22).

### Pull Request Guidelines

In the process of submitting your PRs, please read and abide by the template provided to ensure the maintainers are able to understand your changes and quickly come up to speed. There are some important pieces that are required outside the code itself. Some of these are up to you, others are up to the maintainers.

Every pull request must close an issue that is out of triage:

- Link the issue in the PR description with `Closes #1234`, `Fixes #1234`, or `Resolves #1234`, or link it from the **Development** section of the PR sidebar. The `PR linked issue` check fails until you do.
- New issues start with a `triage` label. Before you open a PR, ask a maintainer, on the issue or in the [Kyverno Slack channel](https://kubernetes.slack.com/), to triage the issue. A PR that links an issue with a `triage` or `triage:*` label is closed automatically. After the issue is triaged, reopen the PR.
- Bot PRs and automated cherry-picks into `release-*` branches are exempt. For a manual backport into a `release-*` branch, link the original issue, even if it's already closed.

1. Provide Proof Manifests allowing the maintainers and other contributors to verify your changes without requiring they understand the nuances of all your code.
2. For new or changed functionality, this typically requires documentation, so raise a corresponding issue (or, better yet, raise a separate PR) on the [documentation repository](https://github.com/kyverno/website).
3. Test your change with the [Kyverno CLI](https://kyverno.io/docs/kyverno-cli/) and provide a test manifest in the proper format. If your feature/fix does not work with the CLI, a separate issue requesting CLI support must be made. For changes that can be tested as an end user, we require conformance/e2e tests by using the `chainsaw` tool. See the [Chainsaw quick-start guide](https://kyverno.github.io/chainsaw/latest/quick-start/) for how and when to write these tests. If your change touches the CEL admission path (`pkg/cel/policies/*` or `pkg/webhooks/resource/{vpol,mpol}`), see [Performance benchmarks](docs/dev/README.md#performance-benchmarks) for how the `make check-perf` gate works (it runs post-merge, not per pull request) and what to do if it fails.
4. Indicate which release this PR is triaged for (maintainers). This step is important, especially for the documentation maintainers, in order to understand when and where the necessary changes should be made.

### Write your own PR descriptions and replies

AI can help write the code, but explaining it is your job. Grammar, spelling, and translation tools are fine on text you wrote; pasting generated text is not.

- **Replies to human reviewers: always yours, no exceptions.** Everyone, maintainers included, answers human review in their own words. A reviewer is spending their time on your change; they should be talking to you. Replies to review bots aren't covered by this.
- **PR and issue descriptions: yours.** Explain what changed, why, and how you verified it. Maintainers are strongly encouraged to follow this too.
- **Code comments: preferably yours.** If AI wrote a comment, rewrite it in your own words or remove it.

If the description or your replies read as generated, or you can't answer follow-up questions about your own change, the PR may be closed.

### Keep PRs small

Keep PRs small and single-purpose: one logical change per PR. A PR against `main` with more than ~500 hand-written changed lines, not counting generated files (see [ARCHITECTURE.md](ARCHITECTURE.md)'s "Generated / no-edit zones", plus `go.sum` and the generated CLI docs under `docs/user/cli/`) or non-Go test fixtures under `test/`, won't be reviewed until its author has demoed it, in one of two ways:

- Present it at a [Kyverno maintainers meeting](https://kyverno.io/community/#community-meetings). Add it to the meeting agenda and link the agenda item in the PR.
- Post a recorded demo video on the PR.

A bot labels oversized PRs `needs-demo`; a maintainer adds `demo-done` once the demo has happened. Splitting the work into smaller PRs avoids this step. This rule applies to everyone, maintainers included.

### The E2E Gate status

The `Tests` workflow (the conformance/e2e suite, the k6 tests and the performance benchmarks) is too slow to run on every pull request, so it runs after merge, in scheduled batches on `main` and the supported release branches. The failed jobs of a failed run are re-run once automatically. When any part of it still fails, a tracking issue labelled `e2e-failure` is opened, and every open pull request to that branch, except one a maintainer has bypassed (see the end of this section), shows a red **E2E Gate** status until the branch passes again.

If your pull request shows a red E2E Gate:

- It is not caused by your pull request, and you don't need to do anything. The status reports the state of the branch you are targeting, not your changes.
- "Details" links to the tracking issue, which lists the failing jobs and explains how the gate clears.
- It turns green by itself, without a push, when the `Tests` workflow passes on the branch or the tracking issue is closed.
- To investigate a failure yourself, see [Running conformance tests](DEVELOPMENT.md#running-conformance-tests) in the development guide.

The pull request that fixes the branch needs to get through while the gate is red. A maintainer adds the `e2e-gate-bypass` label to it, which turns its E2E Gate green.

## Release Processes

Review the Kyverno release process at: https://kyverno.io/docs/releases/
