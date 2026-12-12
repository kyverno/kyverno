package cosign

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"testing"
	"time"

	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/sigstore/cosign/v3/pkg/cosign"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inlineRootJSON returns a trusted root as JSON whose Fulcio CAs are cas, with
// no transparency or CT log.
func inlineRootJSON(t *testing.T, cas ...*x509.Certificate) string {
	t.Helper()
	var authorities []root.CertificateAuthority
	for _, ca := range cas {
		authorities = append(authorities, &root.FulcioCertificateAuthority{
			Root:                ca,
			ValidityPeriodStart: time.Now().Add(-2 * time.Hour),
			ValidityPeriodEnd:   time.Now().Add(24 * time.Hour),
		})
	}
	tr, err := root.NewTrustedRoot(root.TrustedRootMediaType01, authorities, nil, nil, nil)
	require.NoError(t, err)
	b, err := json.Marshal(tr)
	require.NoError(t, err)
	return string(b)
}

func certPEM(certs ...*x509.Certificate) string {
	var out []byte
	for _, c := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	return string(out)
}

type testCA struct {
	cert *x509.Certificate
	key  *rsa.PrivateKey
}

func newTestCA(t *testing.T) testCA {
	cert, key := generateRootCA(t)
	return testCA{cert: cert, key: key}
}

func (c testCA) leaf(t *testing.T) *x509.Certificate {
	cert, _ := generateLeafCert(t, c.cert, c.key)
	return cert
}

func fastPathCertAttestor(cert, certChain, trustedRoot string) *v1beta1.Cosign {
	att := &v1beta1.Cosign{
		Certificate: &v1beta1.Certificate{},
		CTLog:       &v1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true},
		TrustedRoot: &v1beta1.StringOrExpression{Value: trustedRoot},
	}
	if cert != "" {
		att.Certificate.Certificate = &v1beta1.StringOrExpression{Value: cert}
	}
	if certChain != "" {
		att.Certificate.CertificateChain = &v1beta1.StringOrExpression{Value: certChain}
	}
	return att
}

// TestCheckOptions_CertChainEnforcedWithInlineTrustedRoot pins that a
// certChain-only certificate attestor keeps enforcing certChain on the fast
// path when an inline trustedRoot is also set. cosign ignores RootCerts once
// TrustedMaterial is set, so without the constraint any certificate chaining
// to the inline root would be accepted.
func TestCheckOptions_CertChainEnforcedWithInlineTrustedRoot(t *testing.T) {
	inlineOnly, both, chainOnly := newTestCA(t), newTestCA(t), newTestCA(t)
	trustedRoot := inlineRootJSON(t, inlineOnly.cert, both.cert)
	certChain := certPEM(both.cert, chainOnly.cert)

	baseROpts, baseNOpts := baseOpts()
	opts, err := checkOptions(context.TODO(), fastPathCertAttestor("", certChain, trustedRoot), baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	require.NotNil(t, opts.TrustedMaterial)

	tests := []struct {
		name    string
		leaf    *x509.Certificate
		wantErr bool
	}{
		{name: "chains to inline root and certChain", leaf: both.leaf(t)},
		{name: "chains only to inline root", leaf: inlineOnly.leaf(t), wantErr: true},
		{name: "chains only to certChain", leaf: chainOnly.leaf(t), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := cosign.ValidateAndUnpackCert(tt.leaf, opts)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestCheckOptions_CertAndCertChainWithInlineTrustedRoot covers a certificate
// attestor that supplies the leaf too: the leaf is validated when the options
// are built, and must chain to both the inline root and certChain.
func TestCheckOptions_CertAndCertChainWithInlineTrustedRoot(t *testing.T) {
	inlineOnly, both := newTestCA(t), newTestCA(t)
	trustedRoot := inlineRootJSON(t, inlineOnly.cert, both.cert)
	baseROpts, baseNOpts := baseOpts()

	opts, err := checkOptions(context.TODO(), fastPathCertAttestor(certPEM(both.leaf(t)), certPEM(both.cert), trustedRoot), baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.NotNil(t, opts.SigVerifier)

	_, err = checkOptions(context.TODO(), fastPathCertAttestor(certPEM(inlineOnly.leaf(t)), certPEM(both.cert), trustedRoot), baseROpts, baseNOpts, nil)
	assert.Error(t, err, "a leaf that chains only to the inline root must not satisfy certChain")
}

// TestCheckOptions_EmptyCertificateAttestorRejected pins that a certificate
// attestor with neither certificate nor certChain is rejected instead of
// falling back to root-only verification against the inline trustedRoot.
func TestCheckOptions_EmptyCertificateAttestorRejected(t *testing.T) {
	ca := newTestCA(t)
	baseROpts, baseNOpts := baseOpts()
	_, err := checkOptions(context.TODO(), fastPathCertAttestor("", "", inlineRootJSON(t, ca.cert)), baseROpts, baseNOpts, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "certificate attestor requires a certificate or certChain")
}
