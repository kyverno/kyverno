package cosign

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/test/integration/framework/imagetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireReferrersUnavailable checks that a verification that failed while the
// referrers API was down says so, and keeps the registry status in the error chain.
func requireReferrersUnavailable(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sigstore bundle referrers could not be read")
	var terr *transport.Error
	require.True(t, errors.As(err, &terr), "the registry error must stay in the chain, got: %v", err)
	assert.Equal(t, http.StatusServiceUnavailable, terr.StatusCode)
}

// Test_V3Bundle_ReferrersUnavailable_ReportsFetchError covers a registry whose
// referrers API fails while the image is verified. The bundle cannot be read, so
// verification fails, but the error must name the registry failure and not only
// "no signatures found", which reads like a verdict on a correctly signed image.
func Test_V3Bundle_ReferrersUnavailable_ReportsFetchError(t *testing.T) {
	reg := imagetest.NewRegistry(t)
	subject := pushSubject(t, reg.Repo, "subject")
	img := fetchTestImage(t, reg.Repo.Tag("subject").String())

	bundleJSON, pubPEM := signV3Bundle(t, subject.Digest.Hex, "https://example.com/predicate")
	pushReferrer(t, reg.Repo, subject, bundleJSON, testBundleMediaType, testBundleMediaType)

	v := NewVerifier(nil, logr.Discard())
	attestor := &v1beta1.Attestor{Name: "test", Cosign: keyAttestorFor(pubPEM)}

	reg.FailReferrers.Store(true)
	requireReferrersUnavailable(t, v.VerifyImageSignature(context.TODO(), img, attestor))

	reg.FailReferrers.Store(false)
	require.NoError(t, v.VerifyImageSignature(context.TODO(), img, attestor), "the image verifies once the registry recovers")
}

// Test_V3Bundle_ReferrersUnavailable_AttestationReportsFetchError is the same
// case on the attestation path, which reads the referrers the same way.
func Test_V3Bundle_ReferrersUnavailable_AttestationReportsFetchError(t *testing.T) {
	reg := imagetest.NewRegistry(t)
	subject := pushSubject(t, reg.Repo, "subject")
	img := fetchTestImage(t, reg.Repo.Tag("subject").String())

	predicateType := "https://example.com/predicate"
	bundleJSON, pubPEM := signV3Bundle(t, subject.Digest.Hex, predicateType)
	pushReferrer(t, reg.Repo, subject, bundleJSON, testBundleMediaType, testBundleMediaType)

	v := NewVerifier(nil, logr.Discard())
	attestor := &v1beta1.Attestor{Name: "test", Cosign: keyAttestorFor(pubPEM)}
	attestation := &v1beta1.Attestation{Name: "test", InToto: &v1beta1.InToto{Type: predicateType}}

	reg.FailReferrers.Store(true)
	requireReferrersUnavailable(t, v.VerifyAttestationSignature(context.TODO(), img, attestation, attestor))

	reg.FailReferrers.Store(false)
	require.NoError(t, v.VerifyAttestationSignature(context.TODO(), img, attestation, attestor), "the attestation verifies once the registry recovers")
}

// Test_V3Bundle_BundleLayerUnavailable_ReportsFetchError covers a registry that
// lists the referrers but fails while the bundle layer is downloaded: the read
// error must be reported like a failed referrers lookup.
func Test_V3Bundle_BundleLayerUnavailable_ReportsFetchError(t *testing.T) {
	reg := imagetest.NewRegistry(t)
	subject := pushSubject(t, reg.Repo, "subject")
	img := fetchTestImage(t, reg.Repo.Tag("subject").String())

	bundleJSON, pubPEM := signV3Bundle(t, subject.Digest.Hex, "https://example.com/predicate")
	pushReferrer(t, reg.Repo, subject, bundleJSON, testBundleMediaType, testBundleMediaType)

	v := NewVerifier(nil, logr.Discard())
	attestor := &v1beta1.Attestor{Name: "test", Cosign: keyAttestorFor(pubPEM)}

	reg.FailBlobs.Store(true)
	requireReferrersUnavailable(t, v.VerifyImageSignature(context.TODO(), img, attestor))

	reg.FailBlobs.Store(false)
	require.NoError(t, v.VerifyImageSignature(context.TODO(), img, attestor), "the image verifies once the registry recovers")
}

// Test_V2SignedImage_ReferrersUnavailable_StillVerifies checks that a fetch
// error is only reported on failure: an image signed with a legacy .sig tag
// verifies while the referrers API is down, and its verification stays a success.
func Test_V2SignedImage_ReferrersUnavailable_StillVerifies(t *testing.T) {
	reg := imagetest.NewRegistry(t)
	pushSubject(t, reg.Repo, "subject")
	pubPEM := signV2(t, reg.Repo, "subject")
	img := fetchTestImage(t, reg.Repo.Tag("subject").String())

	v := NewVerifier(nil, logr.Discard())
	attestor := &v1beta1.Attestor{Name: "test", Cosign: keyAttestorFor(pubPEM)}

	reg.FailReferrers.Store(true)
	require.NoError(t, v.VerifyImageSignature(context.TODO(), img, attestor))
}

// Test_UnsignedImage_ReportsNoFetchError keeps the deterministic case
// deterministic: an image with no signatures and a healthy registry fails
// without any fetch error attached.
func Test_UnsignedImage_ReportsNoFetchError(t *testing.T) {
	reg := imagetest.NewRegistry(t)
	pushSubject(t, reg.Repo, "subject")
	img := fetchTestImage(t, reg.Repo.Tag("subject").String())

	v := NewVerifier(nil, logr.Discard())
	attestor := &v1beta1.Attestor{Name: "test", Cosign: keyAttestorFor(otherPublicKey(t))}

	err := v.VerifyImageSignature(context.TODO(), img, attestor)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "could not be read")
}

// Test_MalformedBundleLayer_IsNotAFetchError keeps a layer that was downloaded
// but cannot be decompressed out of the fetch errors: no retry fixes it, so the
// failure stays deterministic.
func Test_MalformedBundleLayer_IsNotAFetchError(t *testing.T) {
	reg := imagetest.NewRegistry(t)
	subject := pushSubject(t, reg.Repo, "subject")
	img := fetchTestImage(t, reg.Repo.Tag("subject").String())
	// gzip magic followed by a body that is not a gzip stream
	pushReferrer(t, reg.Repo, subject, []byte("\x1f\x8b\x08\x00not a gzip stream"), testBundleMediaType, testBundleMediaType)

	v := NewVerifier(nil, logr.Discard())
	attestor := &v1beta1.Attestor{Name: "test", Cosign: keyAttestorFor(otherPublicKey(t))}

	err := v.VerifyImageSignature(context.TODO(), img, attestor)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "could not be read")
}

// Test_V3Bundle_BundleLayerTruncated_ReportsFetchError covers a registry that
// cuts the bundle layer download short: the short read is a fetch error, kept
// as io.ErrUnexpectedEOF in the chain, and the image verifies once the full
// body is served again. Test_MalformedBundleLayer_IsNotAFetchError is the
// deterministic control.
func Test_V3Bundle_BundleLayerTruncated_ReportsFetchError(t *testing.T) {
	reg := imagetest.NewRegistry(t)
	subject := pushSubject(t, reg.Repo, "subject")
	img := fetchTestImage(t, reg.Repo.Tag("subject").String())

	bundleJSON, pubPEM := signV3Bundle(t, subject.Digest.Hex, "https://example.com/predicate")
	pushReferrer(t, reg.Repo, subject, bundleJSON, testBundleMediaType, testBundleMediaType)

	v := NewVerifier(nil, logr.Discard())
	attestor := &v1beta1.Attestor{Name: "test", Cosign: keyAttestorFor(pubPEM)}

	reg.TruncateBlobs.Store(true)
	err := v.VerifyImageSignature(context.TODO(), img, attestor)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sigstore bundle referrers could not be read")
	assert.True(t, errors.Is(err, io.ErrUnexpectedEOF), "the short read must stay in the chain, got: %v", err)

	reg.TruncateBlobs.Store(false)
	require.NoError(t, v.VerifyImageSignature(context.TODO(), img, attestor), "the image verifies once the full body is served")
}

// Test_TruncatedGzipBundle_IsNotAFetchError publishes, in full and with its
// correct digest, a valid gzip bundle whose eight-byte trailer was cut off. The
// decoder reports io.ErrUnexpectedEOF for it as it does for a download cut
// short, but every byte was served, so the failure must stay deterministic and
// not be reported as a fetch error.
func Test_TruncatedGzipBundle_IsNotAFetchError(t *testing.T) {
	reg := imagetest.NewRegistry(t)
	subject := pushSubject(t, reg.Repo, "subject")
	img := fetchTestImage(t, reg.Repo.Tag("subject").String())

	bundleJSON, pubPEM := signV3Bundle(t, subject.Digest.Hex, "https://example.com/predicate")
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write(bundleJSON)
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	truncated := buf.Bytes()[:buf.Len()-8]
	pushReferrer(t, reg.Repo, subject, truncated, testBundleMediaType, testBundleMediaType)

	v := NewVerifier(nil, logr.Discard())
	attestor := &v1beta1.Attestor{Name: "test", Cosign: keyAttestorFor(pubPEM)}

	err = v.VerifyImageSignature(context.TODO(), img, attestor)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "could not be read")
	assert.False(t, errors.Is(err, io.ErrUnexpectedEOF), "a decoder EOF on a complete body is not a fetch error, got: %v", err)
}
