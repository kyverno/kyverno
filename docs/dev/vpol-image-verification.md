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

### Pass a reference without a scheme

The functions take an image reference such as `registry.example/model:v1`, not a
URI. They reject a reference that contains `://` with an error such as
`image reference "oci://registry.example/model:v1" must not contain a scheme`.
Without this check, the parser reads the scheme as the registry host.

KServe `storageUri` values use the `oci://`, `oci+native://`, and `oci+fetch://`
schemes, so remove whichever scheme is present instead of a fixed-length prefix:

```yaml
spec:
  variables:
  - name: uri
    expression: object.spec.predictor.model.storageUri
  - name: isOCI
    expression: variables.uri.matches("^oci(\\+[a-z]+)?://")
  - name: ref
    expression: variables.uri.substring(variables.uri.indexOf("://") + 3)
```

### Verify a digest, not a tag

A ValidatingPolicy doesn't change the resource, so a tag in the reference stays
in place. The consumer resolves the tag again when it pulls, and a background
scan resolves it again later, so both can read a different artifact than the one
admission verified. To close that gap, either require a digest:

```yaml
  validations:
  - expression: >-
      !variables.isOCI ||
      (isImage(variables.ref) && parseImageReference(variables.ref).containsDigest())
    message: OCI model references must be pinned to a digest
```

Or pair the ValidatingPolicy with a MutatingPolicy that replaces the tag with
its digest. The ValidatingPolicy then verifies the digest the mutation wrote:

```yaml
apiVersion: policies.kyverno.io/v1
kind: MutatingPolicy
metadata:
  name: pin-model-digest
spec:
  matchConstraints:
    resourceRules:
    - apiGroups: ["serving.kserve.io"]
      apiVersions: ["v1beta1"]
      resources: ["inferenceservices"]
      operations: ["CREATE", "UPDATE"]
  matchConditions:
  - name: tagged-oci-model
    expression: >-
      object.spec.predictor.model.storageUri.matches("^oci(\\+[a-z]+)?://") &&
      !object.spec.predictor.model.storageUri.contains("@")
  variables:
  - name: uri
    expression: object.spec.predictor.model.storageUri
  - name: scheme
    expression: variables.uri.substring(0, variables.uri.indexOf("://") + 3)
  - name: ref
    expression: variables.uri.substring(variables.uri.indexOf("://") + 3)
  mutations:
  - patchType: JSONPatch
    jsonPatch:
      expression: >-
        [JSONPatch{
          op: "replace",
          path: "/spec/predictor/model/storageUri",
          value: variables.scheme + image.GetMetadata(variables.ref).resolvedImage
        }]
```

Mutating webhooks run before validating webhooks, so the ValidatingPolicy reads
the pinned reference.

## Inline attestor conversion

Inline attestors use the same JSON field names as the IVPOL `attestors` field,
such as `kms`, `ctlog`, `tuf`, and `tsaCerts`. cel-go converts a map to a Go
struct by upper-camel-casing each key and ignores `json` tags, so it can't reach
fields such as `KMS` or `CTLog`. `convertAttestors` in
`pkg/cel/libs/imageverify/attestors.go` decodes the JSON form of a map list
instead, and rejects unknown keys. Native attestor values from IVPOL convert
directly.

Because a ValidatingPolicy computes its attestors in CEL, a field can be empty
for some requests. For signatures in the legacy Cosign format, Cosign reads an
empty issuer, subject, identity list, or key as no constraint. To keep a policy
that looks strict from accepting any signer, `validateInlineAttestors` in
`pkg/cel/libs/imageverify/attestors_validate.go` rejects an inline attestor
unless it meets these rules:

- It sets exactly one of `cosign` or `notary`.
- A `cosign` attestor sets exactly one of `key`, `keyless`, or `certificate`.
- A `key` sets exactly one of `data` or `kms`, and the value isn't blank.
- A `keyless` attestor sets one or more identities, and each identity sets
  exactly one of `issuer` or `issuerRegExp`, and exactly one of `subject` or
  `subjectRegExp`. An empty identity field counts as unset, but a
  non-empty field can't be only whitespace, even when its exact or regex
  counterpart is valid. Cosign checks a regex instead of the exact value when both
  are set, so setting both would drop the exact constraint. To accept every
  subject, set `subjectRegExp: ".*"` explicitly. If you compute an exact value,
  set only the exact field, so an empty result fails validation. Don't add the
  regex field as a fallback: an empty exact value counts as unset, so the
  regex alone applies.
- A `certificate` sets `cert.value`, and a `notary` attestor sets `certs.value`.
  Neither value is blank.
- No attestor sets an `expression` field or a keyless `subjectExpression`. Only ImageValidatingPolicy evaluates
  those fields, so compute the value in CEL instead.

One incomplete attestor makes the whole call return an error, even when another
attestor in the list would verify the artifact. If a signer is optional, leave
it out of the list when its values are missing instead of passing it with empty
fields.

IVPOL attestors aren't affected.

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
