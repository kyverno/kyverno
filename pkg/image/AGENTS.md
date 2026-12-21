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

`pkg/image/verification/cache` (ristretto-backed, 1h default TTL, `DefaultMaxSize` = 10 MiB as the default `MaxCost`
byte budget, tunable via `--imageVerifyCacheMaxSize`): the cache key is built in `generateKey` from the attestation
definition, the attestor material, and the image reference. The policy UID, policy resourceVersion, and rule name
are not part of the key. Entries record what was verified, so policies that trust the same attestor material share
entries.

Before keying, the image reference is canonicalized to its digest form (tag component stripped) by `canonicalDigestRef`.
Each attestor is hashed with its `name` and its CEL `expression` fields cleared (`canonicalizeAttestor`), so a
dynamically resolved attestor keys strictly on its resolved cryptographic material. This allows policies that resolve
identical trust materials via differing CEL expressions (or static configuration) to share cache entries. Only
digest-pinned references and attestors without KMS key material are cached.

Entries cost against that budget by size: presence-only entries cost `1`, entries carrying attestation payload bytes
cost roughly their real size, and ristretto adds its own per-item cost (about 56 bytes) to both, so the number of
entries that fit varies with payload size. `NumCounters` is sized from an expected ~1 KiB entry, not from the byte
budget, because ristretto allocates its counters up front. ristretto can drop a write after `SetWithTTL` returned true,
so `SetWithPayload` reports whether the entry is actually in the cache afterwards.
The CLI
(`kubectl-kyverno apply`/`test`) and one IVPOL dry-run path explicitly use a disabled (no-op) cache — don't assume
CLI-observed caching behavior matches the admission-controller's long-lived cache.

## Recent test worth reading before touching cert-chain validation

`ivpol/cosign/cert_limit_test.go` tests the CVE-2026-32280 mitigation (a max-intermediate-certs limit) by building
oversized certificate chains and asserting rejection — read it before changing certificate-chain handling in the
ivpol cosign verifier.
