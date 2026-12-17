# AGENTS.md — test/integration/framework/imagetest

Shared in-process OCI 1.1 registry and ephemeral virtual Sigstore helpers for offline image verification tests.

## Package constraints

- **No `//go:build integration` tag.** Unit tests under `pkg/image/verifiers/ivpol/cosign` run without
  `-tags=integration` and import this package directly alongside `test/integration/ivpol`. Adding an
  `integration` build tag here will break `make test-unit`.
- **No `github.com/kyverno/kyverno/...` imports.** Keep this a leaf package depending only on Go stdlib and
  external OCI/Sigstore/test libraries. Importing any Kyverno `pkg/` package creates an import cycle with
  `pkg/image/verifiers/ivpol/cosign` tests.
- **Lives under `test/integration/framework/`.** `check-framework.yaml` skips `framework` when discovering
  `test/integration/*/` envtest packages, so this package is not misclassified as an envtest suite, while
  changes to it still trigger `check-framework-registry.yaml`.

## Hermetic trust contract

- `NewRegistry` serves an in-process OCI 1.1 registry (`WithReferrersSupport(true)`) on loopback HTTP and
  registers `t.Cleanup(srv.Close)`. `BlobGets` counts `GET .../blobs/sha256:` requests so tests can assert
  bounded registry reads.
- `NewVirtualSigstore` wraps `sigstore-go/pkg/testing/ca.NewVirtualSigstore()` (in-memory Fulcio CA + RFC 3161
  TSA). `TrustedRootJSON` and `ComposeTrustedRootJSON` intentionally omit Rekor and CTLog entries so callers
  verify offline with `insecureIgnoreTlog: true` and `insecureIgnoreSCT: true` without TUF egress.
- `SignKeylessBundle` and `SignKeylessAttestationBundle` produce Sigstore v0.3 bundles (DSSE envelope + Fulcio leaf
  cert + RFC 3161 timestamp; the latter accepts a custom in-toto v1 predicate payload) and `SignLegacyKeyless`
  attaches a legacy `.sig` tag signature.
- `NewFulcioCA` is a Fulcio-style CA whose `IssueLeaf` emits both Fulcio issuer extensions (raw `.1.1` and DER
  `.1.8`) plus any extra certificate extensions (for example Fulcio v2 ones built with `DERStringExtension`);
  pair it with `SignKeylessBundleWithLeaf`, `SignLegacyKeylessWithLeaf`, `SignLegacyKeylessAttestationWithLeaf`
  and `TrustedRootJSONFrom` to verify against a custom leaf certificate.
- `SignLegacyKeylessAttestationWithLeaf` attaches a legacy `.att` DSSE attestation carrying a Rekor bundle signed
  by the instance's log, because the ivpol verifier's legacy attestation path requires a verified tlog entry
  (`insecureIgnoreTlog` does not relax it). Pass `vs.RekorLogs()` to `TrustedRootJSONFrom` for it; the wrapper
  normalizes the upstream log ID so it survives the trusted-root JSON round trip.
- Every helper accepting `*testing.T` must call `t.Helper()`.
