package tls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	stdtls "crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testCertificateProvider(t *testing.T) CertificateProvider {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDer, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certPem := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPem := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer})
	return func() ([]byte, []byte, error) {
		return certPem, keyPem, nil
	}
}

func TestNewServerConfigRequiresTLS13(t *testing.T) {
	listener, err := stdtls.Listen("tcp", "127.0.0.1:0", NewServerConfig(testCertificateProvider(t)))
	require.NoError(t, err)
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if tlsConn, ok := conn.(*stdtls.Conn); ok {
					_ = tlsConn.Handshake()
				}
			}(conn)
		}
	}()

	t.Run("TLS 1.2 client is rejected", func(t *testing.T) {
		conn, err := stdtls.Dial("tcp", listener.Addr().String(), &stdtls.Config{
			InsecureSkipVerify: true, //nolint:gosec // test server with a self-signed certificate
			MinVersion:         stdtls.VersionTLS12,
			MaxVersion:         stdtls.VersionTLS12,
		})
		if err == nil {
			conn.Close()
		}
		require.Error(t, err)
	})

	t.Run("TLS 1.3 client connects", func(t *testing.T) {
		conn, err := stdtls.Dial("tcp", listener.Addr().String(), &stdtls.Config{
			InsecureSkipVerify: true, //nolint:gosec // test server with a self-signed certificate
			MinVersion:         stdtls.VersionTLS13,
		})
		require.NoError(t, err)
		defer conn.Close()
		assert.Equal(t, uint16(stdtls.VersionTLS13), conn.ConnectionState().Version)
	})
}

func TestNewServerConfigNilProvider(t *testing.T) {
	config := NewServerConfig(nil)
	assert.Equal(t, uint16(stdtls.VersionTLS13), config.MinVersion)
	assert.Nil(t, config.GetCertificate)
}

func TestNewServerConfigProviderError(t *testing.T) {
	providerErr := errors.New("no certificate yet")
	config := NewServerConfig(func() ([]byte, []byte, error) {
		return nil, nil, providerErr
	})
	require.NotNil(t, config.GetCertificate)
	_, err := config.GetCertificate(&stdtls.ClientHelloInfo{})
	assert.ErrorIs(t, err, providerErr)
}
