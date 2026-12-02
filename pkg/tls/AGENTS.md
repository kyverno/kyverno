# AGENTS.md — pkg/tls

Creates and renews the self-signed CA and serving certificates (`renewer.go`). `pkg/controllers/certmanager` calls
`RenewCA` and then `RenewTLS`, and skips the latter if the former fails.

## CA rotation invariants

- A CA renewal normally reuses the CA private key, so the new CA also verifies certificates signed under the old one.
  The old CA certificate is dropped from the bundle at renewal.
- When the requested key algorithm differs from the CA key, a new key is generated. The old CA must then stay in the
  bundle until it really expires, because only it verifies the current serving certificate.
- For such a change, the CA becomes due at least three renewal intervals before it expires, and the serving
  certificate is re-signed two intervals before it stops verifying. The gap lets the new bundle reach the webhook
  configurations before the API server sees a certificate signed by the new CA.
- A serving certificate that becomes due before the CA does gets a key of the requested algorithm, signed by the old
  CA key. This is a valid chain.
