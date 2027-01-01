# AGENTS.md — cmd/cli/kubectl-kyverno/policy

This package loads policy documents for the Kyverno CLI (`kyverno apply`, `kyverno test`, OCI bundles). `kubectlValidateLoader` splits each file into documents, validates every document with kubectl-validate, and hands the result to `processDocumentItem`, which converts it to a typed policy and appends it to the `LoaderResults` it returns.

## Schema sources

`loaderDelegate` builds one composite OpenAPI client, in this order:

1. `openapiclient.NewHardcodedBuiltins("1.32")`
2. `openapiclient.NewHardcodedBuiltins("1.35")`
3. `openapiclient.NewLocalCRDFiles(crds)` with the Kyverno CRDs from `data.Crds()`

The composite takes each schema from the first client that defines it. Keep 1.32 first. Putting 1.35 first would change which schema wins for every kind both versions define, and replacing 1.32 with 1.35 would drop ValidatingAdmissionPolicy v1beta1, which the 1.35 builtins no longer define. 1.35 is there to add what 1.32 lacks, such as MutatingAdmissionPolicy v1beta1.

A document whose kind has no schema in any of the three fails in `factory.Load` with "failed to retrieve validator". The loader records it in `NonFatalErrors`, skips it, and the file still loads, so a policy kind without a schema is silently not evaluated. When adding support for a new policy kind or API version, check that a schema for it exists in one of these clients, and add a loader test that the document is returned.

## MutatingAdmissionPolicy v1 and the v1beta1 schema (`loadMAPV1WithBetaSchema`)

No bundled schema defines MutatingAdmissionPolicy v1 or its binding yet. For those two GVKs only (`mapV1`, `mapBindingV1`), when the load error is a missing schema, `loadMAPV1WithBetaSchema` sets the document's apiVersion to v1beta1, loads it again through `factory.Load`, and sets apiVersion back to v1 on the result. The v1 and v1beta1 types have the same fields, so a v1 document gets the same schema validation as the same document written as v1beta1. The constraints:

- Only these two GVKs may use it. Do not widen the GVK check: for any other kind, a missing schema must stay a recorded, skipped document.
- Only a missing schema qualifies. If a schema exists and rejects the document, that error must stand.
- An error from the v1beta1 load is handled like any other load error: an unknown field becomes the pending error, and anything else is recorded in `NonFatalErrors` and the document skipped.

The schema checks types and unknown fields. It does not reject an unknown enum value such as `failurePolicy: Sometimes`, for v1beta1 or v1.

`TestLoad_MutatingAdmissionPolicyVersions`, `TestLoad_MutatingAdmissionPolicyV1UnknownField`, `TestLoad_MutatingAdmissionPolicyV1MatchesV1beta1` and `TestLoad_MutatingAdmissionPolicyV1SchemaValidation` cover this for the policy and the binding, and the CLI fixtures under `test/cli/test-mutating-admission-policy` with names ending in v1beta1 or v1 cover evaluation. Once the bundled kubectl-validate ships a MutatingAdmissionPolicy v1 schema, the fallback is no longer needed; re-run these tests when removing it.

## MutatingAdmissionPolicy versions

`LoaderResults.MAPs` and `MAPBindings` hold v1beta1 types. v1alpha1 and v1beta1 documents convert straight into them; v1 documents convert to the v1 types first, and `admissionpolicy.ConvertMutatingAdmissionPolicyToBeta` and `ConvertMutatingAdmissionPolicyBindingToBeta` turn them into v1beta1 before they are stored. That conversion turns nil lists into empty ones, so use `equality.Semantic.DeepEqual` to compare a v1 result with a v1beta1 one.

## Errors

- A legacy `kyverno.io` policy kind aborts the whole file with the migration hint from `pkgdeprecations.BuildKindError`, even when its schema validation also failed.
- The first schema error for an unknown field, or error from `processDocumentItem`, is kept as the file's pending error while the remaining documents are still scanned. The file fails with it unless a later legacy kind aborts first.
- Any other `factory.Load` error is recorded in `NonFatalErrors` and the document is skipped. `v1/List` documents are handled before this point. A MutatingAdmissionPolicy v1 document with no schema is first loaded against v1beta1 as described above, and an error from that load follows these same rules.

## Concurrency

`loaderDelegate` builds the loader once and every call to `Load` shares it. The kubectl-validate validator inside it caches schemas in a map without locking, so concurrent loads race. Tests in this package that call `Load` must not use `t.Parallel()` in any form.
