# AGENTS.md — pkg/controllers/metrics/policyexception

- Callback-only controller: no `Run`, no queue. `NewController` registers a scrape-time OTel callback over the `policies.kyverno.io/v1beta1` PolicyException lister.
<!-- coderabbit-ai-generated:v1 -->

<!-- coderabbit-ai-generated-section:v1:208af630a15f1d1a4446785671697c7f45453aeec5946cbbd05b90cba306d99d -->

- Call `NewController` before the first `internal.StartInformersAndWaitForCacheSync` that starts `kyvernoInformer` in `cmd/kyverno/main.go`; `.Lister()` is what registers the informer with the factory.

<!-- /coderabbit-ai-generated:v1 -->
- Gated in `main.go` on `internal.PolicyExceptionEnabled()` and `!internal.MetricsExportDisabled()`; not leader-elected, so every replica reports identical series (take `max`, not `sum`).
- `NewController` discovers the PolicyException API first and registers nothing if it is absent: an informer for a missing CRD never syncs and would hang the unbounded startup cache sync.
- Dedupe `policyRefs` per exception: duplicate attribute sets in one callback are undefined in the SDK.
- Labels are object identifiers only; never add match conditions, images, or expression text.
- Namespace filtering goes through the injected `checkNamespace` predicate (`Config().CheckNamespace`), so tests don't need the global manager.
- Metric contract: [docs/dev/metrics/policy-exceptions.md](../../../../docs/dev/metrics/policy-exceptions.md).
- The discovery result is sticky: a transient discovery error or a discovery timeout (`discoveryTimeout`, 10s; it cancels the request through `ServerResourcesForGroupVersionWithContext`) or a CRD installed later disables the metric until the pod restarts.
