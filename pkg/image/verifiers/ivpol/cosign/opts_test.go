package cosign

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/sigstore/cosign/v3/pkg/cosign"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore/pkg/tuf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// Public key matching the key used to sign the key-based test images, from
	// cosign/examples/cosign.pub in kyverno/test-images.
	testPublicKey = `-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEPEDZl3iOJwr77T2bS9vgonwzERmG
PKd/xnmHKfvkbLquVC6NnH8dgPVq8p0H45H2H9CqzqGv+rn99xAWGLE30A==
-----END PUBLIC KEY-----`

	testIssuer  = "https://token.actions.githubusercontent.com"
	testSubject = "https://github.com/test/repo/.github/workflows/test.yml@refs/heads/main"

	// FreeTSA root CA certificate, same as used in pkg/cosign/cosign_test.go.
	testTSACertChain = `
-----BEGIN CERTIFICATE-----
MIIH/zCCBeegAwIBAgIJAMHphhYNqOmAMA0GCSqGSIb3DQEBDQUAMIGVMREwDwYD
VQQKEwhGcmVlIFRTQTEQMA4GA1UECxMHUm9vdCBDQTEYMBYGA1UEAxMPd3d3LmZy
ZWV0c2Eub3JnMSIwIAYJKoZIhvcNAQkBFhNidXNpbGV6YXNAZ21haWwuY29tMRIw
EAYDVQQHEwlXdWVyemJ1cmcxDzANBgNVBAgTBkJheWVybjELMAkGA1UEBhMCREUw
HhcNMTYwMzEzMDE1MjEzWhcNNDEwMzA3MDE1MjEzWjCBlTERMA8GA1UEChMIRnJl
ZSBUU0ExEDAOBgNVBAsTB1Jvb3QgQ0ExGDAWBgNVBAMTD3d3dy5mcmVldHNhLm9y
ZzEiMCAGCSqGSIb3DQEJARYTYnVzaWxlemFzQGdtYWlsLmNvbTESMBAGA1UEBxMJ
V3VlcnpidXJnMQ8wDQYDVQQIEwZCYXllcm4xCzAJBgNVBAYTAkRFMIICIjANBgkq
hkiG9w0BAQEFAAOCAg8AMIICCgKCAgEAtgKODjAy8REQ2WTNqUudAnjhlCrpE6ql
mQfNppeTmVvZrH4zutn+NwTaHAGpjSGv4/WRpZ1wZ3BRZ5mPUBZyLgq0YrIfQ5Fx
0s/MRZPzc1r3lKWrMR9sAQx4mN4z11xFEO529L0dFJjPF9MD8Gpd2feWzGyptlel
b+PqT+++fOa2oY0+NaMM7l/xcNHPOaMz0/2olk0i22hbKeVhvokPCqhFhzsuhKsm
q4Of/o+t6dI7sx5h0nPMm4gGSRhfq+z6BTRgCrqQG2FOLoVFgt6iIm/BnNffUr7V
DYd3zZmIwFOj/H3DKHoGik/xK3E82YA2ZulVOFRW/zj4ApjPa5OFbpIkd0pmzxzd
EcL479hSA9dFiyVmSxPtY5ze1P+BE9bMU1PScpRzw8MHFXxyKqW13Qv7LWw4sbk3
SciB7GACbQiVGzgkvXG6y85HOuvWNvC5GLSiyP9GlPB0V68tbxz4JVTRdw/Xn/XT
FNzRBM3cq8lBOAVt/PAX5+uFcv1S9wFE8YjaBfWCP1jdBil+c4e+0tdywT2oJmYB
BF/kEt1wmGwMmHunNEuQNzh1FtJY54hbUfiWi38mASE7xMtMhfj/C4SvapiDN837
gYaPfs8x3KZxbX7C3YAsFnJinlwAUss1fdKar8Q/YVs7H/nU4c4Ixxxz4f67fcVq
M2ITKentbCMCAwEAAaOCAk4wggJKMAwGA1UdEwQFMAMBAf8wDgYDVR0PAQH/BAQD
AgHGMB0GA1UdDgQWBBT6VQ2MNGZRQ0z357OnbJWveuaklzCBygYDVR0jBIHCMIG/
gBT6VQ2MNGZRQ0z357OnbJWveuakl6GBm6SBmDCBlTERMA8GA1UEChMIRnJlZSBU
U0ExEDAOBgNVBAsTB1Jvb3QgQ0ExGDAWBgNVBAMTD3d3dy5mcmVldHNhLm9yZzEi
MCAGCSqGSIb3DQEJARYTYnVzaWxlemFzQGdtYWlsLmNvbTESMBAGA1UEBxMJV3Vl
cnpidXJnMQ8wDQYDVQQIEwZCYXllcm4xCzAJBgNVBAYTAkRFggkAwemGFg2o6YAw
MwYDVR0fBCwwKjAooCagJIYiaHR0cDovL3d3dy5mcmVldHNhLm9yZy9yb290X2Nh
LmNybDCBzwYDVR0gBIHHMIHEMIHBBgorBgEEAYHyJAEBMIGyMDMGCCsGAQUFBwIB
FidodHRwOi8vd3d3LmZyZWV0c2Eub3JnL2ZyZWV0c2FfY3BzLmh0bWwwMgYIKwYB
BQUHAgEWJmh0dHA6Ly93d3cuZnJlZXRzYS5vcmcvZnJlZXRzYV9jcHMucGRmMEcG
CCsGAQUFBwICMDsaOUZyZWVUU0EgdHJ1c3RlZCB0aW1lc3RhbXBpbmcgU29mdHdh
cmUgYXMgYSBTZXJ2aWNlIChTYWFTKTA3BggrBgEFBQcBAQQrMCkwJwYIKwYBBQUH
MAGGG2h0dHA6Ly93d3cuZnJlZXRzYS5vcmc6MjU2MDANBgkqhkiG9w0BAQ0FAAOC
AgEAaK9+v5OFYu9M6ztYC+L69sw1omdyli89lZAfpWMMh9CRmJhM6KBqM/ipwoLt
nxyxGsbCPhcQjuTvzm+ylN6VwTMmIlVyVSLKYZcdSjt/eCUN+41K7sD7GVmxZBAF
ILnBDmTGJmLkrU0KuuIpj8lI/E6Z6NnmuP2+RAQSHsfBQi6sssnXMo4HOW5gtPO7
gDrUpVXID++1P4XndkoKn7Svw5n0zS9fv1hxBcYIHPPQUze2u30bAQt0n0iIyRLz
aWuhtpAtd7ffwEbASgzB7E+NGF4tpV37e8KiA2xiGSRqT5ndu28fgpOY87gD3ArZ
DctZvvTCfHdAS5kEO3gnGGeZEVLDmfEsv8TGJa3AljVa5E40IQDsUXpQLi8G+UC4
1DWZu8EVT4rnYaCw1VX7ShOR1PNCCvjb8S8tfdudd9zhU3gEB0rxdeTy1tVbNLXW
99y90xcwr1ZIDUwM/xQ/noO8FRhm0LoPC73Ef+J4ZBdrvWwauF3zJe33d4ibxEcb
8/pz5WzFkeixYM2nsHhqHsBKw7JPouKNXRnl5IAE1eFmqDyC7G/VT7OF669xM6hb
Ut5G21JE4cNK6NNucS+fzg1JPX0+3VhsYZjj7D5uljRvQXrJ8iHgr/M6j2oLHvTA
I2MLdq2qjZFDOCXsxBxJpbmLGBx9ow6ZerlUxzws2AWv2pk=
-----END CERTIFICATE-----
`
)

func baseOpts() ([]remote.Option, []name.Option) {
	return []remote.Option{}, []name.Option{}
}

func stubTufWithFixture(t *testing.T) {
	t.Helper()
	origTufInit := tufInitializeFn
	origRoot := getTrustedRootFromTUFFn
	origRekor := getRekorPubsFn
	origCTLog := getCTLogPubsFn
	origFulcioRoots := getFulcioRootsFn
	origFulcioIntermed := getFulcioIntermedFn
	tufInitializeFn = func(_ context.Context, _ string, _ []byte) error { return nil }
	getTrustedRootFromTUFFn = func(_ context.Context, _ *v1beta1.TUF) (*root.TrustedRoot, error) {
		return newTestTrustedRoot(t), nil
	}
	getRekorPubsFn = func(_ context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		return nil, fmt.Errorf("stubbed Rekor TUF lookup")
	}
	getCTLogPubsFn = func(_ context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		return nil, fmt.Errorf("stubbed CTLog TUF lookup")
	}
	getFulcioRootsFn = func() (*x509.CertPool, error) {
		return nil, fmt.Errorf("stubbed Fulcio roots TUF lookup")
	}
	getFulcioIntermedFn = func() (*x509.CertPool, error) {
		return nil, fmt.Errorf("stubbed Fulcio intermediates TUF lookup")
	}
	t.Cleanup(func() {
		tufInitializeFn = origTufInit
		getTrustedRootFromTUFFn = origRoot
		getRekorPubsFn = origRekor
		getCTLogPubsFn = origCTLog
		getFulcioRootsFn = origFulcioRoots
		getFulcioIntermedFn = origFulcioIntermed
	})
}

func newTestTrustedRoot(t *testing.T) *root.TrustedRoot {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-root"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(certDER)
	require.NoError(t, err)

	ca := &root.FulcioCertificateAuthority{
		Root:                cert,
		ValidityPeriodStart: now.Add(-time.Hour),
		ValidityPeriodEnd:   now.Add(24 * time.Hour),
	}
	logID := []byte("test-log-id")
	tlog := &root.TransparencyLog{
		BaseURL:             "https://rekor.sigstore.dev",
		ID:                  logID,
		ValidityPeriodStart: now.Add(-time.Hour),
		ValidityPeriodEnd:   now.Add(24 * time.Hour),
		HashFunc:            crypto.SHA256,
		PublicKey:           &key.PublicKey,
		SignatureHashFunc:   crypto.SHA256,
	}
	tr, err := root.NewTrustedRoot(root.TrustedRootMediaType01,
		[]root.CertificateAuthority{ca},
		map[string]*root.TransparencyLog{"ctlog": tlog},
		nil,
		map[string]*root.TransparencyLog{"rekor": tlog},
	)
	require.NoError(t, err)
	return tr
}

func TestCheckOptions_KeyBased(t *testing.T) {
	stubTufWithFixture(t)
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: testPublicKey,
		},
		CTLog: &v1beta1.CTLog{
			URL:                "https://rekor.sigstore.dev",
			InsecureIgnoreTlog: false,
			InsecureIgnoreSCT:  false,
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.NotNil(t, opts)
	assert.NotNil(t, opts.SigVerifier)
	assert.NotNil(t, opts.RekorClient)
	assert.NotNil(t, opts.RekorPubKeys)
	assert.NotNil(t, opts.CTLogPubKeys)
	assert.NotNil(t, opts.TrustedMaterial)
}

func TestCheckOptions_Keyless(t *testing.T) {
	stubTufWithFixture(t)
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Keyless: &v1beta1.Keyless{
			Identities: []v1beta1.Identity{
				{
					Issuer:  testIssuer,
					Subject: testSubject,
				},
			},
		},
		CTLog: &v1beta1.CTLog{
			URL:               "https://rekor.sigstore.dev",
			InsecureIgnoreSCT: true,
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.NotNil(t, opts)
	assert.Len(t, opts.Identities, 1)
	assert.Equal(t, testIssuer, opts.Identities[0].Issuer)
	assert.Equal(t, testSubject, opts.Identities[0].Subject)
	assert.NotNil(t, opts.RootCerts)
	assert.NotNil(t, opts.TrustedMaterial)
}

func TestCheckOptions_KeylessWithRegex(t *testing.T) {
	stubTufWithFixture(t)
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Keyless: &v1beta1.Keyless{
			Identities: []v1beta1.Identity{
				{
					Issuer:        testIssuer,
					IssuerRegExp:  ".*token.actions.githubusercontent.com",
					Subject:       testSubject,
					SubjectRegExp: ".*@refs/heads/main",
				},
			},
		},
		CTLog: &v1beta1.CTLog{
			URL:               "https://rekor.sigstore.dev",
			InsecureIgnoreSCT: true,
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.NotNil(t, opts)
	assert.Equal(t, ".*token.actions.githubusercontent.com", opts.Identities[0].IssuerRegExp)
	assert.Equal(t, ".*@refs/heads/main", opts.Identities[0].SubjectRegExp)
}

func TestCheckOptions_MultipleIdentities(t *testing.T) {
	stubTufWithFixture(t)
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Keyless: &v1beta1.Keyless{
			Identities: []v1beta1.Identity{
				{
					Issuer:  testIssuer,
					Subject: testSubject,
				},
				{
					Issuer:  "https://oauth2.sigstore.dev/auth",
					Subject: "user@example.com",
				},
			},
		},
		CTLog: &v1beta1.CTLog{
			URL:               "https://rekor.sigstore.dev",
			InsecureIgnoreSCT: true,
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.Len(t, opts.Identities, 2)
}

func TestCheckOptions_WithSource(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: testPublicKey,
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
		},
		Source: &v1beta1.Source{
			Repository: "ghcr.io/example/signatures",
			TagPrefix:  "sha256-",
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.NotNil(t, opts)
	assert.NotEmpty(t, opts.RegistryClientOpts)
}

func TestCheckOptions_InvalidPublicKey(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: "invalid-key-data",
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
		},
	}

	_, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to load public key")
}

func TestCheckOptions_InvalidSourceRepository(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: testPublicKey,
		},
		CTLog: &v1beta1.CTLog{
			URL:                "https://rekor.sigstore.dev",
			InsecureIgnoreTlog: true,
		},
		Source: &v1beta1.Source{
			Repository: "invalid repository name!!!",
		},
	}

	_, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse signature repository")
}

func TestCheckOptions_RekorOfflineMode(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: testPublicKey,
		},
		CTLog: &v1beta1.CTLog{
			URL:                "https://rekor.sigstore.dev",
			InsecureIgnoreTlog: true,
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.False(t, opts.Offline)
}

// TestCheckOptions_InlineTrustedRootWithTlogIgnored is the regression for
// https://github.com/kyverno/kyverno/issues/17562. A key or certificate attestor
// combined with insecureIgnoreTlog takes the fast path that skips all Sigstore
// infrastructure, and the inline trustedRoot used to be resolved only inside that
// skipped branch. CheckOpts.TrustedMaterial was therefore left nil and bundle
// verification failed with "a trusted root is required for identity-based
// verification", leaving no way to verify against a private trust root offline.
//
// TUF is deliberately not stubbed here: honoring an inline trustedRoot must not
// require a reachable TUF repository, which is the whole point of the field.
func TestCheckOptions_InlineTrustedRootWithTlogIgnored(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	trustedRootJSON, err := os.ReadFile("testdata/github-trusted-root.json")
	require.NoError(t, err)

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: testPublicKey,
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
		},
		TrustedRoot: &v1beta1.StringOrExpression{
			Value: string(trustedRootJSON),
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	require.NotNil(t, opts.TrustedMaterial, "inline trustedRoot must be honored when the transparency log is ignored")

	// Assert it is the inline material specifically, not merely some non-nil
	// root. A TUF-derived root would also satisfy a NotNil check, so that alone
	// would not distinguish the fix from the bug it replaces.
	expected, err := root.NewTrustedRootFromJSON(trustedRootJSON)
	require.NoError(t, err)
	assert.Equal(t, expected, opts.TrustedMaterial, "TrustedMaterial must be the inline trustedRoot")
}

// TestCheckOptions_NoInlineTrustedRootWithTlogIgnored pins the other half of the
// contract: with no inline trustedRoot the fast path has no trust material to
// resolve, and TrustedMaterial must stay a genuinely nil interface. Returning the
// typed nil *root.TrustedRoot here would produce a non-nil interface and silently
// flip callers that branch on TrustedMaterial != nil, including cosign's own
// "a trusted root is required" guard and the TSA wrapping in checkOptions.
func TestCheckOptions_NoInlineTrustedRootWithTlogIgnored(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: testPublicKey,
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	// compared against nil directly rather than with assert.Nil, which is
	// reflection-based and reports a typed nil pointer as nil, i.e. it would
	// pass for exactly the interface this test exists to rule out
	assert.True(t, opts.TrustedMaterial == nil, "TrustedMaterial must be a nil interface, got %T", opts.TrustedMaterial)
}

// TestCheckOptions_MalformedInlineTrustedRootWithTlogIgnored pins a deliberate
// behavior change: the fast path now parses the inline trustedRoot, so a
// malformed one is reported instead of being silently ignored as it was while
// the field was never read on this path. Accepting a policy that names trust
// material and then quietly verifying without it is the failure mode this fix
// exists to remove, so surfacing the error is the intended behavior.
func TestCheckOptions_MalformedInlineTrustedRootWithTlogIgnored(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: testPublicKey,
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
		},
		TrustedRoot: &v1beta1.StringOrExpression{
			Value: "{not valid json",
		},
	}

	_, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing inline trustedRoot JSON")
}

// TestCheckOptions_EmptyKeyAttestorRejected pins that a key attestor carrying no
// verifier material fails closed.
//
// data, kms and expression are all optional in the CRD with no one-of rule, so
// key: {} is admissible, and an expression is resolved into Data before
// checkOptions runs. Such an attestor previously failed closed only incidentally:
// TrustedMaterial stayed nil on this path, so cosign's "a trusted root is
// required" guard tripped. Once an inline trustedRoot is resolved here, the
// trusted root alone would satisfy that guard and cosign would attempt
// identity-based verification with no key and no identities, since Identities is
// only populated for a keyless attestor.
func TestCheckOptions_EmptyKeyAttestorRejected(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	trustedRootJSON, err := os.ReadFile("testdata/github-trusted-root.json")
	require.NoError(t, err)

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{}, // neither data nor kms
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
		},
		TrustedRoot: &v1beta1.StringOrExpression{
			Value: string(trustedRootJSON),
		},
	}

	_, err = checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.Error(t, err, "a key attestor with no key material must be rejected, not verified against the trusted root alone")
	assert.Contains(t, err.Error(), "key attestor requires one of data, kms or expression")
}

// TestCheckOptions_CertChainOnlyAttestorStillAllowed keeps the guard above narrow.
// A certificate attestor that supplies certChain without a leaf certificate
// legitimately leaves SigVerifier nil and verifies by identity against the
// trusted root -- that is the configuration issue #17562 is about, so it must
// still be accepted.
func TestCheckOptions_CertChainOnlyAttestorStillAllowed(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	trustedRootJSON, err := os.ReadFile("testdata/github-trusted-root.json")
	require.NoError(t, err)

	_, caPEM := selfSignedCA(t)

	cosignCfg := &v1beta1.Cosign{
		Certificate: &v1beta1.Certificate{
			CertificateChain: &v1beta1.StringOrExpression{Value: string(caPEM)},
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
		},
		TrustedRoot: &v1beta1.StringOrExpression{
			Value: string(trustedRootJSON),
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.True(t, opts.SigVerifier == nil, "certChain without a leaf cert verifies by identity, so SigVerifier stays nil")
	assert.NotNil(t, opts.TrustedMaterial, "inline trustedRoot must still be honored for a certChain-only attestor")
}

// TestCheckOptions_InlineTrustedRootWrappedByTSAOnFastPath pins that a
// timestamping authority wraps the inline root rather than replacing it. The TSA
// block only wraps when TrustedMaterial is already non-nil, which on the fast
// path is true only because the inline trustedRoot is now resolved before it.
func TestCheckOptions_InlineTrustedRootWrappedByTSAOnFastPath(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	trustedRootJSON, err := os.ReadFile("testdata/github-trusted-root.json")
	require.NoError(t, err)

	caCert, caPEM := selfSignedCA(t)

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: testPublicKey,
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
			TSACertChain:       string(caPEM),
		},
		TrustedRoot: &v1beta1.StringOrExpression{
			Value: string(trustedRootJSON),
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	require.NotNil(t, opts.TrustedMaterial)

	// the TSA root is picked up
	require.Len(t, opts.TSARootCertificates, 1)
	assert.Equal(t, caCert.RawSubject, opts.TSARootCertificates[0].RawSubject)
	assert.True(t, opts.UseSignedTimestamps, "a configured TSA cert chain turns on signed timestamps")

	// and the inline root is retained alongside it rather than replaced
	collection, ok := opts.TrustedMaterial.(root.TrustedMaterialCollection)
	require.True(t, ok, "TrustedMaterial must be a collection wrapping the inline root, got %T", opts.TrustedMaterial)
	require.Len(t, collection, 2, "collection must hold the inline root plus the TSA")

	expected, err := root.NewTrustedRootFromJSON(trustedRootJSON)
	require.NoError(t, err)
	assert.Equal(t, expected, collection[0], "the inline trustedRoot must be the first member")
	assert.NotEmpty(t, collection[1].TimestampingAuthorities(), "the second member must carry the TSA")
}

// selfSignedCA returns a self-signed CA certificate and its PEM encoding.
// splitCertChain classifies a self-signed CA as a root, which is what the TSA
// wrapping path requires.
func selfSignedCA(t *testing.T) (*x509.Certificate, []byte) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-tsa-root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestInitTUFAndFetch_Default(t *testing.T) {
	ctx := context.TODO()
	trust, err := initTUFAndFetch(ctx, nil)
	require.NoError(t, err)
	assert.NotNil(t, trust)
	assert.NotNil(t, trust.rekorPubKeys)
	assert.NotNil(t, trust.ctlogPubKeys)
	assert.NotNil(t, trust.trustedRoot)
	assert.NotNil(t, trust.fulcioRoots)
	assert.NotNil(t, trust.fulcioIntermediates)
}

func TestInitTUFAndFetch_WithCustomMirror(t *testing.T) {
	ctx := context.TODO()
	tufCfg := &v1beta1.TUF{
		Mirror: "https://custom-tuf.example.com",
	}

	_, err := initTUFAndFetch(ctx, tufCfg)
	if err != nil {
		t.Logf("Custom TUF mirror test (expected to fail in test env): %v", err)
	}
}

func TestGetRekor_WithURL(t *testing.T) {
	ctx := context.TODO()
	ctlog := &v1beta1.CTLog{
		URL: "https://rekor.sigstore.dev",
	}

	// Fetch default pubkeys first (as checkOptions does via initTUFAndFetch).
	trust, err := initTUFAndFetch(ctx, nil)
	require.NoError(t, err)

	rekorClient, rekorPubKeys, ctlogPubKeys, err := getRekor(ctx, ctlog, trust.rekorPubKeys, trust.ctlogPubKeys)
	require.NoError(t, err)
	assert.NotNil(t, rekorClient)
	assert.NotNil(t, rekorPubKeys)
	assert.NotNil(t, ctlogPubKeys)
}

func TestGetRekor_NilCTLog(t *testing.T) {
	ctx := context.TODO()

	// When ctlog is nil, getRekor returns the pre-fetched defaults unchanged.
	trust, err := initTUFAndFetch(ctx, nil)
	require.NoError(t, err)

	rekorClient, rekorPubKeys, ctlogPubKeys, err := getRekor(ctx, nil, trust.rekorPubKeys, trust.ctlogPubKeys)
	require.NoError(t, err)
	assert.Nil(t, rekorClient)
	assert.Equal(t, trust.rekorPubKeys, rekorPubKeys)
	assert.Equal(t, trust.ctlogPubKeys, ctlogPubKeys)
}

func TestGetRekor_MissingURL(t *testing.T) {
	ctx := context.TODO()
	ctlog := &v1beta1.CTLog{}

	_, _, _, err := getRekor(ctx, ctlog, nil, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "rekor URL must be provided")
}

func TestRekorPubsFromTrustedRoot(t *testing.T) {
	tr := newTestTrustedRoot(t)

	keys, err := rekorPubsFromTrustedRoot(tr)
	require.NoError(t, err)
	assert.NotNil(t, keys)
	assert.NotEmpty(t, keys.Keys)
}

func TestCTLogPubsFromTrustedRoot(t *testing.T) {
	tr := newTestTrustedRoot(t)

	keys, err := ctLogPubsFromTrustedRoot(tr)
	require.NoError(t, err)
	assert.NotNil(t, keys)
	assert.NotEmpty(t, keys.Keys)
}

func TestFulcioRootsFromTrustedRoot(t *testing.T) {
	tr := newTestTrustedRoot(t)

	roots, intermediates, err := fulcioRootsFromTrustedRoot(tr)
	require.NoError(t, err)
	assert.NotNil(t, roots)
	assert.NotNil(t, intermediates)
}

// TestGetRekor_InsecureIgnoreTlog_NoURL covers the fix for private Sigstore
// deployments (e.g. GitHub Actions' fulcio.githubapp.com) that set
// insecureIgnoreTlog: true without providing a Rekor URL: getRekor must not
// require a Rekor client/URL in that case.
func TestGetRekor_InsecureIgnoreTlog_NoURL(t *testing.T) {
	ctx := context.TODO()
	ctlog := &v1beta1.CTLog{
		InsecureIgnoreTlog: true,
	}

	trust, err := initTUFAndFetch(ctx, nil)
	require.NoError(t, err)

	rekorClient, rekorPubKeys, ctlogPubKeys, err := getRekor(ctx, ctlog, trust.rekorPubKeys, trust.ctlogPubKeys)
	require.NoError(t, err)
	assert.Nil(t, rekorClient)
	assert.Nil(t, rekorPubKeys)
	assert.NotNil(t, ctlogPubKeys)
}

func TestRekorPubsFromTrustedRoot_Nil(t *testing.T) {
	_, err := rekorPubsFromTrustedRoot(nil)
	assert.Error(t, err)
}

func TestCTLogPubsFromTrustedRoot_Nil(t *testing.T) {
	_, err := ctLogPubsFromTrustedRoot(nil)
	assert.Error(t, err)
}

func TestFulcioRootsFromTrustedRoot_Nil(t *testing.T) {
	_, _, err := fulcioRootsFromTrustedRoot(nil)
	assert.Error(t, err)
}

// TestGetRekor_InsecureIgnoreSCT_SkipsCTLogPubKeys ensures CT log public keys
// are not fetched when insecureIgnoreSCT is set, mirroring the
// insecureIgnoreTlog behavior for Rekor.
func TestGetRekor_InsecureIgnoreSCT_SkipsCTLogPubKeys(t *testing.T) {
	ctx := context.TODO()
	ctlog := &v1beta1.CTLog{
		URL:               "https://rekor.sigstore.dev",
		InsecureIgnoreSCT: true,
	}

	trust, err := initTUFAndFetch(ctx, nil)
	require.NoError(t, err)

	rekorClient, rekorPubKeys, ctlogPubKeys, err := getRekor(ctx, ctlog, trust.rekorPubKeys, trust.ctlogPubKeys)
	require.NoError(t, err)
	assert.NotNil(t, rekorClient)
	assert.NotNil(t, rekorPubKeys)
	assert.Nil(t, ctlogPubKeys)
}

func TestInitTUFAndFetch_FulcioRoots(t *testing.T) {
	ctx := context.TODO()

	trust, err := initTUFAndFetch(ctx, nil)
	require.NoError(t, err)
	assert.NotNil(t, trust.fulcioRoots)
	assert.NotNil(t, trust.fulcioIntermediates)
}

func TestInitTUFAndFetch_TrustedRoot(t *testing.T) {
	ctx := context.TODO()

	trust, err := initTUFAndFetch(ctx, nil)
	require.NoError(t, err)
	assert.NotNil(t, trust.trustedRoot)
}

// TestInitTUFAndFetch_FallbackToTrustedRoot verifies that when individual
// TUF targets are missing, initTUFAndFetch falls back to trusted_root.json
// for Rekor/CTLog/Fulcio material.
func TestInitTUFAndFetch_FallbackToTrustedRoot(t *testing.T) {
	origTufInit := tufInitializeFn
	origRoot := getTrustedRootFromTUFFn
	origRekor := getRekorPubsFn
	origCTLog := getCTLogPubsFn
	origFulcioRoots := getFulcioRootsFn
	origFulcioIntermed := getFulcioIntermedFn
	t.Cleanup(func() {
		tufInitializeFn = origTufInit
		getTrustedRootFromTUFFn = origRoot
		getRekorPubsFn = origRekor
		getCTLogPubsFn = origCTLog
		getFulcioRootsFn = origFulcioRoots
		getFulcioIntermedFn = origFulcioIntermed
	})

	tufInitializeFn = func(_ context.Context, _ string, _ []byte) error { return nil }
	getTrustedRootFromTUFFn = func(_ context.Context, _ *v1beta1.TUF) (*root.TrustedRoot, error) {
		return newTestTrustedRoot(t), nil
	}
	getRekorPubsFn = func(_ context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		return nil, fmt.Errorf("simulated TUF target missing: rekor.pub")
	}
	getCTLogPubsFn = func(_ context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		return nil, fmt.Errorf("simulated TUF target missing: ctfe.pub")
	}
	getFulcioRootsFn = func() (*x509.CertPool, error) {
		return nil, fmt.Errorf("simulated TUF target missing: fulcio_v1.crt.pem")
	}
	getFulcioIntermedFn = func() (*x509.CertPool, error) {
		return nil, fmt.Errorf("simulated TUF target missing: fulcio_v1.crt.pem")
	}

	trust, err := initTUFAndFetch(context.TODO(), nil)
	require.NoError(t, err)
	assert.NotNil(t, trust.rekorPubKeys)
	assert.NotEmpty(t, trust.rekorPubKeys.Keys)
	assert.NotNil(t, trust.ctlogPubKeys)
	assert.NotEmpty(t, trust.ctlogPubKeys.Keys)
	assert.NotNil(t, trust.fulcioRoots)
	assert.NotNil(t, trust.fulcioIntermediates)
	assert.NotNil(t, trust.trustedRoot)
}

// TestInitTUFAndFetch_PartialFulcioFallback verifies that when only Fulcio
// roots or intermediates fail individually, the fallback still succeeds.
func TestInitTUFAndFetch_PartialFulcioFallback(t *testing.T) {
	origTufInit := tufInitializeFn
	origRoot := getTrustedRootFromTUFFn
	origRekor := getRekorPubsFn
	origCTLog := getCTLogPubsFn
	origFulcioRoots := getFulcioRootsFn
	origFulcioIntermed := getFulcioIntermedFn
	t.Cleanup(func() {
		tufInitializeFn = origTufInit
		getTrustedRootFromTUFFn = origRoot
		getRekorPubsFn = origRekor
		getCTLogPubsFn = origCTLog
		getFulcioRootsFn = origFulcioRoots
		getFulcioIntermedFn = origFulcioIntermed
	})

	tufInitializeFn = func(_ context.Context, _ string, _ []byte) error { return nil }
	getTrustedRootFromTUFFn = func(_ context.Context, _ *v1beta1.TUF) (*root.TrustedRoot, error) {
		return newTestTrustedRoot(t), nil
	}
	getRekorPubsFn = func(ctx context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		return cosign.GetRekorPubs(ctx)
	}
	getCTLogPubsFn = func(ctx context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		return cosign.GetCTLogPubs(ctx)
	}
	// Only intermediates fail; roots succeed
	getFulcioRootsFn = func() (*x509.CertPool, error) {
		return x509.NewCertPool(), nil
	}
	getFulcioIntermedFn = func() (*x509.CertPool, error) {
		return nil, fmt.Errorf("simulated error fetching intermediates")
	}

	trust, err := initTUFAndFetch(context.TODO(), nil)
	require.NoError(t, err)
	assert.NotNil(t, trust.fulcioRoots)
	assert.NotNil(t, trust.fulcioIntermediates)
}

func TestPublicKeyToPEM(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	pemBytes, err := publicKeyToPEM(&key.PublicKey)
	require.NoError(t, err)
	assert.Contains(t, string(pemBytes), "-----BEGIN PUBLIC KEY-----")
	assert.Contains(t, string(pemBytes), "-----END PUBLIC KEY-----")
}

func TestPublicKeyToPEM_UnsupportedType(t *testing.T) {
	_, err := publicKeyToPEM("not-a-key")
	assert.Error(t, err)
}

func TestLogKeyStatus(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name  string
		start time.Time
		end   time.Time
		want  tuf.StatusKind
	}{
		{"both zero", time.Time{}, time.Time{}, tuf.Active},
		{"valid window", now.Add(-time.Hour), now.Add(time.Hour), tuf.Active},
		{"start in future", now.Add(time.Hour), now.Add(2 * time.Hour), tuf.Expired},
		{"end in past", now.Add(-2 * time.Hour), now.Add(-time.Hour), tuf.Expired},
		{"zero start, valid end", time.Time{}, now.Add(time.Hour), tuf.Active},
		{"valid start, zero end", now.Add(-time.Hour), time.Time{}, tuf.Active},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, logKeyStatus(tt.start, tt.end))
		})
	}
}

// TestParseInlineTrustedRoot covers loading the trusted root from an inline
// JSON value (att.TrustedRoot.Value).
func TestParseInlineTrustedRoot(t *testing.T) {
	validJSON, err := os.ReadFile("testdata/github-trusted-root.json")
	require.NoError(t, err)

	t.Run("valid JSON is parsed", func(t *testing.T) {
		tr, err := parseInlineTrustedRoot(string(validJSON))
		require.NoError(t, err)
		require.NotNil(t, tr)
	})

	t.Run("invalid JSON returns parsing error", func(t *testing.T) {
		_, err := parseInlineTrustedRoot("not-json")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parsing inline trustedRoot JSON")
	})

	t.Run("oversized inline JSON is rejected before parsing", func(t *testing.T) {
		_, err := parseInlineTrustedRoot(strings.Repeat("a", maxTrustedRootJSONSize+1))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "too large")
	})
}

func TestCheckOptions_CTLogConfiguration(t *testing.T) {
	stubTufWithFixture(t)
	tests := []struct {
		name     string
		ctlog    *v1beta1.CTLog
		wantSCT  bool
		wantTlog bool
	}{
		{
			name: "all checks enabled",
			ctlog: &v1beta1.CTLog{
				URL:                "https://rekor.sigstore.dev",
				InsecureIgnoreSCT:  false,
				InsecureIgnoreTlog: false,
			},
			wantSCT:  false,
			wantTlog: false,
		},
		{
			name: "ignore SCT",
			ctlog: &v1beta1.CTLog{
				URL:                "https://rekor.sigstore.dev",
				InsecureIgnoreSCT:  true,
				InsecureIgnoreTlog: false,
			},
			wantSCT:  true,
			wantTlog: false,
		},
		{
			name: "ignore Tlog",
			ctlog: &v1beta1.CTLog{
				URL:                "https://rekor.sigstore.dev",
				InsecureIgnoreSCT:  false,
				InsecureIgnoreTlog: true,
			},
			wantSCT:  false,
			wantTlog: true,
		},
		{
			name: "ignore both",
			ctlog: &v1beta1.CTLog{
				URL:                "https://rekor.sigstore.dev",
				InsecureIgnoreSCT:  true,
				InsecureIgnoreTlog: true,
			},
			wantSCT:  true,
			wantTlog: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			baseROpts, baseNOpts := baseOpts()

			cosignCfg := &v1beta1.Cosign{
				Key: &v1beta1.Key{
					Data: testPublicKey,
				},
				CTLog: tt.ctlog,
			}

			opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.wantSCT, opts.IgnoreSCT)
			assert.Equal(t, tt.wantTlog, opts.IgnoreTlog)
		})
	}
}

func TestCheckOptions_VerifierTypes(t *testing.T) {
	stubTufWithFixture(t)
	tests := []struct {
		name      string
		cosignCfg *v1beta1.Cosign
		wantErr   bool
		checkFn   func(*testing.T, interface{})
	}{
		{
			name: "key-based verifier",
			cosignCfg: &v1beta1.Cosign{
				Key: &v1beta1.Key{
					Data: testPublicKey,
				},
				CTLog: &v1beta1.CTLog{
					URL:                "https://rekor.sigstore.dev",
					InsecureIgnoreTlog: true,
				},
			},
			wantErr: false,
			checkFn: func(t *testing.T, opts interface{}) {
				checkOpts := opts.(*cosign.CheckOpts)
				assert.NotNil(t, checkOpts.SigVerifier)
				assert.Nil(t, checkOpts.RootCerts)
			},
		},
		{
			name: "keyless verifier",
			cosignCfg: &v1beta1.Cosign{
				Keyless: &v1beta1.Keyless{
					Identities: []v1beta1.Identity{
						{
							Issuer:  testIssuer,
							Subject: testSubject,
						},
					},
				},
				CTLog: &v1beta1.CTLog{
					URL:               "https://rekor.sigstore.dev",
					InsecureIgnoreSCT: true,
				},
			},
			wantErr: false,
			checkFn: func(t *testing.T, opts interface{}) {
				checkOpts := opts.(*cosign.CheckOpts)
				assert.Nil(t, checkOpts.SigVerifier)
				assert.NotNil(t, checkOpts.RootCerts)
				assert.NotEmpty(t, checkOpts.Identities)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			baseROpts, baseNOpts := baseOpts()

			opts, err := checkOptions(ctx, tt.cosignCfg, baseROpts, baseNOpts, nil)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				if tt.checkFn != nil {
					tt.checkFn(t, opts)
				}
			}
		})
	}
}

func TestCheckOptions_TSACertChain_UseSignedTimestamps(t *testing.T) {
	tests := []struct {
		name             string
		tsaCertChain     string
		wantUseSignedTS  bool
		wantTSARootCerts bool
	}{
		{
			name:             "TSACertChain provided enables UseSignedTimestamps",
			tsaCertChain:     testTSACertChain,
			wantUseSignedTS:  true,
			wantTSARootCerts: true,
		},
		{
			name:             "empty TSACertChain does not enable UseSignedTimestamps",
			tsaCertChain:     "",
			wantUseSignedTS:  false,
			wantTSARootCerts: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			baseROpts, baseNOpts := baseOpts()

			cosignCfg := &v1beta1.Cosign{
				Key: &v1beta1.Key{
					Data: testPublicKey,
				},
				CTLog: &v1beta1.CTLog{
					URL:                "https://rekor.sigstore.dev",
					InsecureIgnoreTlog: true,
					InsecureIgnoreSCT:  true,
					TSACertChain:       tt.tsaCertChain,
				},
			}

			opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.wantUseSignedTS, opts.UseSignedTimestamps)
			if tt.wantTSARootCerts {
				assert.NotNil(t, opts.TSARootCertificates)
			} else {
				assert.Nil(t, opts.TSARootCertificates)
			}
		})
	}
}

func TestCheckOptions_Keyless_TSACertChainTrustedMaterial(t *testing.T) {
	stubTufWithFixture(t)
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Keyless: &v1beta1.Keyless{
			Identities: []v1beta1.Identity{{
				Issuer:  testIssuer,
				Subject: testSubject,
			}},
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
			InsecureIgnoreSCT:  true,
			TSACertChain:       testTSACertChain,
		},
	}

	opts, err := checkOptions(context.Background(), cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	require.NotNil(t, opts.TrustedMaterial)

	timestampingAuthorities := opts.TrustedMaterial.TimestampingAuthorities()
	require.NotEmpty(t, timestampingAuthorities)
	configuredTSA, ok := timestampingAuthorities[len(timestampingAuthorities)-1].(*root.SigstoreTimestampingAuthority)
	require.True(t, ok)
	require.Len(t, opts.TSARootCertificates, 1)
	assert.True(t, configuredTSA.Root.Equal(opts.TSARootCertificates[0]))
}

func TestCheckOptions_KeyBased_AirGapped(t *testing.T) {
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Key: &v1beta1.Key{
			Data: testPublicKey,
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
			InsecureIgnoreSCT:  true,
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.NotNil(t, opts)
	assert.NotNil(t, opts.SigVerifier)
	assert.True(t, opts.IgnoreTlog)
	assert.True(t, opts.IgnoreSCT)
	assert.Nil(t, opts.RekorClient)
	assert.Nil(t, opts.RekorPubKeys)
	assert.Nil(t, opts.CTLogPubKeys)
	assert.Nil(t, opts.TrustedMaterial)
}

// TestCheckOptions_Keyless_InsecureIgnoreTlog_NoURL reproduces the reported
// bug: a keyless attestor backed by a private Sigstore deployment (e.g.
// GitHub Actions' fulcio.githubapp.com) that sets insecureIgnoreTlog: true
// without a Rekor URL must not fail policy evaluation before verification
// can proceed.
func TestCheckOptions_Keyless_InsecureIgnoreTlog_NoURL(t *testing.T) {
	stubTufWithFixture(t)
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Keyless: &v1beta1.Keyless{
			Identities: []v1beta1.Identity{
				{
					Issuer:  testIssuer,
					Subject: testSubject,
				},
			},
		},
		CTLog: &v1beta1.CTLog{
			InsecureIgnoreTlog: true,
			InsecureIgnoreSCT:  true,
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.NotNil(t, opts)
	assert.True(t, opts.IgnoreTlog)
	assert.True(t, opts.IgnoreSCT)
	assert.Nil(t, opts.RekorClient)
	assert.Nil(t, opts.RekorPubKeys)
	assert.Nil(t, opts.CTLogPubKeys)
}

// TestCheckOptions_FallbackViaInitTUFAndFetch verifies that checkOptions
// works end-to-end when individual TUF targets are missing, with fallback
// to trusted_root.json through initTUFAndFetch.
func TestCheckOptions_FallbackViaInitTUFAndFetch(t *testing.T) {
	stubTufWithFixture(t)
	ctx := context.TODO()
	baseROpts, baseNOpts := baseOpts()

	cosignCfg := &v1beta1.Cosign{
		Keyless: &v1beta1.Keyless{
			Identities: []v1beta1.Identity{
				{
					Issuer:  testIssuer,
					Subject: testSubject,
				},
			},
		},
		CTLog: &v1beta1.CTLog{
			URL:               "https://rekor.sigstore.dev",
			InsecureIgnoreSCT: true,
		},
	}

	opts, err := checkOptions(ctx, cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.NotNil(t, opts)
	assert.NotNil(t, opts.RootCerts)
	assert.NotNil(t, opts.RekorPubKeys)
	assert.NotNil(t, opts.TrustedMaterial)
}

func TestApplyAdditionalExtensions(t *testing.T) {
	t.Run("maps names and OIDs onto check options", func(t *testing.T) {
		opts := &cosign.CheckOpts{}
		err := applyAdditionalExtensions(opts, map[string]string{
			"githubWorkflowTrigger":                      "push",
			cosign.CertExtensionGithubWorkflowSha:        "abc123",
			"githubWorkflowName":                         "release",
			cosign.CertExtensionGithubWorkflowRepository: "kyverno/kyverno",
			"githubWorkflowRef":                          "refs/heads/main",
		})
		require.NoError(t, err)
		assert.Equal(t, "push", opts.CertGithubWorkflowTrigger)
		assert.Equal(t, "abc123", opts.CertGithubWorkflowSha)
		assert.Equal(t, "release", opts.CertGithubWorkflowName)
		assert.Equal(t, "kyverno/kyverno", opts.CertGithubWorkflowRepository)
		assert.Equal(t, "refs/heads/main", opts.CertGithubWorkflowRef)
	})
	t.Run("nil map is a no-op", func(t *testing.T) {
		opts := &cosign.CheckOpts{}
		require.NoError(t, applyAdditionalExtensions(opts, nil))
		assert.Equal(t, cosign.CheckOpts{}, *opts)
	})
	t.Run("unknown key is rejected", func(t *testing.T) {
		err := applyAdditionalExtensions(&cosign.CheckOpts{}, map[string]string{"bogus": "x"})
		require.ErrorContains(t, err, "invalid certificate extension")
	})
	t.Run("oidc issuer is rejected", func(t *testing.T) {
		err := applyAdditionalExtensions(&cosign.CheckOpts{}, map[string]string{"oidcIssuer": "x"})
		require.ErrorContains(t, err, "identities")
	})
	t.Run("fulcio v2 extensions are accepted by OID and name without touching check options", func(t *testing.T) {
		opts := &cosign.CheckOpts{}
		err := applyAdditionalExtensions(opts, map[string]string{
			"sourceRepositoryURI":      "https://github.com/kyverno/kyverno",
			"1.3.6.1.4.1.57264.1.11":   "github-hosted",
			"githubWorkflowRepository": "kyverno/kyverno",
		})
		require.NoError(t, err)
		assert.Equal(t, cosign.CheckOpts{CertGithubWorkflowRepository: "kyverno/kyverno"}, *opts)
	})
}

func TestCanonicalExtensionOID_FulcioV2(t *testing.T) {
	t.Parallel()
	names := map[string]string{
		"1.3.6.1.4.1.57264.1.9":  "buildSignerURI",
		"1.3.6.1.4.1.57264.1.10": "buildSignerDigest",
		"1.3.6.1.4.1.57264.1.11": "runnerEnvironment",
		"1.3.6.1.4.1.57264.1.12": "sourceRepositoryURI",
		"1.3.6.1.4.1.57264.1.13": "sourceRepositoryDigest",
		"1.3.6.1.4.1.57264.1.14": "sourceRepositoryRef",
		"1.3.6.1.4.1.57264.1.15": "sourceRepositoryIdentifier",
		"1.3.6.1.4.1.57264.1.16": "sourceRepositoryOwnerURI",
		"1.3.6.1.4.1.57264.1.17": "sourceRepositoryOwnerIdentifier",
		"1.3.6.1.4.1.57264.1.18": "buildConfigURI",
		"1.3.6.1.4.1.57264.1.19": "buildConfigDigest",
		"1.3.6.1.4.1.57264.1.20": "buildTrigger",
		"1.3.6.1.4.1.57264.1.21": "runInvocationURI",
		"1.3.6.1.4.1.57264.1.22": "sourceRepositoryVisibilityAtSigning",
	}
	require.Len(t, fulcioV2Extensions, len(names))
	for oid, name := range names {
		got, ok := canonicalExtensionOID(oid)
		assert.True(t, ok, oid)
		assert.Equal(t, oid, got)
		got, ok = canonicalExtensionOID(name)
		assert.True(t, ok, name)
		assert.Equal(t, oid, got)
		assert.Equal(t, name, extensionName(oid))
	}
	for _, key := range []string{"1.3.6.1.4.1.57264.1.8", "issuer", "issuerV2"} {
		got, ok := canonicalExtensionOID(key)
		assert.True(t, ok, key)
		assert.Equal(t, "1.3.6.1.4.1.57264.1.8", got)
	}
	for _, key := range []string{"1.3.6.1.4.1.57264.1.7", "1.3.6.1.4.1.57264.1.23", "1.3.6.1.4.1.57264.1", "SourceRepositoryURI", "bogus", ""} {
		_, ok := canonicalExtensionOID(key)
		assert.False(t, ok, key)
	}
}

func TestRequiredFulcioV2Extensions(t *testing.T) {
	t.Parallel()
	t.Run("collects v2 extensions keyed by OID and leaves v1 to cosign", func(t *testing.T) {
		t.Parallel()
		required, err := requiredFulcioV2Extensions(map[string]string{
			"sourceRepositoryURI":                 "https://github.com/kyverno/kyverno",
			"1.3.6.1.4.1.57264.1.11":              "github-hosted",
			"githubWorkflowRepository":            "kyverno/kyverno",
			cosign.CertExtensionGithubWorkflowRef: "refs/heads/main",
		})
		require.NoError(t, err)
		assert.Equal(t, requiredExtensions{
			"1.3.6.1.4.1.57264.1.12": "https://github.com/kyverno/kyverno",
			"1.3.6.1.4.1.57264.1.11": "github-hosted",
		}, required)
	})
	t.Run("nil when nothing or only v1 is requested", func(t *testing.T) {
		t.Parallel()
		required, err := requiredFulcioV2Extensions(nil)
		require.NoError(t, err)
		assert.Nil(t, required)
		required, err = requiredFulcioV2Extensions(map[string]string{"githubWorkflowRef": "refs/heads/main"})
		require.NoError(t, err)
		assert.Nil(t, required)
	})
	t.Run("OID and name spellings collapse", func(t *testing.T) {
		t.Parallel()
		required, err := requiredFulcioV2Extensions(map[string]string{
			"runnerEnvironment":      "github-hosted",
			"1.3.6.1.4.1.57264.1.11": "github-hosted",
		})
		require.NoError(t, err)
		assert.Equal(t, requiredExtensions{"1.3.6.1.4.1.57264.1.11": "github-hosted"}, required)
	})
	t.Run("conflicting spellings are rejected", func(t *testing.T) {
		t.Parallel()
		for range 20 {
			_, err := requiredFulcioV2Extensions(map[string]string{
				"runnerEnvironment":      "github-hosted",
				"1.3.6.1.4.1.57264.1.11": "self-hosted",
			})
			require.ErrorContains(t, err, "conflicting values for certificate extension 1.3.6.1.4.1.57264.1.11 (runnerEnvironment)")
		}
	})
	t.Run("issuer spellings point at identities", func(t *testing.T) {
		t.Parallel()
		for _, key := range []string{"1.3.6.1.4.1.57264.1.8", "issuer", "issuerV2", "oidcIssuer", cosign.CertExtensionOIDCIssuer} {
			_, err := requiredFulcioV2Extensions(map[string]string{key: "https://token.actions.githubusercontent.com"})
			require.ErrorContains(t, err, "use identities issuer or issuerRegExp", key)
			require.ErrorContains(t, err, key)
		}
	})
	t.Run("unknown keys are rejected", func(t *testing.T) {
		t.Parallel()
		for _, key := range []string{"1.3.6.1.4.1.57264.1.7", "1.3.6.1.4.1.57264.1.23", "bogus"} {
			_, err := requiredFulcioV2Extensions(map[string]string{key: "x"})
			require.ErrorContains(t, err, "invalid certificate extension", key)
			require.ErrorContains(t, err, key)
		}
	})
	t.Run("empty v2 values are rejected while empty v1 values stay unconstrained", func(t *testing.T) {
		t.Parallel()
		for _, key := range []string{"runnerEnvironment", "1.3.6.1.4.1.57264.1.11"} {
			_, err := requiredFulcioV2Extensions(map[string]string{key: ""})
			require.ErrorContains(t, err, "requires a non-empty value", key)
			require.ErrorContains(t, err, key)
		}
		required, err := requiredFulcioV2Extensions(map[string]string{"githubWorkflowRef": ""})
		require.NoError(t, err)
		assert.Nil(t, required)
	})
}

func TestCheckOptions_KeylessAdditionalExtensions(t *testing.T) {
	stubTufWithFixture(t)
	baseROpts, baseNOpts := baseOpts()
	cosignCfg := &v1beta1.Cosign{
		Keyless: &v1beta1.Keyless{
			Identities:           []v1beta1.Identity{{Issuer: testIssuer, Subject: testSubject}},
			AdditionalExtensions: map[string]string{"githubWorkflowRepository": "kyverno/kyverno"},
		},
		CTLog: &v1beta1.CTLog{URL: "https://rekor.sigstore.dev", InsecureIgnoreSCT: true},
	}
	opts, err := checkOptions(context.TODO(), cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.Equal(t, "kyverno/kyverno", opts.CertGithubWorkflowRepository)
}

func TestCheckOptions_KeylessFulcioV2AdditionalExtensions(t *testing.T) {
	stubTufWithFixture(t)
	baseROpts, baseNOpts := baseOpts()
	cosignCfg := &v1beta1.Cosign{
		Keyless: &v1beta1.Keyless{
			Identities: []v1beta1.Identity{{Issuer: testIssuer, Subject: testSubject}},
			AdditionalExtensions: map[string]string{
				"sourceRepositoryURI":      "https://github.com/kyverno/kyverno",
				"githubWorkflowRepository": "kyverno/kyverno",
			},
		},
		CTLog: &v1beta1.CTLog{URL: "https://rekor.sigstore.dev", InsecureIgnoreSCT: true},
	}
	opts, err := checkOptions(context.TODO(), cosignCfg, baseROpts, baseNOpts, nil)
	require.NoError(t, err)
	assert.Equal(t, "kyverno/kyverno", opts.CertGithubWorkflowRepository)

	cosignCfg.Keyless.AdditionalExtensions["issuerV2"] = testIssuer
	_, err = checkOptions(context.TODO(), cosignCfg, baseROpts, baseNOpts, nil)
	require.ErrorContains(t, err, "use identities issuer or issuerRegExp")
}

func TestApplyAdditionalExtensions_Aliases(t *testing.T) {
	t.Run("name and OID with the same value are accepted", func(t *testing.T) {
		opts := &cosign.CheckOpts{}
		err := applyAdditionalExtensions(opts, map[string]string{
			"githubWorkflowRepository":                   "kyverno/kyverno",
			cosign.CertExtensionGithubWorkflowRepository: "kyverno/kyverno",
		})
		require.NoError(t, err)
		assert.Equal(t, "kyverno/kyverno", opts.CertGithubWorkflowRepository)
	})
	t.Run("name and OID with different values are rejected", func(t *testing.T) {
		for range 20 {
			opts := &cosign.CheckOpts{}
			err := applyAdditionalExtensions(opts, map[string]string{
				"githubWorkflowRepository":                   "kyverno/kyverno",
				cosign.CertExtensionGithubWorkflowRepository: "someone/else",
			})
			require.ErrorContains(t, err, "conflicting values")
		}
	})
	t.Run("fulcio v2 name and OID with different values are rejected", func(t *testing.T) {
		for range 20 {
			err := applyAdditionalExtensions(&cosign.CheckOpts{}, map[string]string{
				"sourceRepositoryURI":    "https://github.com/kyverno/kyverno",
				"1.3.6.1.4.1.57264.1.12": "https://github.com/someone/else",
			})
			require.ErrorContains(t, err, "conflicting values")
		}
	})
	t.Run("issuer v2 and OtherName SAN are rejected", func(t *testing.T) {
		for _, key := range []string{"1.3.6.1.4.1.57264.1.8", "issuerV2", "issuer"} {
			err := applyAdditionalExtensions(&cosign.CheckOpts{}, map[string]string{key: "x"})
			require.ErrorContains(t, err, "use identities issuer or issuerRegExp", key)
		}
		err := applyAdditionalExtensions(&cosign.CheckOpts{}, map[string]string{"1.3.6.1.4.1.57264.1.7": "x"})
		require.ErrorContains(t, err, "invalid certificate extension")
	})
}

// stubTufUnreachable makes every TUF hook fail as it would on a cluster
// without egress, and counts the attempts.
func stubTufUnreachable(t *testing.T) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	errUnreachable := fmt.Errorf("network unreachable")
	origTufInit := tufInitializeFn
	origRoot := getTrustedRootFromTUFFn
	origRekor := getRekorPubsFn
	origCTLog := getCTLogPubsFn
	origFulcio := getFulcioRootsFn
	origIntermed := getFulcioIntermedFn
	tufInitializeFn = func(context.Context, string, []byte) error {
		calls.Add(1)
		return errUnreachable
	}
	getTrustedRootFromTUFFn = func(context.Context, *v1beta1.TUF) (*root.TrustedRoot, error) {
		calls.Add(1)
		return nil, errUnreachable
	}
	getRekorPubsFn = func(context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		calls.Add(1)
		return nil, errUnreachable
	}
	getCTLogPubsFn = func(context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		calls.Add(1)
		return nil, errUnreachable
	}
	getFulcioRootsFn = func() (*x509.CertPool, error) {
		calls.Add(1)
		return nil, errUnreachable
	}
	getFulcioIntermedFn = func() (*x509.CertPool, error) {
		calls.Add(1)
		return nil, errUnreachable
	}
	t.Cleanup(func() {
		tufInitializeFn = origTufInit
		getTrustedRootFromTUFFn = origRoot
		getRekorPubsFn = origRekor
		getCTLogPubsFn = origCTLog
		getFulcioRootsFn = origFulcio
		getFulcioIntermedFn = origIntermed
	})
	return &calls
}

func trustedRootJSON(t *testing.T, tr *root.TrustedRoot) string {
	t.Helper()
	raw, err := tr.MarshalJSON()
	require.NoError(t, err)
	return string(raw)
}

func fulcioRootsOf(tm root.TrustedMaterial) []*x509.Certificate {
	var roots []*x509.Certificate
	for _, ca := range tm.FulcioCertificateAuthorities() {
		if fca, ok := ca.(*root.FulcioCertificateAuthority); ok {
			roots = append(roots, fca.Root)
		}
	}
	return roots
}

// TestCheckOptions_InlineTrustedRoot_SkipsTUF covers #17883: an attestor with
// an inline trustedRoot must build its options from that root alone, without
// contacting the TUF repository, for every verifier and CTLog combination.
func TestCheckOptions_InlineTrustedRoot_SkipsTUF(t *testing.T) {
	githubJSON, err := os.ReadFile("testdata/github-trusted-root.json")
	require.NoError(t, err)
	githubRoot, err := root.NewTrustedRootFromJSON(githubJSON)
	require.NoError(t, err)
	fullRoot := newTestTrustedRoot(t)

	keyless := &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: testIssuer, Subject: testSubject}}}
	tests := []struct {
		name      string
		root      *root.TrustedRoot
		cosignCfg v1beta1.Cosign
		checkFn   func(t *testing.T, opts *cosign.CheckOpts)
	}{
		{
			// GitHub's private Sigstore instance: Fulcio and TSA, no logs.
			name: "keyless, logs ignored, root without logs",
			root: githubRoot,
			cosignCfg: v1beta1.Cosign{
				Keyless: keyless,
				CTLog:   &v1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true},
			},
			checkFn: func(t *testing.T, opts *cosign.CheckOpts) {
				assert.True(t, opts.IgnoreTlog)
				assert.True(t, opts.IgnoreSCT)
				assert.Nil(t, opts.RekorClient)
				assert.Nil(t, opts.RekorPubKeys)
				assert.Nil(t, opts.CTLogPubKeys)
				assert.Len(t, opts.TrustedMaterial.TimestampingAuthorities(), len(githubRoot.TimestampingAuthorities()))
			},
		},
		{
			name:      "keyless, no ctlog config, log keys from the inline root",
			root:      fullRoot,
			cosignCfg: v1beta1.Cosign{Keyless: keyless},
			checkFn: func(t *testing.T, opts *cosign.CheckOpts) {
				assert.NotNil(t, opts.RootCerts)
				assert.NotNil(t, opts.RekorPubKeys)
				assert.NotNil(t, opts.CTLogPubKeys)
				assert.Nil(t, opts.RekorClient)
				assert.True(t, opts.Offline)
			},
		},
		{
			name: "keyless, tlog and SCT checks enabled with a Rekor URL",
			root: fullRoot,
			cosignCfg: v1beta1.Cosign{
				Keyless: keyless,
				CTLog:   &v1beta1.CTLog{URL: "https://rekor.example.com"},
			},
			checkFn: func(t *testing.T, opts *cosign.CheckOpts) {
				assert.False(t, opts.IgnoreTlog)
				assert.False(t, opts.IgnoreSCT)
				assert.NotNil(t, opts.RekorClient)
				assert.NotNil(t, opts.RekorPubKeys)
				assert.NotNil(t, opts.CTLogPubKeys)
			},
		},
		{
			name: "keyless, tuf also configured, inline root takes precedence",
			root: githubRoot,
			cosignCfg: v1beta1.Cosign{
				Keyless: keyless,
				CTLog:   &v1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true},
				TUF:     &v1beta1.TUF{Mirror: "https://tuf.example.com"},
			},
			checkFn: func(t *testing.T, opts *cosign.CheckOpts) {
				tr, ok := opts.TrustedMaterial.(*root.TrustedRoot)
				require.True(t, ok, "TrustedMaterial must be the inline trusted root, got %T", opts.TrustedMaterial)
				assert.JSONEq(t, trustedRootJSON(t, githubRoot), trustedRootJSON(t, tr))
			},
		},
		{
			name: "keyless, TSA chain wraps the inline root",
			root: fullRoot,
			cosignCfg: v1beta1.Cosign{
				Keyless: keyless,
				CTLog:   &v1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true, TSACertChain: testTSACertChain},
			},
			checkFn: func(t *testing.T, opts *cosign.CheckOpts) {
				assert.IsType(t, root.TrustedMaterialCollection{}, opts.TrustedMaterial)
				assert.NotNil(t, opts.RootCerts)
				assert.True(t, opts.UseSignedTimestamps)
			},
		},
		{
			name: "key, tlog enabled",
			root: fullRoot,
			cosignCfg: v1beta1.Cosign{
				Key:   &v1beta1.Key{Data: testPublicKey},
				CTLog: &v1beta1.CTLog{URL: "https://rekor.example.com", InsecureIgnoreSCT: true},
			},
			checkFn: func(t *testing.T, opts *cosign.CheckOpts) {
				assert.NotNil(t, opts.SigVerifier)
				assert.NotNil(t, opts.RekorClient)
				assert.NotNil(t, opts.RekorPubKeys)
			},
		},
		{
			// Only keyless attestors are checked for missing logs up front; a
			// key attestor is refused at verification instead.
			name:      "key, tlog enabled, root without tlogs is not a configuration error",
			root:      githubRoot,
			cosignCfg: v1beta1.Cosign{Key: &v1beta1.Key{Data: testPublicKey}},
			checkFn: func(t *testing.T, opts *cosign.CheckOpts) {
				assert.NotNil(t, opts.SigVerifier)
				assert.False(t, opts.IgnoreTlog)
				assert.Nil(t, opts.RekorPubKeys)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tufCalls := stubTufUnreachable(t)
			baseROpts, baseNOpts := baseOpts()
			att := tt.cosignCfg
			att.TrustedRoot = &v1beta1.StringOrExpression{Value: trustedRootJSON(t, tt.root)}

			opts, err := checkOptions(context.TODO(), &att, baseROpts, baseNOpts, nil)
			require.NoError(t, err)
			assert.Zero(t, tufCalls.Load(), "TUF must not be contacted when an inline trusted root is set")
			require.NotNil(t, opts.TrustedMaterial)
			assert.Equal(t, fulcioRootsOf(tt.root), fulcioRootsOf(opts.TrustedMaterial))
			if tt.checkFn != nil {
				tt.checkFn(t, opts)
			}
		})
	}
}

func TestCheckOptions_InlineTrustedRoot_Invalid(t *testing.T) {
	tufCalls := stubTufUnreachable(t)
	baseROpts, baseNOpts := baseOpts()
	att := &v1beta1.Cosign{
		Keyless:     &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: testIssuer, Subject: testSubject}}},
		CTLog:       &v1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true},
		TrustedRoot: &v1beta1.StringOrExpression{Value: "not-json"},
	}

	_, err := checkOptions(context.TODO(), att, baseROpts, baseNOpts, nil)
	require.ErrorContains(t, err, "parsing inline trustedRoot JSON")
	assert.Zero(t, tufCalls.Load())
}

// TestCheckOptions_InlineTrustedRoot_MissingLogs covers keyless attestors that
// require a transparency log or an SCT the inline trusted root cannot verify:
// they are configuration errors, not a silent TUF fallback.
func TestCheckOptions_InlineTrustedRoot_MissingLogs(t *testing.T) {
	githubJSON, err := os.ReadFile("testdata/github-trusted-root.json")
	require.NoError(t, err)
	const mediaTypeOnly = `{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1"}`
	const noTlog = "has no usable transparency log"
	const noCTLog = "has no usable CT log"

	keyless := &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: testIssuer, Subject: testSubject}}}
	tests := []struct {
		name        string
		root        string
		ctlog       *v1beta1.CTLog
		errContains string
	}{
		{
			name:        "no ctlog config, root without tlogs",
			root:        string(githubJSON),
			errContains: noTlog,
		},
		{
			name:        "tlog required with a Rekor URL, root without tlogs",
			root:        string(githubJSON),
			ctlog:       &v1beta1.CTLog{URL: "https://rekor.example.com", InsecureIgnoreSCT: true},
			errContains: noTlog,
		},
		{
			name:        "tlog required, an explicit Rekor key does not replace the root's tlogs",
			root:        string(githubJSON),
			ctlog:       &v1beta1.CTLog{URL: "https://rekor.example.com", RekorPubKey: testPublicKey, InsecureIgnoreSCT: true},
			errContains: noTlog,
		},
		{
			name:        "SCT required, root without CT logs",
			root:        string(githubJSON),
			ctlog:       &v1beta1.CTLog{InsecureIgnoreTlog: true},
			errContains: noCTLog,
		},
		{
			name:        "SCT required, an explicit CT log key does not replace the root's CT logs",
			root:        string(githubJSON),
			ctlog:       &v1beta1.CTLog{InsecureIgnoreTlog: true, CTLogPubKey: testPublicKey},
			errContains: noCTLog,
		},
		{
			name:        "mediaType-only root, tlog required",
			root:        mediaTypeOnly,
			ctlog:       &v1beta1.CTLog{URL: "https://rekor.example.com", InsecureIgnoreSCT: true},
			errContains: noTlog,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tufCalls := stubTufUnreachable(t)
			baseROpts, baseNOpts := baseOpts()
			att := &v1beta1.Cosign{
				Keyless:     keyless,
				CTLog:       tt.ctlog,
				TrustedRoot: &v1beta1.StringOrExpression{Value: tt.root},
			}

			_, err := checkOptions(context.TODO(), att, baseROpts, baseNOpts, nil)
			require.ErrorContains(t, err, tt.errContains)
			assert.NotContains(t, err.Error(), "TUF")
			assert.Zero(t, tufCalls.Load())
		})
	}
}

// TestCheckOptions_NoInlineTrustedRoot_UsesTUF pins the unchanged behaviour:
// without an inline trusted root, keyless verification still needs TUF.
func TestCheckOptions_NoInlineTrustedRoot_UsesTUF(t *testing.T) {
	tests := []struct {
		name        string
		trustedRoot *v1beta1.StringOrExpression
	}{
		{name: "nil trustedRoot", trustedRoot: nil},
		{name: "empty trustedRoot", trustedRoot: &v1beta1.StringOrExpression{Value: ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tufCalls := stubTufUnreachable(t)
			baseROpts, baseNOpts := baseOpts()
			att := &v1beta1.Cosign{
				Keyless:     &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: testIssuer, Subject: testSubject}}},
				CTLog:       &v1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true},
				TrustedRoot: tt.trustedRoot,
			}

			_, err := checkOptions(context.TODO(), att, baseROpts, baseNOpts, nil)
			require.ErrorContains(t, err, "failed to initialize TUF client")
			assert.NotZero(t, tufCalls.Load())
		})
	}
}
