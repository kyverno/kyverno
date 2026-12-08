# `pkg/metrics`

Guidelines for OpenTelemetry instruments in `pkg/metrics`:

- **Naming:** Prefix all Kyverno instruments with `kyverno_` in `snake_case` (e.g., `kyverno_image_validating_policy_execution_duration_seconds`, `kyverno_image_validating_policy_results`, `kyverno_image_verify_cache_requests`).
- **Initialization & Nil Safety:** Package-level `metricsConfig` may be `nil` (such as in unit tests or when metrics are disabled). Accessors (e.g., `GetImageValidatingMetrics()`) must guard `metricsConfig == nil` and return `nil`, and `Record*` methods must guard nil receivers and nil instruments before recording. Log instrument registration errors via the struct logger rather than panicking.
- **Concurrency & Cardinality:** Recording methods are called concurrently from admission/background/CEL paths; rely on OpenTelemetry `metric.Meter` instruments (which are concurrency-safe) and keep attribute sets bounded (use typed enum constants such as `ImageVerifyCacheResult` instead of unbounded strings).
