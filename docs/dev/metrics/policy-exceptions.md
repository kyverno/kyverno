# PolicyException metrics

The admission controller exports an inventory of `policies.kyverno.io` PolicyExceptions. Kyverno computes both metrics from the informer cache at scrape time, so a deleted exception disappears from the first scrape after the informer observes the delete.

## Metrics

| Metric | Type | Value | Labels |
|---|---|---|---|
| `kyverno_policy_exception_info` | Gauge | `1` | `exception_namespace`, `exception_name`, `policy_kind`, `policy_name` |
| `kyverno_policy_exception_expires_at` | Gauge | Expiry as Unix seconds | `exception_namespace`, `exception_name` |

- `kyverno_policy_exception_info` has one series for each exception and distinct entry in `spec.policyRefs`. An exception with no `policyRefs` emits one series with empty `policy_kind` and `policy_name`.
- `kyverno_policy_exception_expires_at` appears only for exceptions that set `spec.expiresAt`.
- `policy_kind` is the free-form `kind` value from the policy reference.

## Behavior

- Every admission controller replica reports the same series. Use `max`, not `sum`, when you aggregate across instances.
- The metrics describe which objects exist, not whether an exception applies. Applicability depends on the target policy's namespace and `--exceptionNamespace`, which a policy reference doesn't carry.
- Expired exceptions stay in `kyverno_policy_exception_info` until you delete them. Use `kyverno_policy_exception_expires_at` to detect expiry.
- Kyverno skips exceptions in namespaces that `metricsConfig.namespaces` excludes.
- Kyverno registers the metrics only when `--enablePolicyException` is on and metrics export is enabled. When the feature is off, no `kyverno_policy_exception_` series exist.
- The metrics are exported by default. You can change them with `metricsExposure` in the Helm chart.

## Example queries

Exceptions that expired:

```promql
max by (exception_namespace, exception_name) (kyverno_policy_exception_expires_at) < time()
```

Exceptions that expire within seven days:

```promql
max by (exception_namespace, exception_name) (kyverno_policy_exception_expires_at) - time() < 7 * 86400
```

Exceptions that cover a policy:

```promql
max by (exception_namespace, exception_name) (kyverno_policy_exception_info{policy_kind="ValidatingPolicy", policy_name="require-labels"})
```

## Limitations

The admission controller checks once at startup whether the cluster serves the `policies.kyverno.io` PolicyException API. If the API is missing, discovery fails, or discovery takes longer than 10 seconds, the metric stays disabled until you restart the pod. Check the admission controller log for the discovery message.
