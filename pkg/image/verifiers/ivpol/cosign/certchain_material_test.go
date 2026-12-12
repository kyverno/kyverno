package cosign

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
	var authorities []*root.FulcioCertificateAuthority
	for _, ca := range cas {
		authorities = append(authorities, &root.FulcioCertificateAuthority{Root: ca})
	}
	return inlineRootJSONFromCAs(t, false, authorities...)
}

// inlineRootJSONFromCAs returns a trusted root as JSON with the given Fulcio
// CAs, valid from two hours ago, and with a transparency and CT log only when
// withLogs is set.
func inlineRootJSONFromCAs(t *testing.T, withLogs bool, cas ...*root.FulcioCertificateAuthority) string {
	t.Helper()
	var authorities []root.CertificateAuthority
	for _, ca := range cas {
		ca.ValidityPeriodStart = time.Now().Add(-2 * time.Hour)
		ca.ValidityPeriodEnd = time.Now().Add(24 * time.Hour)
		authorities = append(authorities, ca)
	}
	var tlogs, ctlogs map[string]*root.TransparencyLog
	if withLogs {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		tlog := &root.TransparencyLog{
			BaseURL:             "https://rekor.example.com",
			ID:                  []byte("test-log-id"),
			ValidityPeriodStart: time.Now().Add(-2 * time.Hour),
			ValidityPeriodEnd:   time.Now().Add(24 * time.Hour),
			HashFunc:            crypto.SHA256,
			PublicKey:           &key.PublicKey,
			SignatureHashFunc:   crypto.SHA256,
		}
		tlogs = map[string]*root.TransparencyLog{"rekor": tlog}
		ctlogs = map[string]*root.TransparencyLog{"ctlog": tlog}
	}
	tr, err := root.NewTrustedRoot(root.TrustedRootMediaType01, authorities, ctlogs, nil, tlogs)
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

// TestCheckOptions_CertChainPathIsChecked pins that certChain is checked as a
// path to its own root, not as a set of trust anchors: a leaf issued by an
// intermediate listed in certChain is accepted only if that intermediate
// chains to the root listed next to it. A certChain holding only the root
// still works when the intermediate comes from the trusted root.
func TestCheckOptions_CertChainPathIsChecked(t *testing.T) {
	rootX := newTestCA(t)
	interCert, interKey := generateIntermediateCA(t, rootX.cert, rootX.key)
	leaf, _ := generateLeafCert(t, interCert, interKey)
	unrelated := newTestCA(t)
	trustedRoot := inlineRootJSONFromCAs(t, false, &root.FulcioCertificateAuthority{
		Root:          rootX.cert,
		Intermediates: []*x509.Certificate{interCert},
	})

	tests := []struct {
		name      string
		certChain string
		wantErr   bool
	}{
		{name: "intermediate and its own root", certChain: certPEM(interCert, rootX.cert)},
		{name: "root only, intermediate from the trusted root", certChain: certPEM(rootX.cert)},
		{name: "intermediate listed with an unrelated root", certChain: certPEM(interCert, unrelated.cert), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseROpts, baseNOpts := baseOpts()
			opts, err := checkOptions(context.TODO(), fastPathCertAttestor("", tt.certChain, trustedRoot), baseROpts, baseNOpts, nil)
			require.NoError(t, err)
			_, err = cosign.ValidateAndUnpackCert(leaf, opts)
			if tt.wantErr {
				assert.ErrorContains(t, err, "leaf certificate verification failed")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestCheckOptions_CertChainEnforcedWithInlineTrustedRoot_TlogRequired pins
// that certChain is enforced next to an inline trustedRoot on the path that
// keeps the transparency log too, not only on the tlog-ignored fast path.
func TestCheckOptions_CertChainEnforcedWithInlineTrustedRoot_TlogRequired(t *testing.T) {
	inlineOnly, both := newTestCA(t), newTestCA(t)
	trustedRoot := inlineRootJSONFromCAs(t, true,
		&root.FulcioCertificateAuthority{Root: inlineOnly.cert},
		&root.FulcioCertificateAuthority{Root: both.cert},
	)
	att := fastPathCertAttestor("", certPEM(both.cert), trustedRoot)
	att.CTLog = &v1beta1.CTLog{URL: "https://rekor.example.com", InsecureIgnoreSCT: true}

	baseROpts, baseNOpts := baseOpts()
	opts, err := checkOptions(context.TODO(), att, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	require.False(t, opts.IgnoreTlog)

	_, err = cosign.ValidateAndUnpackCert(both.leaf(t), opts)
	assert.NoError(t, err)
	_, err = cosign.ValidateAndUnpackCert(inlineOnly.leaf(t), opts)
	assert.Error(t, err, "a certificate that chains only to the inline root must not satisfy certChain")
}

// TestCheckOptions_CertChainOnlyLengthLimit pins the chain-length guard in
// newCertChainConstrainedMaterial. A certChain-only attestor skips the length
// checks in the certificate branch, so with an inline trustedRoot this guard is
// the only one in front of the PEM parse, on both the fast and the slow path.
func TestCheckOptions_CertChainOnlyLengthLimit(t *testing.T) {
	ca := newTestCA(t)
	fastRoot := inlineRootJSON(t, ca.cert)
	slowRoot := inlineRootJSONFromCAs(t, true, &root.FulcioCertificateAuthority{Root: ca.cert})
	chain := func(n int) string { return string(repeatPEMBlock(certToPEM(ca.cert), n)) }

	tests := []struct {
		name    string
		slow    bool
		certs   int
		wantErr bool
	}{
		{name: "fast path at limit", certs: maxIntermediateCerts + 1},
		{name: "fast path over limit", certs: maxIntermediateCerts + 2, wantErr: true},
		{name: "slow path at limit", slow: true, certs: maxIntermediateCerts + 1},
		{name: "slow path over limit", slow: true, certs: maxIntermediateCerts + 2, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			att := fastPathCertAttestor("", chain(tt.certs), fastRoot)
			if tt.slow {
				att.TrustedRoot.Value = slowRoot
				att.CTLog = &v1beta1.CTLog{URL: "https://rekor.example.com", InsecureIgnoreSCT: true}
			}
			baseROpts, baseNOpts := baseOpts()
			opts, err := checkOptions(context.TODO(), att, baseROpts, baseNOpts, nil)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "certificate chain too long")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.slow, !opts.IgnoreTlog)
			_, isConstrained := opts.TrustedMaterial.(certChainConstrainedMaterial)
			assert.True(t, isConstrained, "certChain must constrain the inline root")
		})
	}
}
