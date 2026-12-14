## Description

This test makes sure the target identity is immutable for mutate-existing rules. A mutate-existing patch may change the contents of the target it was loaded for, but it must not change the target's `apiVersion`, `kind`, `namespace` or `name`, and the background controller must never write to a different object than the one the rule selected.

A namespaced `Policy` in namespace A has two mutate-existing rules triggered by the same `trigger` ConfigMap. Namespace A holds the ConfigMaps `target` and `target-ok`, and namespace B holds a ConfigMap that is also named `target`.

- `rewrite-target-identity` patches `target` in A. The patch moves it to namespace B, drops `metadata.uid` and `metadata.resourceVersion`, and rewrites `data.key`.
- `patch-target-data` applies an ordinary data patch to `target-ok` in A.

## Expected Behavior

When the `trigger` ConfigMap is created in namespace A:

- The rejection is recorded on the `UpdateRequest` status with the message `mutate existing target identity changed`. The test waits for this first, so the assertions below cannot pass before the rule has been processed.
- `target-ok` in A is patched, so a rejected rule does not stop other rules of the same policy.
- `target` in A keeps `data.key: original-a`, and `target` in B keeps `data.key: original-b`. Neither ever takes the rewritten value.

The test fails if the `UpdateRequest` never reports the rejection, if `target-ok` is not patched, or if any `target` ConfigMap is modified.
