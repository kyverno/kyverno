# AGENTS.md — pkg/utils/report

Report construction, copying, metadata, result manipulation, and Kubernetes client CRUD helpers operating on `reportsv1.ReportInterface`.

## Supported `ReportInterface` concrete types

- **Permanent reports (4 types):** `*openreports.ReportAdapter`, `*openreports.ClusterReportAdapter`, `*openreports.WgpolicyReportAdapter`, `*openreports.WgpolicyClusterReportAdapter`. Handled by `CreatePermanentReport`, `UpdateReport`, `DeleteReport`, and `DeepCopy`.
- **Ephemeral reports (2 types):** `*reportsv1.EphemeralReport`, `*reportsv1.ClusterEphemeralReport`. Handled by `CreateEphemeralReport`, `UpdateReport`, `DeleteReport`, and `DeepCopy`.
- **Unknown types & untyped `nil`:** Untyped `nil` `ReportInterface` values and concrete types unsupported by that helper (even if typed-nil) hit `default` and return `errors.New("unknow type")` in CRUD helpers (or `nil` in `DeepCopy`).

## Typed-nil handling and CRUD return contracts (`copy.go`, `create_permanent.go`, `create_ephemeral.go`, `update.go`, `delete.go`)

- **Typed-nil & nil inner-report guards:** For each helper's supported concrete types, passing a typed-nil pointer (for example from `openreports.NewWGPolAdapter(nil)`) or an adapter whose wrapped report pointer (`Report`, `ClusterReport`, `PolicyReport`, `ClusterPolicyReport`) is `nil` returns `errNilReport` from `CreatePermanentReport`, `CreateEphemeralReport`, `UpdateReport`, and `DeleteReport`, and returns untyped `nil` from `DeepCopy`.
- **Error and nil-API-result invariant:** When the underlying client returns an error or returns `(nil, nil)` (`errNilAPIResult`), `CreatePermanentReport`, `CreateEphemeralReport`, and `UpdateReport` return an untyped `nil` `ReportInterface` and a non-nil `error` — never a non-nil adapter wrapping a `nil` report pointer.
- **Successful CRUD invariant:** When `CreatePermanentReport`, `CreateEphemeralReport`, or `UpdateReport` returns `err == nil`, the returned `ReportInterface` and its underlying report are guaranteed non-nil. Aggregation callers (`pkg/controllers/report/aggregate/controller.go`) rely on this contract to access `r.GetUID()` without an extra nil check after `if err != nil`.
