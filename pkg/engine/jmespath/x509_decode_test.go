package jmespath

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

func pemCertificate(t *testing.T, key crypto.Signer) string {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "kyverno-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	assert.NilError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func pemCertificateRequest(t *testing.T, key crypto.Signer) string {
	t.Helper()
	template := &x509.CertificateRequest{Subject: pkix.Name{CommonName: "kyverno-test"}}
	der, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	assert.NilError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func x509DecodePublicKey(t *testing.T, input string) map[string]any {
	t.Helper()
	jp, err := jmespathInterface.Query("x509_decode(@)")
	assert.NilError(t, err)
	result, err := jp.Search(input)
	assert.NilError(t, err)
	decoded, ok := result.(map[string]any)
	assert.Assert(t, ok)
	publicKey, ok := decoded["PublicKey"].(map[string]any)
	assert.Assert(t, ok, "PublicKey is %T", decoded["PublicKey"])
	return publicKey
}

// assertECDSAPublicKey rebuilds the key from the decoded fields and compares it
// with the original, so the test doesn't share the decoding logic.
func assertECDSAPublicKey(t *testing.T, decoded map[string]any, key *ecdsa.PrivateKey) {
	t.Helper()
	assert.Equal(t, decoded["Curve"], key.Params().Name)
	x, ok := new(big.Int).SetString(decoded["X"].(string), 10)
	assert.Assert(t, ok)
	y, ok := new(big.Int).SetString(decoded["Y"].(string), 10)
	assert.Assert(t, ok)
	size := (key.Params().BitSize + 7) / 8
	point := make([]byte, 1+2*size)
	point[0] = 4
	x.FillBytes(point[1 : 1+size])
	y.FillBytes(point[1+size:])
	rebuilt, err := ecdsa.ParseUncompressedPublicKey(key.Curve, point)
	assert.NilError(t, err)
	assert.Assert(t, rebuilt.Equal(key.Public()))
}

func Test_x509Decode_ECDSA(t *testing.T) {
	t.Parallel()
	for _, curve := range []elliptic.Curve{elliptic.P256(), elliptic.P384(), elliptic.P521()} {
		t.Run(curve.Params().Name, func(t *testing.T) {
			t.Parallel()
			key, err := ecdsa.GenerateKey(curve, rand.Reader)
			assert.NilError(t, err)
			assertECDSAPublicKey(t, x509DecodePublicKey(t, pemCertificate(t, key)), key)
			assertECDSAPublicKey(t, x509DecodePublicKey(t, pemCertificateRequest(t, key)), key)
		})
	}
}

func Test_x509Decode_Ed25519(t *testing.T) {
	t.Parallel()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	assert.NilError(t, err)
	for name, input := range map[string]string{
		"certificate":         pemCertificate(t, private),
		"certificate request": pemCertificateRequest(t, private),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			decoded := x509DecodePublicKey(t, input)
			assert.DeepEqual(t, decoded, map[string]any{"Key": base64.StdEncoding.EncodeToString(public)})
		})
	}
}

func Test_decodePublicKey_Unsupported(t *testing.T) {
	t.Parallel()
	_, err := decodePublicKey(x509.DSA, nil, nil)
	assert.ErrorContains(t, err, "unsupported public key algorithm DSA")
}
