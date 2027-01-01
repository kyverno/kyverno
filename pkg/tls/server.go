package tls

import stdtls "crypto/tls"

// CertificateProvider returns the PEM-encoded serving certificate and key.
// It is called on every handshake so certificate renewals are picked up
// without restarting the server.
type CertificateProvider func() ([]byte, []byte, error)

// NewServerConfig returns the shared TLS configuration for Kyverno's HTTPS
// servers (admission webhook, cleanup controller and metrics).
//
// TLS 1.3 is required. TLS 1.2 only offers classical key exchange, so
// recorded traffic could be decrypted later by a quantum computer. With
// TLS 1.3, Go prefers the hybrid X25519MLKEM768 key exchange when the peer
// supports it, but a client that only offers X25519 can still negotiate
// classical X25519, so the TLS 1.3 minimum is not by itself a guarantee of
// post-quantum key exchange. CurvePreferences is deliberately not pinned to
// X25519MLKEM768, as that would also reject TLS 1.3 clients that do not
// offer ML-KEM.
//
// A nil provider returns a config without a certificate, for callers that
// only serve plain HTTP unless a TLS secret is configured.
func NewServerConfig(provider CertificateProvider) *stdtls.Config {
	config := &stdtls.Config{
		MinVersion: stdtls.VersionTLS13,
	}
	if provider != nil {
		config.GetCertificate = func(*stdtls.ClientHelloInfo) (*stdtls.Certificate, error) {
			certPem, keyPem, err := provider()
			if err != nil {
				return nil, err
			}
			pair, err := stdtls.X509KeyPair(certPem, keyPem)
			if err != nil {
				return nil, err
			}
			return &pair, nil
		}
	}
	return config
}
