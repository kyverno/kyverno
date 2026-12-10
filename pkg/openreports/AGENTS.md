# AGENTS.md — pkg/openreports

Adapter layer unifying OpenReports (`openreports.io/v1alpha1`) and PolicyReport (`wgpolicyk8s.io/v1alpha2`) objects behind `ReportInterface` (`common.go`).

## Adapter types and initialization invariant (`openreports.go`, `wgpolicy.go`)

- **OpenReports adapters (`ReportAdapter`, `ClusterReportAdapter`):** Wrap `*openreportsv1alpha1.Report` / `*openreportsv1alpha1.ClusterReport` directly; `GetResults`, `SetResults`, and `SetSummary` read and mutate the embedded report pointer.
- **WG PolicyReport adapters (`WgpolicyReportAdapter`, `WgpolicyClusterReportAdapter`):** Hold both the embedded WG report pointer (`*PolicyReport` / `*ClusterPolicyReport`) and an eagerly synced `or` field (`*ReportAdapter` / `*ClusterReportAdapter`) built via `polr.ToOpenReports()`. Always construct them through `NewWGPolAdapter` / `NewWGCpolAdapter` rather than struct literals, because `GetResults()` delegates directly to `a.or.GetResults()`, and `SetResults` / `SetSummary` mutate the WG object and rebuild `a.or`.

## Nil constructor and typed-nil contract

- `NewWGPolAdapter(nil)` and `NewWGCpolAdapter(nil)` return `nil` without dereferencing `polr` inside `ToOpenReports()`.
- Because those constructors return concrete pointer types (`*WgpolicyReportAdapter`, `*WgpolicyClusterReportAdapter`), converting a `nil` return value directly into `ReportInterface` produces a typed-nil interface (`report != nil` even though the underlying pointer is `nil`). Callers and helpers in `pkg/utils/report` must guard both the concrete pointer (`v == nil`) and the wrapped report pointer before calling `GetNamespace()`, `GetName()`, `DeepCopy()`, or client methods.
