# AGENTS.md — pkg/image

Image signature/attestation verification (cosign + notary). `pkg/cosign` and `pkg/notary` **no longer exist** — if
you find a reference to them (in old docs, comments, or CODEOWNERS), it's stale; the real path is
`pkg/image/verifiers/ivpol/{cosign,notary}`. The legacy `ClusterPolicy` (`cpol`) verifier under
`pkg/image/verifiers/cpol` was deleted in #17710 PR 4 along with the rest of the legacy engine; `ivpol` (CEL
`ImageValidatingPolicy`) is the only verifier left. No package doc comments exist in this tree except
`pkg/sigstoretuf` (see below).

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

<!-- coderabbit-ai-generated-section:v1:4e691a5e396d03d4574af5c2a61e6481383d7f5b9925f8d91853c0b12d44c9a5 -->

`pkg/image/verification/cache` uses Ristretto with a shared `MaxCost` budget for successful and negative entries
(default `DefaultMaxSize` = 10 MiB, tunable via `--imageVerifyCacheMaxSize`). Successful entries have a default TTL
of 1h. `generateKey` builds their key from the attestation definition, resolved attestor material, and canonical
image digest. The policy UID, resourceVersion, and rule name are excluded. `canonicalizeAttestor` clears attestor
names and CEL expressions from the material hashes, so policies with the same verification inputs can share
successful entries even when they name or resolve their attestors differently.

Negative entries use a separate TTL set by `--imageVerifyNegativeCacheTTL`. The default `0` disables them;
negative durations are rejected. `negativeKey` adds a `neg` prefix, credential scope, and attestor names to the
base key. The credential scope is empty when no policy credentials are configured. Otherwise it combines the policy
namespace and a hash of the credential configuration. Both entry types use the resolved digest. The CEL
verification functions resolve tag references before looking up the cache, so a hit for an image by tag
still needs a registry lookup to resolve the tag. Both entry types bypass caching when any attestor uses
KMS key material. `canonicalDigestRef` strips any tag from a digest-pinned reference before keying.

Negative entries store the successful attestor count and failure diagnostics for a signature or attestation check.
On a hit, the CEL verification functions reuse that count and replay the diagnostics without rerunning the check.
A partial attestation result is never stored as a negative entry: the entry could not restore the payloads
from the successful attestors for `extractPayload()`. An index failure is eligible only when platform
fallback is enabled, so an index check with fallback off cannot mask valid platform evidence. If any
diagnostic is classified as transient (for example, a network failure, a registry rate limit, or a TUF
metadata fetch failure), the result is not stored as a negative entry.

A successful entry without payloads costs `1`; an entry carrying attestation payloads is charged roughly their byte
size. A negative entry costs `1` plus the byte lengths of its diagnostic attestor names and error messages. Ristretto
adds its own per-entry overhead. `NumCounters` is sized from an expected ~1 KiB entry because Ristretto allocates
its counters up front. Ristretto can drop a queued write, so `Set` and `SetNegative` report whether the entry was
actually retained.

<!-- /coderabbit-ai-generated:v1 -->
The CLI
(`kubectl-kyverno apply`/`test`) and one IVPOL dry-run path explicitly use a disabled (no-op) cache — don't assume
CLI-observed caching behavior matches the admission-controller's long-lived cache.

## Recent test worth reading before touching cert-chain validation

`ivpol/cosign/cert_limit_test.go` tests the CVE-2026-32280 mitigation (a max-intermediate-certs limit) by building
oversized certificate chains and asserting rejection — read it before changing certificate-chain handling in the
ivpol cosign verifier.
