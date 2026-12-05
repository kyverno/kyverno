package tls

import (
	"crypto/tls"
)

// NewServerConfig returns the TLS configuration shared by Kyverno's HTTPS servers.
//
// It requires TLS 1.3. In TLS 1.3, Go negotiates the hybrid post-quantum
// X25519MLKEM768 key exchange by default, while TLS 1.2 only offers classical
// key exchange. Go does not allow TLS 1.3 cipher suites to be configured, so the
// configuration sets no cipher suite list.
//
// provider returns the PEM encoded certificate and private key to serve.
func NewServerConfig(provider func() ([]byte, []byte, error)) *tls.Config {
	config := &tls.Config{
		MinVersion: tls.VersionTLS13,
	}
	if provider != nil {
		config.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			certPem, keyPem, err := provider()
			if err != nil {
				return nil, err
			}
			pair, err := tls.X509KeyPair(certPem, keyPem)
			if err != nil {
				return nil, err
			}
			return &pair, nil
		}
	}
	return config
}
