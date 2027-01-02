# Policy inventory metrics

Kyverno exports an inventory of the installed `policies.kyverno.io` policies and their readiness. Both metrics are computed from the informer cache at scrape time, so a deleted policy disappears from the first scrape after the informer observes the delete.

## Metrics

| Metric | Type | Value | Labels |
|---|---|---|---|
| `kyverno_policy_info` | Gauge | `1` | `policy_kind`, `policy_namespace`, `policy_name`, `policy_validation_mode`, `policy_background_mode` |
| `kyverno_policy_ready` | Gauge | `1` if ready, `0` if not | `policy_kind`, `policy_namespace`, `policy_name` |

- `kyverno_policy_info` has one series for each policy.
- `kyverno_policy_ready` reports `status.conditionStatus.ready`. It has no series for a policy where that field is unset, because the readiness is then unknown.
- `policy_namespace` is empty for cluster-scoped policies.
- `policy_validation_mode` is `Deny` or `Audit`, as in the policy result metrics. Only the validating and image validating kinds set it.
- `policy_background_mode` is `true` or `false`. The generating and deleting kinds don't set it.

## Which controller reports which kind

| Controller | Kinds |
|---|---|
| Admission controller | `ValidatingPolicy`, `ImageValidatingPolicy`, `MutatingPolicy`, `GeneratingPolicy`, and their namespaced variants |
| Cleanup controller | `DeletingPolicy`, `NamespacedDeletingPolicy` |

## Behavior

- Every replica reports the same series. Use `max`, not `sum`, when you aggregate across instances.
- Deleting policies normally have no `kyverno_policy_ready` series, because the deleting controller doesn't set readiness.
- While namespaced policies are disabled (`--enableNamespacedPolicies=false`), Kyverno doesn't watch them, so they have no series.
- Kyverno skips policies in namespaces that `metricsConfig.namespaces` excludes. Cluster-scoped policies are always reported.
- The metrics are registered only when metrics export is enabled.
- The metrics are exported by default. You can change them with `metricsExposure` in the Helm chart.

## Example queries

Policies that are not ready:

```promql
max by (policy_kind, policy_namespace, policy_name) (kyverno_policy_ready) == 0
```

Policies that never got a status. In an alert, add a `for:` duration so that new policies don't trigger it:

```promql
max by (policy_kind, policy_namespace, policy_name) (kyverno_policy_info{policy_kind!~".*DeletingPolicy"})
  unless on (policy_kind, policy_namespace, policy_name)
kyverno_policy_ready
```

Number of installed policies by kind:

```promql
count by (policy_kind) (max by (policy_kind, policy_namespace, policy_name) (kyverno_policy_info))
```

## Limitations

Each controller checks once at startup which `policies.kyverno.io/v1beta1` resources the cluster serves, and reports only those. If a resource is missing, discovery fails, or discovery takes longer than 10 seconds, the affected metrics stay disabled until you restart the pod. Check the controller log for the discovery message.
