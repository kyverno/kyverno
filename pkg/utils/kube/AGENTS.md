# AGENTS.md — pkg/utils/kube

Small Kubernetes helpers shared across binaries. Most files here are unremarkable; `secret.go` and
`secret_client.go` are not, because they sit on an authorization boundary. Read this before changing
either of them.

## Live GET fallback is centralized in `multiLister`; `ScopeSecretLister` enforces namespace confinement

The registry-credential lister built in `cmd/internal/registry.go` is a `multiLister`
(`cmd/internal/lister.go`): one informer per configured namespace (`config.KyvernoNamespace()`
and any namespaces named in `--imagePullSecrets`), and `directSecretNamespaceLister` for
namespaces not covered by an informer (e.g. a Pod's own namespace where `imagePullSecrets` live,
or a namespaced `ImageValidatingPolicy`'s own namespace). `directSecretNamespaceLister` implements
`GetWithContext(context.Context, string)` with a `ctx.Err()` check and a bounded 5s timeout, and
keeps `List` as a no-op so it does not list tenant secrets.

**RBAC note:** Kyverno's default Helm chart only grants a namespaced `Role` for `secrets` in
Kyverno's release namespace — it does not hold cluster-wide `secrets` read access. Any lookup
against an unconfigured namespace issues a bounded live API `GET` that returns `403 Forbidden`
unless the cluster operator explicitly grants `get` on `secrets` for that namespace.

`ScopeSecretLister` (`secret_client.go`) sits on the authorization boundary for namespaced
`ImageValidatingPolicy` credential lookups. Its invariants:

- **The scope is enforced, not advisory.** `scopedSecretNamespaceLister` returns a `Forbidden`
  error for any namespace other than the policy's own, including Kyverno's installation namespace.
  `Forbidden` must stay authoritative — never fall back to the cached lister or to another
  namespace when a scoped read fails.
- **No duplicate live GET in `scopedSecretLister`.** Live API `GET`s happen solely in
  `directSecretNamespaceLister` (`cmd/internal/lister.go`). `scopedSecretNamespaceLister.GetWithContext`
  enforces the namespace boundary, checks `ctx.Err()`, and delegates to the underlying namespace
  lister's `GetWithContext(ctx, name)` when implemented (or `Get(name)` otherwise).
- **Empty namespace leaves the lister untouched.** Cluster-scoped `ImageValidatingPolicy` and
  operator-configured global credentials pass an empty namespace and receive the lister unchanged.
  A `nil` lister stays `nil`, since `NewSecretsKeychain` already rejects a nil lister when the
  policy names any reference.
- **Scoping is idempotent.** Re-scoping a `scopedSecretLister` for the same namespace returns the
  existing scope (or rebinds its context in `ScopeSecretListerWithContext`) instead of double-wrapping.

## `ScopeSecretReferences` is validation, not normalization

`ScopeSecretReferences` (`secret.go`) rejects a reference to any namespace other than the policy's,
rather than silently rewriting it — the error names the reference, its namespace and the policy
namespace, and the caller wraps it in a `field.Forbidden` that supplies the field path. It also
rejects an empty policy namespace outright, so it can never be called in a way that degrades into
"match anything". `ParseSecretReference` defaults a bare name to the namespace the caller supplies,
which is why the caller must pass the *policy* namespace and not `config.KyvernoNamespace()` on
namespaced paths.

Callers must run these checks before compilation and again before runtime dynamic-attestor
verification, without mutating the cached policy object — compiled policies are immutable and shared
across admission requests.

## Pick the credential default namespace with `CredentialNamespace`, not from the policy

`CredentialNamespace(lister, fallback)` reads the namespace back off a confined lister and returns
`fallback` only when the lister is not confined, which is exactly the cluster-scoped and
global-credential case. Deriving it from the lister keeps the two from drifting: at the three call
sites the same `lister` value is passed to both `CredentialNamespace` and the keychain, so the
namespace used to resolve a bare name is by construction the namespace the lookup is allowed to read.
(The signature does not enforce that — don't pass one lister to the helper and a different one to the
keychain.)

This is what covers `pkg/image/verifiers/ivpol/cosign/opts.go`, where `sourceRemoteOpts` resolves
`signaturePullSecrets` with no policy in scope at all and previously hardcoded
`config.KyvernoNamespace()`. On the namespaced path `ScopePolicy` has already canonicalized every
reference to `namespace/name`, so this is defence in depth rather than the thing correctness rests
on — which is the point: a future path that reaches the keychain without canonicalizing first must
not silently read the installation namespace again.
