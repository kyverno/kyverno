# JSON mutation

**Status:** implementation proposal; not released.

This proposal is maintained in this repository while the KDP process is being
replaced.

## Scope

Extend `MutatingPolicy` JSON evaluation to match the existing `ValidatingPolicy`
model. Inputs and outputs are JSON objects represented by
`unstructured.Unstructured`; they do not need Kubernetes metadata, a kind, or
an API version. Nested arrays and mixed JSON values are supported, but
array/scalar/null roots and root-type transitions are out of scope.

```yaml
apiVersion: policies.kyverno.io/v1
kind: MutatingPolicy
metadata:
  name: default-region
spec:
  evaluation:
    mode: JSON
  mutations:
  - patchType: JSONPatch
    jsonPatch:
      expression: >
        [JSONPatch{op: "add", path: "/region", value: "us-west-2"}]
```

```shell
kyverno apply policy.yaml --json input.json
kyverno apply policy.yaml --json input.json --output-dir patched/
kyverno test test/cli/test-mutating-policy/json-document-mutation
```

## Existing paths, not a second engine

- The existing mutation compiler dispatches between JSON and Kubernetes
  compilation based on `spec.evaluation.mode`, as the validation compiler does.
- The existing provider compiles policies once and can be reused across inputs.
- The existing mutation engine handles `EngineRequest.JsonPayload` directly,
  without constructing admission attributes for CLI JSON input.
- Results use the existing `EngineResponse` and `MutatingPolicyResponse`.
  Per-policy patched resources retain independent snapshots.
- CLI apply/test use the existing payload loader, processor, mutation output,
  result comparison, and exception reporting. JSON mutations run before JSON
  validation; image-validation and deletion evaluate the resulting object.
- Output follows normal mutation output conventions (YAML on stdout or in
  output files). Directory output uses `<policy-name>-mutated.yaml` for JSON
  payloads without resource names. Multiple inputs append documents as in the
  existing mutation output path. There is no batch-wide output transaction.

## In-cluster behavior

JSON-mode MutatingPolicies follow the same lifecycle as JSON-mode
ValidatingPolicies: you can store them in a cluster, but the in-cluster Kyverno
controllers don't evaluate them. Only the CLI evaluates JSON-mode policies.

When you create or update a JSON-mode policy, the Kyverno policy validation
webhook still validates it, with the existing requirements, including
`matchConstraints` with resource rules. The CLI's JSON path doesn't require
these constraints. Kubernetes-only mutation features that the JSON compiler
doesn't support produce validation errors rather than being silently
reinterpreted.

The in-cluster controllers evaluate only Kubernetes-mode policies (an omitted
mode means `Kubernetes`). For a JSON-mode policy, they don't:

- compile it into the admission, background, or reports policy caches,
- register resource webhook rules for it,
- generate a native admission policy from it,
- create mutate-existing requests for it, or
- write its status.

If you switch a stored policy to JSON mode, the controllers remove it from
their caches and webhook configurations, and delete any native admission
policy that Kyverno generated from it.

## Expression and patch contract

`object` is the current JSON object. Variables are lazy and are refreshed after
each mutation. Match conditions run once per policy. Policies run in provider
order; each sees the preceding policy's successful output.

JSON mode supports `JSONPatch` mutations; `ApplyConfiguration` remains outside
the scope of this feature. JSON Patch expressions return a list of
`JSONPatch{op, path, from, value}` values and can use `jsonpatch.escapeKey()`.
The RFC 6902 operations add/remove/replace/copy/move/test and RFC 6901 escaped
pointers are supported. A failed `test` rolls back that policy and reports a
skip; invalid operations report errors. Non-object mutation outputs are errors.

Integer literals within int64 remain exact through loading, evaluation and
output, including values above 2^53. Fractional JSON numbers use the existing
double representation. Patch `test` comparisons normalize CEL doubles through
their shortest round-trip decimal representation and compare numeric values
exactly, so `0.1` matches `0.1` without conflating adjacent large integers.

Full PolicyExceptions use existing exception result reporting. Scoped
exceptions expose their allowed values/images to expressions. Audit
annotations are attached to successful rule results.

CEL programs use the shared Kyverno environment, cost limits, request-wide
budget and cancellation checks. JSON Patch application is bounded to 1 MiB
documents and estimated intermediate growth, as well as 1,024 operations per
patch expression.

## Tests and follow-up

Focused engine tests cover compilation through the normal provider, sequential
mutations, independent snapshots, numeric fidelity, failed-test rollback, root
restrictions, cancellation and budget/size limits. CLI fixtures cover mutation
before validation, path-based result selection, exceptions, skips and errors.
Existing Kubernetes mutation tests exercise the unchanged evaluation branch.

Arbitrary-root JSON transformations, transactional batch publication and
additional expression libraries can be proposed separately.
