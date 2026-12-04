package tls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestServer(t *testing.T) (string, *x509.CertPool) {
	t.Helper()
	caKey, caCert, err := generateCA(nil, time.Hour, ECDSA)
	require.NoError(t, err)
	key, cert, err := generateTLS("", caCert, caKey, time.Hour, "localhost", []string{"localhost"}, ECDSA)
	require.NoError(t, err)
	keyPem, err := privateKeyToPem(key)
	require.NoError(t, err)
	certPem := certificateToPem(cert)

	listener, err := tls.Listen("tcp", "127.0.0.1:0", NewServerConfig(func() ([]byte, []byte, error) {
		return certPem, keyPem, nil
	}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.(*tls.Conn).Handshake()
			}()
		}
	}()

	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return listener.Addr().String(), pool
}

func TestNewServerConfig(t *testing.T) {
	t.Parallel()
	config := NewServerConfig(nil)
	assert.Equal(t, uint16(tls.VersionTLS13), config.MinVersion)
	assert.Empty(t, config.CipherSuites)
	assert.Nil(t, config.GetCertificate)
}

func TestNewServerConfig_ProviderError(t *testing.T) {
	t.Parallel()
	providerErr := errors.New("no certificate")
	config := NewServerConfig(func() ([]byte, []byte, error) { return nil, nil, providerErr })
	_, err := config.GetCertificate(&tls.ClientHelloInfo{})
	assert.ErrorIs(t, err, providerErr)
}

func TestNewServerConfig_Handshake(t *testing.T) {
	t.Parallel()
	addr, pool := newTestServer(t)
	tests := []struct {
		name       string
		maxVersion uint16
		wantErr    bool
	}{
		{name: "TLS 1.2 is rejected", maxVersion: tls.VersionTLS12, wantErr: true},
		{name: "TLS 1.3 is accepted", maxVersion: tls.VersionTLS13},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dialer := &net.Dialer{Timeout: 5 * time.Second}
			conn, err := tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{
				RootCAs:    pool,
				ServerName: "localhost",
				MinVersion: tls.VersionTLS12,
				MaxVersion: tt.maxVersion,
			})
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			defer conn.Close()
			state := conn.ConnectionState()
			assert.Equal(t, uint16(tls.VersionTLS13), state.Version)
			assert.Equal(t, tls.X25519MLKEM768, state.CurveID)
		})
	}
}
