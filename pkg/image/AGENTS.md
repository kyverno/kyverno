# AGENTS.md — pkg/image

<!-- coderabbit-ai-generated:v1 -->

<!-- coderabbit-ai-generated-section:v1:8a7a166a5e905a4d838994043d9196277cfa14ed718383d8e3af9d95dd935a30 -->

Image signature/attestation verification (cosign + notary). `pkg/cosign` and `pkg/notary` **no longer exist** — if
you find a reference to them (in old docs, comments, or CODEOWNERS), it's stale; the real path is
`pkg/image/verifiers/ivpol/{cosign,notary}`. The legacy `ClusterPolicy` (`cpol`) verifier under
`pkg/image/verifiers/cpol` was deleted in #17710 PR 4 along with the rest of the legacy engine.
`ImageValidatingPolicy` and `ValidatingPolicy` both use the remaining Cosign and Notary verifiers under
`pkg/image/verifiers/ivpol/`. `ValidatingPolicy` calls them through standalone mode in `pkg/cel/libs/imageverify`.
No package doc comments exist in this tree except `pkg/sigstoretuf` (see below).

<!-- /coderabbit-ai-generated:v1 -->

## `pkg/sigstoretuf` is a hand-rolled mutex working around a real upstream data race

Its package doc explains why: the upstream `sigstore/pkg/tuf` singleton's metadata-refresh mutates internal maps
without holding its own initialization lock, while read paths do hold it — a genuine
`fatal error: concurrent map writes` (https://github.com/kyverno/kyverno/issues/15983). `pkg/sigstoretuf` adds its
own mutex around every touch point (`Initialize`, `TrustedRoot`, `RekorPublicKeys`, `CTLogPublicKeys`,
`FulcioRoots`), shared by the ivpol verifier plus CLI/controller bootstrap. **`WithLock`'s callback must never
call another `sigstoretuf` exported function inside it** — the mutex is not re-entrant; ivpol's
`initTUFAndFetch` documents this explicitly and calls `tuf`/`cosign` functions directly inside the closure instead.

## Verification fails closed, deliberately; TUF is skipped in exactly two cases

If TUF initialization or trusted-root fetch fails, verification errors out — there is no "skip verification and
allow" fallback anywhere in this path. Rekor/CTLog pubkey and Fulcio-root fetch failures fall back only to
already-fetched trusted-root data, never to skipping verification; if that also fails, the whole verification
errors. TUF is not contacted in two cases, both declared by the policy author rather than error-handling fallbacks.
The first is `skipSigstoreInfra`: a key/certificate attestor with `CTLog.InsecureIgnoreTlog` skips all Sigstore
infrastructure and ignores any inline `trustedRoot`. The second is an ivpol attestor with an inline
`trustedRoot.value`: that root replaces the TUF-distributed one (and any `tuf` block) and becomes `TrustedMaterial`,
so verification still runs and fails closed against it, and a malformed root, or a keyless attestor that requires a
tlog or SCT the root does not carry, is a configuration error. Keep this fail-closed property if you touch this
code; it's a deliberate security posture, not an oversight.

## Keyless `additionalExtensions`: cosign enforces Fulcio v1, the verifier enforces Fulcio v2

`ivpol/cosign/extensions.go` owns the key table. `canonicalAdditionalExtensions` collapses OID and friendly-name
spellings, rejects unknown keys, both issuer OIDs (`.1.1`, `.1.8` — use `identities`), conflicting values and
empty Fulcio v2 values. The five Fulcio v1 `githubWorkflow*` keys map onto cosign `CheckOpts.CertGithubWorkflow*`
and cosign checks them during verification. cosign has no option for the Fulcio v2 keys (`.1.9`–`.1.22`,
`sourceRepositoryURI`, `runnerEnvironment`, …), so `buildCheckOptsWithBundleDetection` returns them as
`requiredExtensions` and `filterByExtensions` subsets the verified signatures — on the legacy path from
`sig.Cert()`, on the bundle path from `VerificationResult.Signature.Certificate` — together with their bundles and
results, in lock step. A signature without a certificate never matches. Keep that filter *before* annotation
checks in `VerifyImageSignature` and before candidate construction in `VerifyAttestationSignature`: moving it later
would let a non-matching attestation's payload reach the candidate store. When no v2 key is requested
`requiredExtensions` is nil and none of this runs.

## Image-verify cache is TTL-keyed, not explicitly invalidated

<!-- coderabbit-ai-generated:v1 -->

<!-- coderabbit-ai-generated-section:v1:8a5cd0d9fb8868ab7f38bea8de1db600eea494a9eb63867e6e9ecc36e0043837 -->

`pkg/image/verification/cache` uses Ristretto with a shared `MaxCost` budget for successful and negative entries
(default `DefaultMaxSize` = 10 MiB, tunable via `--imageVerifyCacheMaxSize`). Successful entries have a default TTL
of 1h. `generateKey` builds their key from the attestation definition, resolved attestor material, and canonical
image digest. The policy UID, resourceVersion, and rule name are excluded. `canonicalizeAttestor` clears attestor
names and CEL expressions from the material hashes, so policies with the same verification inputs can share
successful entries even when they name or resolve their attestors differently.

Negative entries use a separate TTL set by `--imageVerifyNegativeCacheTTL`. The default `0` disables them;
negative durations are rejected. `negativeKey` adds a `neg` prefix, credential scope, and attestor names to the
base key. The credential scope is empty when no policy credentials are configured. Otherwise it combines the policy
namespace and a hash of the credential configuration. Both entry types require a digest-pinned reference and
bypass caching when any attestor uses KMS key material. `canonicalDigestRef` strips any tag from a digest-pinned
reference before keying.

Negative entries store the successful attestor count and failure diagnostics for a signature or attestation check.
On a hit, the CEL verification functions reuse that count and replay the diagnostics without rerunning the check.
If any diagnostic is classified as transient (for example, a network failure, a registry rate limit, or a TUF
metadata fetch failure), the result is not stored as a negative entry.

A successful entry without payloads costs `1`; an entry carrying attestation payloads is charged roughly their byte
size. A negative entry costs `1` plus the byte lengths of its diagnostic attestor names and error messages. Ristretto
adds its own per-entry overhead. `NumCounters` is sized from an expected ~1 KiB entry because Ristretto allocates
its counters up front. Ristretto can drop a queued write, so `Set` and `SetNegative` report whether the entry was
actually retained.

<!-- /coderabbit-ai-generated:v1 -->
<!-- coderabbit-ai-generated:v1 -->

<!-- coderabbit-ai-generated-section:v1:c7d956d6fbda85ad3cc0bf66345440d6ae7ce0bb1b62be41782f74ce877e9bee -->

The admission controller shares its verification cache between `ImageValidatingPolicy` and `ValidatingPolicy`.
The CLI (`kubectl-kyverno apply`/`test`) and one IVPOL dry-run path use a disabled cache for IVPOL. The CLI
compiles VPOL without a verification cache. Background report scans also compile VPOL without a verification
cache: `GetValidatingPolicyProvider` passes the Secret lister and a `nil` cache to `WithImageVerification`.
The reports controller still caches compiled policy providers separately.

<!-- /coderabbit-ai-generated:v1 -->

## Recent test worth reading before touching cert-chain validation

`ivpol/cosign/cert_limit_test.go` tests the CVE-2026-32280 mitigation (a max-intermediate-certs limit) by building
oversized certificate chains and asserting rejection — read it before changing certificate-chain handling in the
ivpol cosign verifier.
