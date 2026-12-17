# AGENTS.md — cmd/internal

Shared startup and wiring helpers for all Kyverno controller binaries (`kyverno`,
`background-controller`, `cleanup-controller`, `reports-controller`).

## `multiLister` (`lister.go`) and `setupRegistryClient` (`registry.go`)

- **Configured namespaces stay cache-only:** `setupRegistryClient` builds a `multiLister` with
  per-namespace Secret informers for `config.KyvernoNamespace()` and every namespace referenced by
  `--imagePullSecrets`. Lookups in those namespaces read exclusively from the informer cache and
  never fall back to live API calls.
- **Unconfigured namespaces use bounded live `GET`:** `multiLister.Secrets(ns)` returns a
  `directSecretNamespaceLister` for any namespace without an informer (or with a `nil` map entry).
  It checks `name == ""` and `ctx.Err()`, attaches a 5s `secretGetTimeout` deadline via
  `GetWithContext`, and keeps `List` as a no-op.
- **RBAC:** Kyverno's default chart grants `secrets` access only in Kyverno's release namespace;
  unconfigured-namespace `GET`s return `403 Forbidden` unless operators grant `get` on `secrets`.
  See `pkg/utils/kube/AGENTS.md` for `ScopeSecretLister` confinement invariants.
