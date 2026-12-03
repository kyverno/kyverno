# AGENTS.md — pkg/tls

Creates and renews the self-signed CA and serving certificates (`renewer.go`). `pkg/controllers/certmanager` calls
`RenewCA` and then `RenewTLS`, and skips the latter if the former fails.

## CA rotation invariants

Webhook configurations receive the CA bundle asynchronously, so the serving certificate must always verify against
the bundle they already hold.

- A due CA renewal reuses the CA private key, even if a different algorithm is requested, so the new CA also
  verifies certificates signed under the old one. The old CA certificate is dropped from the bundle.
- A new key is added only by `migrateCAKey`, next to the old CA, only when Kyverno manages both secrets, and only
  while the serving certificate stays verifiable for at least three renewal intervals.
- `RenewTLS` keeps serving a certificate signed under a previous CA key until the newest CA is one renewal interval
  old, even if the certificate is inside `renewBefore`. It then re-signs it.
- For webhooks, age is not enough: `RenewTLS` also waits until every webhook configuration calling the server has
  the new CA (`WebhookCAPublished`), unless the current certificate has less than one renewal interval left.
- `migrateCAKey` records the process start time on the CA secret, and a process started earlier never migrates again.
  Every metrics replica runs a renewer on the same secrets, so replicas with different settings must not take turns.
- If the serving certificate or its CA is too close to expiry to wait, it is renewed under the existing CA key first
  and the new key is added on a later run.
