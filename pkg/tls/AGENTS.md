# AGENTS.md — pkg/tls

Creates and renews the self-signed CA and serving certificates (`renewer.go`). `pkg/controllers/certmanager` calls
`RenewCA` and then `RenewTLS`, and skips the latter if the former fails.

## CA rotation invariants

Webhook configurations receive the CA bundle asynchronously, so the serving certificate must always verify against
the bundle they already hold.

- A due CA renewal reuses the CA private key, even if a different algorithm is requested, so the new CA also
  verifies certificates signed under the old one. Expiring CA certificates are dropped from the bundle, except the one
  behind a retained `previousCA.key`, which stays until it expires as the serving certificate may still use it.
- A new key is added only by `migrateCAKey`, next to the old CA, only when Kyverno manages both secrets, and only
  while the serving certificate stays verifiable for at least three renewal intervals.
- `RenewTLS` keeps serving a certificate signed under a previous CA key until the newest CA is one renewal interval
  old and, for webhooks, every webhook configuration calling the server has it (`WebhookCAPublished`).
- `migrateCAKey` retains the replaced key in the CA secret (`previousCA.key`). While the newest CA is not ready,
  `RenewTLS` issues under that key whenever the serving certificate is due, missing or no longer verifies. If the retained CA expires before the new one is ready, `RenewTLS` signs with the new CA and logs a warning.
  `RenewCA` drops expired CAs while the key is retained, and the key once its CA is gone.
- The metrics renewer uses `WithoutKeyMigration`: every replica runs it on the same secrets, so replicas with
  different settings would undo each other. Its CA keeps the stored key until the secrets are deleted.
- If the serving certificate or its CA is too close to expiry to wait, it is renewed under the existing CA key first
  and the new key is added on a later run.
