# AGENTS.md — pkg/tls

This package issues and renews Kyverno's self-signed CA and serving certificates (`renewer.go`, `keypair.go`), reads
the root CA from its Secret (`reader.go`), and builds the TLS configuration that Kyverno's HTTPS servers share
(`server.go`). Import it as `kyvernotls`, so it doesn't collide with `crypto/tls`.

## Server TLS configuration

- Every HTTPS server gets its `tls.Config` from `NewServerConfig`: the admission webhook (`pkg/webhooks/server.go`),
  the cleanup controller (`cmd/cleanup-controller/server.go`) and the HTTPS metrics endpoint
  (`cmd/internal/metrics.go`). Don't build a `tls.Config` inline in a new server. Call `NewServerConfig`, so all
  servers keep the same settings.
- `NewServerConfig` requires TLS 1.3. In TLS 1.3, Go negotiates the hybrid post-quantum `X25519MLKEM768` key
  exchange by default. TLS 1.2 key exchange is classical, so lowering `MinVersion` reopens the record-now,
  decrypt-later risk that #19050 tracks.
- Don't add a `CipherSuites` list. Go ignores it for TLS 1.3 and doesn't allow TLS 1.3 suites to be configured, so the
  list only does anything if TLS 1.2 is allowed again.
- `server_test.go` performs real handshakes. It checks that a TLS 1.2 client is rejected and that TLS 1.3 negotiates
  `X25519MLKEM768`. Keep both cases when you change the config.
- The metrics server serves plain HTTP when no TLS Secret is configured. It sets `TLSConfig` only on the HTTPS path.

## Certificate renewal

- `RenewCA` returns early while any CA certificate in the Secret is still valid. A new `--tlsKeyAlgorithm` value has no
  effect on an existing CA until that CA expires.
- When the CA is regenerated, `generateCA` reuses the private key already in the Secret. If that key's algorithm
  differs from the requested one, `generateCA` returns an error instead of creating a new key. Changing the default
  key algorithm (#19042) therefore needs a migration path for existing CAs. Without one, CA renewal fails on upgraded
  clusters when the old CA expires. Test any change here starting from an existing CA Secret, not an empty one.
- `KeyAlgorithms` maps the empty string to RSA. The default is also the string `"RSA"` in the `--tlsKeyAlgorithm`
  flags (`cmd/kyverno/main.go`, `cmd/cleanup-controller/main.go`) and `tlsKeyAlgorithm` in
  `charts/kyverno/values.yaml`. Change all of them together.
- Renewal refuses to touch Secrets that don't carry Kyverno's managed-by label (`isSecretManagedByKyverno`). Those
  certificates are user-supplied (for example from cert-manager), and Kyverno must not overwrite them.
- `ReadRootCASecret` reads `tls.crt` and falls back to the legacy `rootCA.crt` key. Keep the fallback for older
  installs.
