# AGENTS.md — Kyverno

This file provides context for AI coding agents working on the Kyverno codebase.

## Project Overview

Kyverno is a Kubernetes-native policy engine for security, compliance, automation, and governance through policy-as-code. It validates, mutates, generates, and cleans up Kubernetes resources using admission controls and background scans, and verifies container image signatures for supply chain security.

- **Language:** Go
- **Module:** `github.com/kyverno/kyverno`
- **License:** Apache 2.0
- **Go version:** See `go.mod` for the current version

## Repository Structure

```text
api/                  # Kubernetes API type definitions (CRDs)
  kyverno/            #   kyverno.io API group (v1, v1beta1, v2, v2alpha1, v2beta1)
  policyreport/       #   wgpolicyk8s.io API group
  reports/            #   reports.kyverno.io API group
cmd/                  # Entry points for all binaries
  kyverno/            #   Main admission controller
  kyverno-init/       #   Init container (kyvernopre) — pre-flight resource cleanup
  cli/                #   Kyverno CLI (kubectl-kyverno)
  cleanup-controller/ #   Cleanup controller
  reports-controller/ #   Reports controller
  background-controller/ # Background controller (generate/mutate existing)
  readiness-checker/  #   Readiness checker (check-endpoints, check-http, scale-deploy, delete-webhooks)
  internal/           #   Shared bootstrap helpers composed by kyverno, kyverno-init, cleanup-controller,
                      #   reports-controller, and background-controller (not cli or readiness-checker, which
                      #   don't import it)
pkg/                  # Core library code
  engine/             #   Policy engine (rule evaluation, matching, context)
  webhooks/           #   Admission webhook handlers
  controllers/        #   Controller implementations
  cel/                #   CEL-based policy evaluation
  client/             #   Generated Kubernetes clientset, listers, informers for Kyverno's own CRDs and the
                      #   external policies.kyverno.io types (never hand-edit)
  clients/            #   Instrumented client wrappers (metrics/tracing/logging); dclient is the preferred
                      #   entry point for new code needing dynamic/discovery-based access to arbitrary GVKs
  config/             #   Runtime configuration
  toggle/             #   Feature flags
  logging/            #   Structured logging utilities
  metrics/            #   Prometheus metrics
  validation/         #   Policy validation logic
  autogen/            #   Auto-generation of rules for Pod controllers
  image/              #   Image signature/attestation verification (cosign + notary verifiers live under
                      #   image/verifiers/{cpol,ivpol}/{cosign,notary}; pkg/cosign and pkg/notary no longer exist)
  sigstoretuf/        #   TUF root/trust management for sigstore, used by pkg/image's cosign verifiers
  utils/              #   Shared utilities
ext/                  # Small standalone utility packages
charts/               # Helm charts
  kyverno/            #   Main Kyverno chart
  kyverno-policies/   #   Default policies chart
config/               # CRD manifests and install manifests
  crds/               #   Generated CRD YAML files
test/                 # Tests
  cli/                #   CLI test cases (kyverno test)
  conformance/        #   Conformance / e2e tests (chainsaw)
  fuzz/               #   Fuzz tests
  policy/             #   Policy test fixtures
docs/                 # Internal developer documentation
  dev/                #   API design, controllers, logging, feature flags, reports
    proposals/        #   Kyverno Design Proposals and proposal lifecycle
scripts/              # Build and CI scripts
hack/                 # Code generation helpers
```

## Build System

The project uses `make` extensively. Tools are auto-installed into `.tools/` on first use.

### Key Build Commands

| Command | Description |
|---|---|
| `make build-all` | Build all binaries |
| `make build-kyverno` | Build the main kyverno binary → `cmd/kyverno/kyverno` |
| `make build-kyverno-init` | Build kyvernopre binary → `cmd/kyverno-init/kyvernopre` |
| `make build-cli` | Build CLI binary → `cmd/cli/kubectl-kyverno/kubectl-kyverno` |
| `make build-cleanup-controller` | Build cleanup controller binary |
| `make build-reports-controller` | Build reports controller binary |
| `make build-background-controller` | Build background controller binary |
| `make install-tools` | Install all development tools into `.tools/` |
| `make clean-tools` | Remove installed tools |

### Formatting & Linting

| Command | Description |
|---|---|
| `make fmt` | Run `go fmt ./...` |
| `make vet` | Run `go vet ./...` |
| `make imports` | Fix imports with `goimports` |
| `make fmt-check` | Verify formatting (fails if diff is non-empty) |
| `make imports-check` | Verify imports (fails if diff is non-empty) |
| `make unused-package-check` | Run `go mod tidy` check |

Linting is configured via `.golangci.yml` (golangci-lint v2). Enabled linters include `gosec`, `misspell`, `paralleltest`, `unconvert`, `errname`, `importas`, and others. The `importas` linter enforces specific import alias conventions — see `.golangci.yml` for the full alias rules.

Formatters enabled: `gci`, `gofmt`, `gofumpt`, `goimports`.

**Pre-commit checklist (required for code changes):**

- Run `make imports fmt` before committing.
- Run `make imports-check fmt-check` and ensure both pass.

**Pre-PR checks (required before opening/updating a PR):**

- Run `make codegen-all-code` then `make verify-codegen`.
- Run `./.tools/golangci-lint run` (install first with `make install-tools` if needed).


### Testing

| Command | Description |
|---|---|
| `make test-unit` | Run all unit tests with race detector and coverage |
| `make test-cli` | Run all CLI tests |
| `make test-cli-local` | Run local CLI test suite |
| `make test-clean` | Clear Go test cache |
| `make helm-test` | Run Helm chart tests |

- **Unit tests:** `go test -race -covermode atomic -coverprofile coverage.out ./...`
- **CLI tests:** Use `kubectl-kyverno test` against test fixtures in `test/cli/`
- **Conformance/E2E tests:** Use [chainsaw](https://kyverno.github.io/chainsaw/latest/quick-start/) in `test/conformance/`
- **Fuzz tests:** Located in `test/fuzz/`

### Code Generation

Code generation is heavily used. **Always run codegen after modifying API types.**

| Command | Description |
|---|---|
| `make codegen-all` | Run all code generation (code + docs) |
| `make codegen-all-code` | Generate all code (API, clients, CRDs, CLI, helm, manifests) |
| `make codegen-api-all` | Generate API register and deepcopy functions |
| `make codegen-client-all` | Generate clientset, listers, informers, wrappers |
| `make codegen-crds-all` | Generate all CRD manifests |
| `make codegen-helm-all` | Generate Helm chart CRDs and docs |
| `make verify-codegen` | Verify generated code is up to date (CI check) |

Generated files follow these patterns:
- `zz_generated.deepcopy.go` — deep copy functions in API packages
- `zz_generated.register.go` — API type registrations
- `pkg/client/` — generated clientset, listers, informers
- `config/crds/` — generated CRD YAML manifests; `config/crds/kyverno/` is a frozen compatibility snapshot
  during the CEL migration — only GCE and UR `v2` regenerate, see `config/crds/kyverno/README.md`

### Docker Images (ko)

| Command | Description |
|---|---|
| `make ko-build-all` | Build all local images with ko |
| `make ko-build-kyverno` | Build kyverno image locally |
| `make ko-publish-all` | Build and publish all images |

### Local Development with KinD

| Command | Description |
|---|---|
| `make kind-create-cluster` | Create a local KinD cluster |
| `make kind-delete-cluster` | Delete the KinD cluster |
| `make kind-load-all` | Build and load all images into KinD |
| `make kind-deploy-kyverno` | Build, load, and deploy Kyverno via Helm |
| `make kind-deploy-all` | Deploy Kyverno + default policies |

Override `KIND_IMAGE` for k8s version, `KIND_NAME` for cluster name.

## Architecture

See **[ARCHITECTURE.md](./ARCHITECTURE.md)** for the full map: runtime boundaries for every binary, how `pkg/`
is layered (including the legacy `pkg/engine` vs. the newer CEL `pkg/cel` stack), sanctioned defaults (which
client package to use, how feature flags and user-facing events work), and the confirmed generated/no-edit zones.
Read it before making a structural change; don't restate it here as this section drifts otherwise.

### Nested AGENTS.md files

These packages have real, package-specific gotchas that don't belong at root scope — read the relevant one before
working in that area: [`api/`](./api/AGENTS.md), [`pkg/engine/`](./pkg/engine/AGENTS.md),
[`pkg/cel/`](./pkg/cel/AGENTS.md), [`pkg/webhooks/`](./pkg/webhooks/AGENTS.md),
[`pkg/background/`](./pkg/background/AGENTS.md), [`pkg/image/`](./pkg/image/AGENTS.md),
[`pkg/clients/`](./pkg/clients/AGENTS.md), [`pkg/admissionpolicy/`](./pkg/admissionpolicy/AGENTS.md), [`pkg/toggle/`](./pkg/toggle/AGENTS.md),
[`pkg/controllers/`](./pkg/controllers/AGENTS.md), [`pkg/event/`](./pkg/event/AGENTS.md), [`pkg/config/`](./pkg/config/AGENTS.md),
[`pkg/deprecations/`](./pkg/deprecations/AGENTS.md), [`pkg/utils/admission/`](./pkg/utils/admission/AGENTS.md),
[`pkg/utils/kube/`](./pkg/utils/kube/AGENTS.md), [`pkg/utils/api/`](./pkg/utils/api/AGENTS.md),
[`pkg/tls/`](./pkg/tls/AGENTS.md),
[`cmd/cli/kubectl-kyverno/exception/`](./cmd/cli/kubectl-kyverno/exception/AGENTS.md),
[`cmd/cli/kubectl-kyverno/commands/test/`](./cmd/cli/kubectl-kyverno/commands/test/AGENTS.md),
[`cmd/cli/kubectl-kyverno/output/color/`](./cmd/cli/kubectl-kyverno/output/color/AGENTS.md). Every claim in them is grounded in code actually read in the
session that wrote them, not inferred from directory structure — if one goes stale, fix it in place rather than
letting drift accumulate the way the old `pkg/cosign`/`cmd/tools` references did.

## API Design Rules

API types for `kyverno.io`, `policyreport` (`wgpolicyk8s.io`), and `reports.kyverno.io` live in `api/` with
versioned packages. **`policies.kyverno.io` (the CEL-based types) does not** — it lives in the external
`github.com/kyverno/api` module; see `api/AGENTS.md`. For versioning/stability/deprecation rules, see
[docs/context/shared/api-versioning.md](./docs/context/shared/api-versioning.md) — the single canonical copy;
don't restate rules here.

## Design Proposals

After the KDP handoff, new Kyverno Design Proposals (KDPs) live in
`docs/dev/proposals/`. Until then, submit new proposals and substantive
revisions to the separate `kyverno/KDP` repository. Start from
`docs/dev/proposals/template.md` after the handoff and follow the lifecycle
documented in `docs/dev/proposals/README.md`.

Proposals guide design review and implementation. They are historical design
records, not canonical post-release documentation, and may not be maintained
after implementation. Once a feature ships, rely on the implementation, API
documentation, tests, and user documentation for current behavior.

## Coding Conventions

- **Import aliases:** Enforced by `importas` linter. Key patterns:
  - `github.com/kyverno/kyverno/api/<group>/<version>` → `<group><version>` (e.g., `kyvernov2`)
  - `k8s.io/api/<group>/<version>` → `<group><version>` (e.g., `corev1`)
  - See `.golangci.yml` for the full alias table
- **Logging:** Uses `logr` with `zerologr` backend. Default level is 2. See `docs/dev/logging/logging.md`:
  - L0: Errors (with stack traces)
  - L2: Startup info, policy application results
  - L3: Variable evaluation, intermediate decisions
  - L4+: Debugging, execution path details
- **Feature flags:** Managed via the `pkg/toggle` package. Feature toggles are backed by environment variables and CLI flags. See `docs/dev/feature-flags/README.md`.
- **CGO:** Disabled (`CGO_ENABLED=0`)
- **Generated code:** Never edit files matching `zz_generated.*` or content in `pkg/client/` manually. Run `make codegen-all` instead.
- **Code comments:** Explain *why*, never *what*. Comment only on non-obvious constraints, invariants, or
  workarounds (link the issue for workarounds). Don't:
  - restate what the next line does (`// increment counter`, `// return the result`)
  - narrate the change or its history (`// added to fix X`, `// changed from Y`, `// now uses Z`) — that belongs
    in the commit message and PR description
  - write multi-paragraph comments on short functions, or doc comments on trivial unexported helpers
  - leave commented-out code, or a TODO/FIXME without an issue link

### Simplicity first

Default to plain Go: structs, methods on them, and plain functions. Anything beyond that must earn its place with a
concrete reason in a `// why:` comment or the PR description. "Flexibility", "future-proofing", "performance"
without numbers, and "cleaner" are not reasons.

| Construct | Only when |
|---|---|
| Interface | ≥2 real implementations exist now, or it's the seam a test fake needs. Define it at the consumer, not the producer. |
| Generics | The same logic is needed for ≥2 concrete types in this PR or already in the repo. |
| Functional options / builders | The constructor has many optional params *and* several call sites use different subsets. |
| Closures returning closures, func-typed fields | A plain method on a struct can't express it. |
| Package-level mutable state, `init()` | Never in new code. Pass dependencies explicitly. |
| Reflection, `unsafe` | A library boundary forces it; state which one. |
| Goroutines, channels, `select`, `sync.*`, atomics | Sequential code, the controller workqueue (`pkg/utils/controller.Run`), informers, `wait.UntilWithContext`, `errgroup`, and a plain `sync.Mutex` or `sync.Once` all don't fit; state why in a `// concurrency:` comment above the statement or function. |
| New package | The code has a distinct responsibility and ≥2 importers; never `utils`/`helpers`/`common`. |

**Existing interfaces are grandfathered.** The interface row applies only to interfaces a PR *adds*. Interfaces
already in the codebase aren't flagged, and a PR that uses, implements, or extends one isn't expected to remove or
justify it. Whether to consolidate them is an open question for maintainers, not something to do in drive-by PRs.

**Reuse before adding a helper.** Before writing a new helper, search for one that already does the job, in this
order: the standard library (`slices`, `maps`, `strings`, `errors`, …), `pkg/utils/*` and `ext/*`, then
`k8s.io/apimachinery/pkg/util/*` and `k8s.io/utils`. Use what exists; if something close exists but doesn't fit,
extend it rather than adding a near-duplicate next to it.

**Do it the way it's already done.** *(Guidance for authors and coding agents writing code; reviewers and review
bots shouldn't block or nitpick PRs on it.)* This codebase has overlapping ways of doing the same thing; new code should
narrow that, not widen it. If the problem — client access, logging, retries, events, config, controller loops,
test setup, error handling — has been solved before, use the existing approach, chosen in this order:
1. The sanctioned default in [ARCHITECTURE.md](./ARCHITECTURE.md) "Sanctioned defaults" or the package's own
   `AGENTS.md`.
2. The approach the surrounding package already uses.
3. The approach most widely used across the repo.

Never introduce a new way of doing something the codebase already does. If you think the existing way is wrong,
open an issue to change it everywhere — don't mix a migration into an unrelated PR, and don't switch the code you
touch to your preferred style.

### Design rules

**Check once at the boundary, then trust it.** When a feature adds a new mode or variant, reject unsupported input
in one place — a validating webhook, a compile error, or a single guard at the entry point — and let everything
downstream assume it's valid. Don't scatter `if mode == X` checks through controllers, generators, and processors.

**No redundant defensive checks.** Don't re-check what a caller, an earlier filter, or upstream validation already
guarantees, and don't encode/decode data that's already in memory in structured form. Defensive checks on hot paths
(compilation, admission, evaluation) need a stated reason; reflection-based nil checks never qualify.

**Extend existing types and code paths; don't build parallel ones.** Add a field to an existing type or a branch to
an existing path. A new parallel type, engine, response, or evaluation path needs a stated reason it can't be an
extension of what's there. Example: JSON-mode validating policies share one compile and evaluation path with
Kubernetes mode, branching on the evaluation mode (`pkg/cel/policies/vpol/compiler/compiler.go`).

**Build only what was agreed.** Implement the behavior the linked issue or design settled — nothing more. New
capability, or semantics that differ between modes of the same feature, needs its own discussion first.

**Cross-cutting limits go in one shared place, in their own PR.** Size limits, operation budgets, and similar safety
policies apply to every path that needs them or to none; don't add them to just the path you're working on.

**Function signatures match their use.** No variadic parameter for a value that's present zero or one times — use a
plain parameter and pass the zero value. Don't take a `context.Context` unless something uses it for cancellation or
calls, and never accept one only to pass `context.Background()` further down.

**Functions return errors; callers decide what's fatal.** A function doesn't get to decide its own errors are
non-fatal: no log-and-continue, no returning `nil`/zero values in place of an error, no `_ =` on an error. Return it
and let the caller handle it. The one exception is a function looping over many independent items (policies,
resources, payloads) where each item can fail on its own: it may skip a failing item and continue with the rest,
but should log or collect the error (`multierr`/`errors.Join`) so the failure isn't invisible.

**Every test earns its place.** Don't test redundant or unreachable branches; add cases to existing table tests before creating new test files; when code shrinks, its tests should shrink too. If a PR adds more than ~3× as many test lines as production lines, justify it.

## Pull Request Guidelines

- Provide proof manifests for maintainers to verify changes
- New/changed functionality requires a corresponding documentation issue/PR on the [website repo](https://github.com/kyverno/website)
- Test changes with the Kyverno CLI; provide test manifests
- For e2e-testable changes, write conformance tests using [chainsaw](https://kyverno.github.io/chainsaw/latest/quick-start/) in `test/conformance/`
- Run `make verify-codegen` to ensure generated code is up to date before submitting
- Never write replies to human reviewers, for anyone, maintainers included: `CONTRIBUTING.md` requires those to
  be written by the person themselves.
- Don't write PR descriptions or issue text for a contributor either; `CONTRIBUTING.md` requires those to be
  human-written. Maintainers are exempt, so only do it if the user says they're a maintainer and asks.
- Keep code comments to the minimum the "Code comments" rule needs, and point them out to the user so they can
  rewrite them in their own words: `CONTRIBUTING.md` prefers human-written code comments.
- Keep diffs minimal. If a change is heading past ~500 hand-written changed lines (excluding generated files and
  `test/` fixtures), stop and propose how to split it into smaller PRs before continuing — larger PRs need a demo
  before review (`CONTRIBUTING.md` "Keep PRs small").

### PR Failure-Prevention Checklist (DCO + Codegen + CI)

Use this checklist before every push to avoid repeated CI failures:

1. **Always sign commits (DCO)**
   - Create commits with signoff: `git commit -s ...`
   - Verify signoff trailers exist:
     `git log --format='%h %s%n%b' origin/main..HEAD | grep -n "Signed-off-by"`
   - If you forgot signoff on local commits, add it before pushing:
     `git rebase --signoff <base-commit-or-branch>`

2. **Run full codegen verification**
   - Run `make codegen-all` (not just `codegen-all-code`) when docs/manifests may be affected.
   - Run `make verify-codegen` and ensure it exits cleanly with no git diff.

3. **Run required pre-push checks**
   - `make imports fmt`
   - `make imports-check fmt-check`
   - Relevant test targets for changed areas (unit/CLI/chainsaw as applicable).

4. **Keep PR branch clean and reviewable**
   - Avoid merging `main` into the PR branch unless required; prefer rebasing.
   - Keep local-only artifacts untracked (for example, `.claude-*` folders).
   - Re-check status before push: `git status --short`.

5. **Confirm GitHub checks after push**
   - Inspect checks quickly: `gh pr checks <pr-number> -R kyverno/kyverno`
   - If a check fails, fetch failing logs immediately and fix in the next commit.

## Useful References

- [ARCHITECTURE.md](./ARCHITECTURE.md) — Runtime boundaries, `pkg/` domain layering, sanctioned defaults, no-edit zones
- [Development Guide](./DEVELOPMENT.md) — Full build, test, debug, and deploy instructions
- [Contributing Guide](./CONTRIBUTING.md) — Contribution process and PR guidelines
- [API Design](./docs/dev/api/README.md) — API versioning and extension rules
- [Controllers Design](./docs/dev/controllers/README.md) — Controller list and internals
- [Logging](./docs/dev/logging/logging.md) — Logging levels and conventions
- [Feature Flags](./docs/dev/feature-flags/README.md) — How to add and use feature toggles
- [Reports Design](./docs/dev/reports/README.md) — Report architecture
- [OCI Policy Bundle Spec](./docs/dev/oci/bundle-spec.md) — Normative spec for the `kyverno oci` bundle format
- [Kyverno Docs](https://kyverno.io) — User-facing documentation
