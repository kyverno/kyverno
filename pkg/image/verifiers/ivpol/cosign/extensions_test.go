package cosign

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/test/integration/framework/imagetest"
	"github.com/sigstore/cosign/v3/pkg/oci"
	ocistatic "github.com/sigstore/cosign/v3/pkg/oci/static"
	sgbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testSourceRepositoryURI = "https://github.com/kyverno/kyverno"
	testRunnerEnvironment   = "github-hosted"
)

// fulcioV2Exts returns Fulcio v2 extensions (DER UTF8String values) for the given OID→value map.
func fulcioV2Exts(t *testing.T, values map[string]string) []pkix.Extension {
	t.Helper()
	var exts []pkix.Extension
	for oid, value := range values {
		exts = append(exts, imagetest.DERStringExtension(t, mustOID(t, oid), value))
	}
	return exts
}

func mustOID(t *testing.T, oid string) asn1.ObjectIdentifier {
	t.Helper()
	var out asn1.ObjectIdentifier
	for _, part := range strings.Split(oid, ".") {
		n, err := strconv.Atoi(part)
		require.NoError(t, err)
		out = append(out, n)
	}
	return out
}

// selfSignedCert returns a self-signed certificate carrying the given extensions.
func selfSignedCert(t *testing.T, exts []pkix.Extension) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:    big.NewInt(1),
		EmailAddresses:  []string{"builder@example.com"},
		NotBefore:       time.Now(),
		NotAfter:        time.Now().Add(10 * time.Minute),
		ExtraExtensions: exts,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

// legacySignature returns an oci.Signature carrying cert, or none when cert is nil.
func legacySignature(t *testing.T, cert *x509.Certificate) oci.Signature {
	t.Helper()
	var opts []ocistatic.Option
	if cert != nil {
		pem, err := cryptoutils.MarshalCertificateToPEM(cert)
		require.NoError(t, err)
		opts = append(opts, ocistatic.WithCertChain(pem, nil))
	}
	sig, err := ocistatic.NewSignature([]byte("payload"), "c2ln", opts...)
	require.NoError(t, err)
	return sig
}

func bundleResult(ext *certificate.Extensions) *verify.VerificationResult {
	res := verify.NewVerificationResult()
	if ext != nil {
		res.Signature = &verify.SignatureVerificationResult{Certificate: &certificate.Summary{Extensions: *ext}}
	} else {
		res.Signature = &verify.SignatureVerificationResult{PublicKeyID: &[]byte{1}}
	}
	return res
}

func TestRequiredExtensions_Check(t *testing.T) {
	t.Parallel()
	required := requiredExtensions{
		"1.3.6.1.4.1.57264.1.12": testSourceRepositoryURI,
		"1.3.6.1.4.1.57264.1.11": testRunnerEnvironment,
	}
	matching := map[string]string{
		"1.3.6.1.4.1.57264.1.12": testSourceRepositoryURI,
		"1.3.6.1.4.1.57264.1.11": testRunnerEnvironment,
		"1.3.6.1.4.1.57264.1.20": "push",
	}

	t.Run("matches a certificate with DER-encoded v2 values", func(t *testing.T) {
		t.Parallel()
		cert := selfSignedCert(t, fulcioV2Exts(t, matching))
		ext, err := certificate.ParseExtensions(cert.Extensions)
		require.NoError(t, err)
		assert.Equal(t, "push", ext.BuildTrigger)
		require.NoError(t, required.check(ext))
	})
	t.Run("empty requirements always match", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, requiredExtensions{}.check(certificate.Extensions{}))
		require.NoError(t, requiredExtensions(nil).check(certificate.Extensions{}))
	})
	t.Run("mismatching value names the extension and both values", func(t *testing.T) {
		t.Parallel()
		cert := selfSignedCert(t, fulcioV2Exts(t, map[string]string{
			"1.3.6.1.4.1.57264.1.12": "https://github.com/someone/else",
			"1.3.6.1.4.1.57264.1.11": testRunnerEnvironment,
		}))
		ext, err := certificate.ParseExtensions(cert.Extensions)
		require.NoError(t, err)
		err = required.check(ext)
		require.ErrorContains(t, err, `certificate extension sourceRepositoryURI (1.3.6.1.4.1.57264.1.12) expected "https://github.com/kyverno/kyverno", got "https://github.com/someone/else"`)
		assert.NotContains(t, err.Error(), "runnerEnvironment")
	})
	t.Run("missing extension is reported", func(t *testing.T) {
		t.Parallel()
		cert := selfSignedCert(t, fulcioV2Exts(t, map[string]string{"1.3.6.1.4.1.57264.1.12": testSourceRepositoryURI}))
		ext, err := certificate.ParseExtensions(cert.Extensions)
		require.NoError(t, err)
		require.ErrorContains(t, required.check(ext), "certificate extension runnerEnvironment (1.3.6.1.4.1.57264.1.11) not found in certificate")
	})
	t.Run("certificate without extensions reports every requirement", func(t *testing.T) {
		t.Parallel()
		cert := selfSignedCert(t, nil)
		ext, err := certificate.ParseExtensions(cert.Extensions)
		require.NoError(t, err)
		err = required.check(ext)
		require.ErrorContains(t, err, "runnerEnvironment (1.3.6.1.4.1.57264.1.11) not found")
		require.ErrorContains(t, err, "sourceRepositoryURI (1.3.6.1.4.1.57264.1.12) not found")
	})
	t.Run("a raw string value is not a v2 value", func(t *testing.T) {
		t.Parallel()
		cert := selfSignedCert(t, []pkix.Extension{
			{Id: mustOID(t, "1.3.6.1.4.1.57264.1.12"), Value: []byte(testSourceRepositoryURI)},
			imagetest.DERStringExtension(t, mustOID(t, "1.3.6.1.4.1.57264.1.11"), testRunnerEnvironment),
		})
		_, err := certificate.ParseExtensions(cert.Extensions)
		require.Error(t, err)
	})
	t.Run("every table entry reads its own field", func(t *testing.T) {
		t.Parallel()
		values := make(map[string]string, len(fulcioV2Extensions))
		for i, def := range fulcioV2Extensions {
			values[def.oid] = "value-" + string(rune('a'+i))
		}
		cert := selfSignedCert(t, fulcioV2Exts(t, values))
		ext, err := certificate.ParseExtensions(cert.Extensions)
		require.NoError(t, err)
		require.NoError(t, requiredExtensions(values).check(ext))
		for _, def := range fulcioV2Extensions {
			assert.Equal(t, values[def.oid], def.value(ext), def.name)
		}
	})
}

func TestFilterByExtensions(t *testing.T) {
	t.Parallel()
	required := requiredExtensions{"1.3.6.1.4.1.57264.1.12": testSourceRepositoryURI}
	match := selfSignedCert(t, fulcioV2Exts(t, map[string]string{"1.3.6.1.4.1.57264.1.12": testSourceRepositoryURI}))
	other := selfSignedCert(t, fulcioV2Exts(t, map[string]string{"1.3.6.1.4.1.57264.1.12": "https://github.com/someone/else"}))
	bare := selfSignedCert(t, nil)

	t.Run("legacy signatures are filtered by their certificate", func(t *testing.T) {
		t.Parallel()
		sigs := []oci.Signature{legacySignature(t, other), legacySignature(t, nil), legacySignature(t, match), legacySignature(t, bare)}
		kept, bundles, results, err := filterByExtensions(sigs, nil, nil, required)
		require.NoError(t, err)
		require.Len(t, kept, 1)
		assert.Same(t, sigs[2], kept[0])
		assert.Nil(t, bundles)
		assert.Nil(t, results)
	})
	t.Run("no signatures at all fail with a plain message", func(t *testing.T) {
		t.Parallel()
		_, _, _, err := filterByExtensions(nil, nil, nil, required)
		require.EqualError(t, err, "no signatures to check against the required certificate extensions")
	})
	t.Run("legacy signatures without a match fail naming each signature", func(t *testing.T) {
		t.Parallel()
		sigs := []oci.Signature{legacySignature(t, other), legacySignature(t, nil), legacySignature(t, bare)}
		_, _, _, err := filterByExtensions(sigs, nil, nil, required)
		require.ErrorContains(t, err, "no signature matched the required certificate extensions")
		require.ErrorContains(t, err, `signature 0: certificate extension sourceRepositoryURI (1.3.6.1.4.1.57264.1.12) expected "https://github.com/kyverno/kyverno", got "https://github.com/someone/else"`)
		require.ErrorContains(t, err, "signature 1: no certificate")
		require.ErrorContains(t, err, "signature 2: certificate extension sourceRepositoryURI (1.3.6.1.4.1.57264.1.12) not found in certificate")
	})
	t.Run("bundle results are filtered with their signatures and bundles aligned", func(t *testing.T) {
		t.Parallel()
		sigs := []oci.Signature{legacySignature(t, nil), legacySignature(t, nil), legacySignature(t, nil)}
		bundles := []*sgbundle.Bundle{{}, {}, {}}
		results := []*verify.VerificationResult{
			bundleResult(&certificate.Extensions{SourceRepositoryURI: "https://github.com/someone/else"}),
			bundleResult(nil),
			bundleResult(&certificate.Extensions{SourceRepositoryURI: testSourceRepositoryURI, BuildTrigger: "push"}),
		}
		keptSigs, keptBundles, keptResults, err := filterByExtensions(sigs, bundles, results, required)
		require.NoError(t, err)
		require.Len(t, keptSigs, 1)
		require.Len(t, keptBundles, 1)
		require.Len(t, keptResults, 1)
		assert.Same(t, sigs[2], keptSigs[0])
		assert.Same(t, bundles[2], keptBundles[0])
		assert.Same(t, results[2], keptResults[0])
	})
	t.Run("bundle results without a match fail", func(t *testing.T) {
		t.Parallel()
		sigs := []oci.Signature{legacySignature(t, match), legacySignature(t, match)}
		results := []*verify.VerificationResult{
			bundleResult(nil),
			bundleResult(&certificate.Extensions{}),
		}
		// The verified leaf certificate comes from the result, never from the signature.
		_, _, _, err := filterByExtensions(sigs, []*sgbundle.Bundle{{}, {}}, results, required)
		require.ErrorContains(t, err, "signature 0: no certificate")
		require.ErrorContains(t, err, "signature 1: certificate extension sourceRepositoryURI (1.3.6.1.4.1.57264.1.12) not found in certificate")
	})
}

// keylessV2Attestor returns an offline keyless attestor over the given trusted
// root that requires the given Fulcio v2 extensions.
func keylessV2Attestor(trustedRoot string, extensions map[string]string) *v1beta1.Attestor {
	att := offlineKeylessAttestor(&v1beta1.StringOrExpression{Value: trustedRoot})
	att.Cosign.Keyless.AdditionalExtensions = extensions
	return att
}

// keylessV2TlogAttestor is keylessV2Attestor with transparency log verification
// on, as cosign v2 keyless pipelines require: the Rekor bundle embedded in the
// signature is checked against the trusted root's log, and the Rekor URL is
// unroutable so that any online fallback fails fast instead of being consulted.
func keylessV2TlogAttestor(trustedRoot string, extensions map[string]string) *v1beta1.Attestor {
	att := keylessV2Attestor(trustedRoot, extensions)
	att.Cosign.CTLog = &v1beta1.CTLog{URL: "http://127.0.0.1:1", InsecureIgnoreSCT: true}
	return att
}

// Test_FulcioV2Extensions_BundlePath covers both verifier methods on the bundle
// path: a keyless v0.3 bundle whose Fulcio leaf certificate carries v2
// extensions is admitted only by attestors whose additionalExtensions match,
// and a non-matching attestation never becomes a verified payload.
func Test_FulcioV2Extensions_BundlePath(t *testing.T) {
	vs := imagetest.NewVirtualSigstore(t)
	fulcio := imagetest.NewFulcioCA(t)
	trustedRoot := imagetest.TrustedRootJSONFrom(t, fulcio.CertificateAuthorities(), vs.TimestampingAuthorities(), nil)
	leaf, key := fulcio.IssueLeaf(t, offlineTestSubject, offlineTestIssuer, fulcioV2Exts(t, map[string]string{
		"1.3.6.1.4.1.57264.1.12": testSourceRepositoryURI,
		"1.3.6.1.4.1.57264.1.11": testRunnerEnvironment,
	})...)

	repo, _ := newBundleRegistry(t)
	subject := pushSubject(t, repo, "subject")
	pushReferrer(t, repo, subject, vs.SignKeylessBundleWithLeaf(t, subject.Digest.Hex, imagetest.DefaultPredicateType, leaf, key), testBundleMediaType, testBundleMediaType)
	attestation := &v1beta1.Attestation{Name: "slsa", InToto: &v1beta1.InToto{Type: imagetest.DefaultPredicateType}}

	tests := []struct {
		name        string
		extensions  map[string]string
		errContains string
	}{
		{name: "no extensions requested"},
		{name: "matching extensions by name", extensions: map[string]string{"sourceRepositoryURI": testSourceRepositoryURI, "runnerEnvironment": testRunnerEnvironment}},
		{name: "matching extensions by OID", extensions: map[string]string{"1.3.6.1.4.1.57264.1.12": testSourceRepositoryURI}},
		{
			name:        "mismatching value",
			extensions:  map[string]string{"sourceRepositoryURI": "https://github.com/someone/else"},
			errContains: `sourceRepositoryURI (1.3.6.1.4.1.57264.1.12) expected "https://github.com/someone/else", got "https://github.com/kyverno/kyverno"`,
		},
		{
			name:        "extension missing from the certificate",
			extensions:  map[string]string{"sourceRepositoryURI": testSourceRepositoryURI, "buildTrigger": "push"},
			errContains: "buildTrigger (1.3.6.1.4.1.57264.1.20) not found in certificate",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tufCalls := stubTufUnreachable(t)
			ctx := WithCandidateStore(context.Background())
			img := fetchTestImage(t, repo.Tag("subject").String())
			v := NewVerifier(nil, logr.Discard())
			attestor := keylessV2Attestor(trustedRoot, tt.extensions)

			sigErr := v.VerifyImageSignature(ctx, img, attestor)
			attErr := v.VerifyAttestationSignature(ctx, img, attestation, attestor)
			_, payloadErr := img.GetPayload(*attestation)
			if tt.errContains == "" {
				require.NoError(t, sigErr)
				require.NoError(t, attErr)
				require.NoError(t, payloadErr)
			} else {
				require.ErrorContains(t, sigErr, tt.errContains)
				require.ErrorContains(t, attErr, tt.errContains)
				require.Error(t, payloadErr, "a non-matching attestation must not be consumed")
			}
			require.Zero(t, tufCalls.Load())
		})
	}
}

// Test_FulcioV2Extensions_LegacyPath covers both verifier methods on the
// non-bundle path: a cosign v2 .sig signature and a Rekor-bundled .att
// attestation with a Fulcio leaf certificate carrying v2 extensions are admitted
// only when the requested values match, and a non-matching attestation never
// becomes a verified payload. The signature is verified with the tlog ignored;
// the attestation with the tlog checked against the trusted root, since on the
// legacy path VerifyAttestationSignature requires a verified tlog entry.
func Test_FulcioV2Extensions_LegacyPath(t *testing.T) {
	vs := imagetest.NewVirtualSigstore(t)
	fulcio := imagetest.NewFulcioCA(t)
	trustedRoot := imagetest.TrustedRootJSONFrom(t, fulcio.CertificateAuthorities(), vs.TimestampingAuthorities(), vs.RekorLogs())
	leaf, key := fulcio.IssueLeaf(t, offlineTestSubject, offlineTestIssuer, fulcioV2Exts(t, map[string]string{
		"1.3.6.1.4.1.57264.1.12": testSourceRepositoryURI,
	})...)

	repo, _ := newBundleRegistry(t)
	pushSubject(t, repo, "subject")
	imagetest.SignLegacyKeylessWithLeaf(t, repo, "subject", leaf, key)
	vs.SignLegacyKeylessAttestationWithLeaf(t, repo, "subject", imagetest.DefaultPredicateType, leaf, key)
	attestation := &v1beta1.Attestation{Name: "slsa", InToto: &v1beta1.InToto{Type: imagetest.DefaultPredicateType}}

	tests := []struct {
		name        string
		extensions  map[string]string
		errContains string
	}{
		{name: "no extensions requested"},
		{name: "matching extension", extensions: map[string]string{"sourceRepositoryURI": testSourceRepositoryURI}},
		{
			name:        "mismatching value",
			extensions:  map[string]string{"1.3.6.1.4.1.57264.1.12": "https://github.com/someone/else"},
			errContains: `signature 0: certificate extension sourceRepositoryURI (1.3.6.1.4.1.57264.1.12) expected "https://github.com/someone/else", got "https://github.com/kyverno/kyverno"`,
		},
		{
			name:        "extension missing from the certificate",
			extensions:  map[string]string{"runnerEnvironment": testRunnerEnvironment},
			errContains: "runnerEnvironment (1.3.6.1.4.1.57264.1.11) not found in certificate",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tufCalls := stubTufUnreachable(t)
			ctx := WithCandidateStore(context.Background())
			img := fetchTestImage(t, repo.Tag("subject").String())
			v := NewVerifier(nil, logr.Discard())

			sigErr := v.VerifyImageSignature(ctx, img, keylessV2Attestor(trustedRoot, tt.extensions))
			attErr := v.VerifyAttestationSignature(ctx, img, attestation, keylessV2TlogAttestor(trustedRoot, tt.extensions))
			_, payloadErr := img.GetPayload(*attestation)
			if tt.errContains == "" {
				require.NoError(t, sigErr)
				require.NoError(t, attErr)
				require.NoError(t, payloadErr)
			} else {
				require.ErrorContains(t, sigErr, tt.errContains)
				require.ErrorContains(t, attErr, tt.errContains)
				require.Error(t, payloadErr, "a non-matching attestation must not be consumed")
			}
			require.Zero(t, tufCalls.Load())
		})
	}
}
