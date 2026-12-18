# Image verification in ValidatingPolicy

This document describes how `ValidatingPolicy` (VPOL) expressions verify
signatures and attestations on any OCI artifact, and how that support shares its
implementation with `ImageValidatingPolicy` (IVPOL).

## Background

IVPOL verifies the images that a resource references in its pod spec fields. It
can't verify an artifact whose reference is somewhere else, for example:

- A build artifact that a CI/CD gate custom resource references.
- An AI model or dataset that an inference or training resource references.
- A non-image artifact in a registry, such as an SBOM or a configuration bundle.

VPOL registers the same image verification CEL functions, so you can verify any
OCI reference that an expression can read.

## CEL functions

| Function | Returns |
|---|---|
| `verifyImageSignatures(ref, attestors)` | The number of attestors that verified the artifact signature. |
| `verifyAttestationSignatures(ref, attestationType, attestors)` | The number of attestors that verified the attestation. |
| `getImageData(ref)` | The artifact metadata. |
| `extractPayload(ref, attestationType)` | The decoded attestation payload. |

The functions behave as they do in IVPOL, with these differences:

- They accept any OCI reference. VPOL has no `matchImageReferences` filter.
- `attestationType` is the attestation type, not the name of an entry in
  `spec.attestations`:
  - For Cosign attestors, it's the in-toto predicate type, such as
    `https://slsa.dev/provenance/v1`.
  - For Notary attestors, it's the OCI referrer artifact type, such as
    `application/vnd.cyclonedx+json`.
  - One call can't mix Cosign and Notary attestors.
- `extractPayload` reads the kind of attestation that `verifyAttestationSignatures`
  verified for the same reference earlier in the evaluation. Without an earlier
  verification, it reads an in-toto attestation.
- Exception expressions can't call the functions.

## Design

VPOL reuses `pkg/cel/libs/imageverify` rather than a copy of it:

- `imageverify.NewStandaloneFuncs` builds the functions without an
  `ImageValidatingPolicy`. It sets inline mode, where the attestation argument is
  the type.
- The VPOL compiler builds one `IvFuncs` per policy. On every evaluation,
  `Policy.bindImageVerification` binds a request-scoped runtime to the activation
  with `imageverify.NewRuntimeForPolicy`, as the IVPOL evaluator does. As a result:
  - Registry calls use the request context, so they stop when the admission
    request times out or is cancelled.
  - Verdicts go to the verification cache shared with IVPOL, including negative
    verdicts for deterministic failures.
  - Verified attestations stay with one evaluation.
- The image context is created only when a function first fetches an image
  (`imageverify.NewLazyImageContext`), so policies that don't verify images pay
  nothing.
- The VPOL environment already registers `libs.Exception` with `ext.NativeTypes`,
  so it registers `imageverify.RuntimeType` in that same call and declares the
  runtime variable and functions right after it, with `imageverify.RuntimeVariable`
  and `imageverify.Functions`. Declaring them after the other libraries leaves the
  runtime type unresolvable.

### Compiler option

```go
func WithImageVerification(secrets corev1listers.SecretLister, cache imageverifycache.Client) Option
```

- `secrets` provides pull secrets and verification keys. A namespaced policy
  reads secrets only in its own namespace, and its attestors can't reference
  secrets in another namespace.
- Registry pulls try the global registry credentials built from Kyverno's
  flags, such as `--imagePullSecrets` and the cloud credential helpers, and then,
  in Kubernetes evaluation mode, the `imagePullSecrets` in the admitted object's
  pod spec, read in the object's namespace. A cluster administrator configures the
  global credentials, and a policy can't name them. A namespaced IVPOL without
  `spec.credentials` behaves the same way. As a result,
  a namespaced policy can pull, and so verify, any artifact that Kyverno's own
  registry credentials can read, including private artifacts outside its
  namespace's reach. Per-policy registry credentials aren't supported in VPOL yet.
- `cache` stores verdicts across evaluations.

Without the option, registry access uses only the global registry options, and
every evaluation verifies again. The admission controller passes both. Background
scans in the reports controller pass the secret lister and no cache, as they do
for IVPOL:

```go
compiler := vpolcompiler.NewCompilerWithTrace(
    enableDecisionTraces,
    vpolcompiler.WithImageVerification(setup.RegistrySecretLister, setup.ImageVerifyCacheClient),
)
```

## Examples

### Require SLSA provenance on a gated artifact

```yaml
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: require-slsa-provenance
spec:
  matchConstraints:
    resourceRules:
    - apiGroups: ["ci.example.com"]
      apiVersions: ["v1"]
      resources: ["pipelinegates"]
      operations: ["CREATE", "UPDATE"]
  validations:
  - expression: >-
      verifyAttestationSignatures(
        object.spec.ociRef,
        "https://slsa.dev/provenance/v1",
        [{"cosign": {"keyless": {"identities": [{
          "issuer": "https://token.actions.githubusercontent.com",
          "subject": "https://github.com/example/repo/.github/workflows/release.yaml@refs/heads/main"
        }]}}}]
      ) > 0
    message: SLSA provenance from the release workflow is required
```

CEL requires the values of a map literal to share a type. To add a `name` to an
attestor, wrap the values in `dyn()`, for example
`{"name": dyn("github"), "cosign": dyn({...})}`.

### Read the verified payload

```yaml
spec:
  variables:
  - name: payload
    expression: >-
      verifyAttestationSignatures(object.spec.ociRef, "https://slsa.dev/provenance/v1",
        [{"cosign": {"keyless": {"identities": [{"issuer": "https://token.actions.githubusercontent.com", "subjectRegExp": "^https://github.com/example-org/.+/.github/workflows/release.yaml@refs/tags/v.+$"}]}}}]) > 0
        ? extractPayload(object.spec.ociRef, "https://slsa.dev/provenance/v1")
        : null
  validations:
  - expression: variables.payload != null
    message: verified SLSA provenance from an example-org release workflow is required
```

Pin keyless identities to the workflows you trust. A `subjectRegExp` of `.*`
accepts a signature from any GitHub Actions workflow, including one in a
repository that anyone can create.

## Inline attestor conversion

Inline attestors use the same JSON field names as the IVPOL `attestors` field,
such as `kms`, `ctlog`, `tuf`, and `tsaCerts`. cel-go converts a map to a Go
struct by upper-camel-casing each key and ignores `json` tags, so it can't reach
fields such as `KMS` or `CTLog`. `convertAttestors` in
`pkg/cel/libs/imageverify/attestors.go` decodes the JSON form of a map list
instead, and rejects unknown keys. Native attestor values from IVPOL convert
directly.

## Not yet supported

- Verification results don't appear in policy reports or decision traces the way
  IVPOL records them.
- Verification failure details aren't appended to validation messages.
- Artifacts whose config isn't a JSON image config fail to load. The fix belongs
  in `imagedataloader` in `github.com/kyverno/sdk`.
- Model signatures in the OpenSSF model signing format aren't verified natively.

## Testing

- `pkg/cel/libs/imageverify/attestors_test.go` covers inline attestor fields
  whose Go names differ from their JSON names, and unknown keys.
- `pkg/cel/libs/imageverify/standalone_test.go` covers inline attestation
  resolution, namespace scoping, and cache hits against a local registry.
- `pkg/cel/policies/vpol/engine/engine_test.go` (`TestVPOL_*`) covers the compiler
  and engine path, the shared cache, and request cancellation.
- `pkg/cel/policies/vpol/compiler/image_verification_test.go` covers secret lister
  scoping.
- Chainsaw tests in `test/conformance/chainsaw/validating-policies/image-verification`
  and `test/conformance/chainsaw/namespaced-validating-policies/image-verification`
  cover admission with a signed and an unsigned artifact, and secret confinement.
