# AGENTS.md — pkg/controllers/metrics/policyinfo

- Callback-only controller: no `Run`, no queue. `NewController` registers a scrape-time OTel callback over the `policies.kyverno.io/v1beta1` policy informers it is given.
- Call `NewController` before the first `StartInformersAndWaitForCacheSync`; calling `.Informer()` is what registers the informer with the factory.
- Used by two binaries: `cmd/kyverno` passes the validating, image validating, mutating and generating kinds, `cmd/cleanup-controller` passes the deleting kinds. Don't move a kind without checking the chart's ClusterRoles: an informer without `list`/`watch` permission never syncs and hangs startup.
- Gated in both `main.go` files on `!internal.MetricsExportDisabled()`; not leader-elected, so every replica reports identical series (take `max`, not `sum`).
- `NewController` discovers the API first and skips the resources that are not served, for the same reason: an informer for a missing CRD never syncs. The result is sticky until the pod restarts.
- An unset `status.conditionStatus.ready` emits no `kyverno_policy_ready` series. Don't report it as 0: the deleting controller never sets it, so every `DeletingPolicy` would look broken.
- While `--enableNamespacedPolicies` is off the factory's namespaced informers are empty, so those policies have no series.
- Metric contract: [docs/dev/metrics/policies.md](../../../../docs/dev/metrics/policies.md).
