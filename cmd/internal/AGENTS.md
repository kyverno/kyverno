# AGENTS.md — cmd/internal

Shared bootstrap, flag registration, and client setup helpers composed by `kyverno`,
`kyverno-init`, `cleanup-controller`, `reports-controller`, and `background-controller`
(`cmd/cli` and `cmd/readiness-checker` do not import this package).

## Startup flags and validation

- `flag.go` (`initFlags`) registers package-level flag variables and `check.go` validates
  invariants before setup runs. Keep flag defaults and non-negative checks (such as
  `registryResponseHeaderTimeout >= 0`) aligned across `flag.go`, `check.go`, and the
  setup helpers.

## Registry transport invariants (`registry.go`)

- `setRegistryResponseHeaderTimeout` mutates the process-global
  `regcreds.DefaultTransport.ResponseHeaderTimeout`. It is guarded by
  `setRegistryResponseHeaderTimeoutOnce` (`*sync.Once`) so only the first startup call
  configures the transport before concurrent registry requests begin.
- Tests in `registry_test.go` that mutate `regcreds.DefaultTransport` or
  `setRegistryResponseHeaderTimeoutOnce` must **not** call `t.Parallel()` and must restore
  the previous values (and close idle connections) in `t.Cleanup`.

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
