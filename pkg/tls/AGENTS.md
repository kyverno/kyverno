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
  the new CA (`WebhookCAPublished`). It keeps the current certificate for as long as it is valid, and replaces it
  once expired, published or not. A CA published after the last reconcile before expiry is picked up on the next one.
- The metrics renewer uses `WithoutKeyMigration`: every replica runs it on the same secrets, so replicas with
  different settings would undo each other. Its CA keeps the stored key until the secrets are deleted.
- If the serving certificate or its CA is too close to expiry to wait, it is renewed under the existing CA key first
  and the new key is added on a later run.
