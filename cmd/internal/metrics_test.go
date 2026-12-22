package internal

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrometheusTLSConfig_ExcludesAES128CipherSuites(t *testing.T) {
	t.Parallel()
	tlsProvider := func() ([]byte, []byte, error) { return []byte("cert"), []byte("key"), nil }

	withoutSecret := prometheusTLSConfig("", tlsProvider)
	require.NotNil(t, withoutSecret)
	assert.Nil(t, withoutSecret.GetCertificate)
	assert.ElementsMatch(t, []uint16{
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
		tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
	}, withoutSecret.CipherSuites)

	withSecret := prometheusTLSConfig("kyverno-metrics-tls", tlsProvider)
	require.NotNil(t, withSecret)
	assert.NotNil(t, withSecret.GetCertificate)
	assert.Equal(t, []uint16{
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
		tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
	}, withSecret.CipherSuites)
}
