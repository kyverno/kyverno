package imageverify

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_isTransientVerifyError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "deterministic unsigned", err: errors.New("no matching signatures"), want: false},
		{name: "deterministic identity mismatch", err: errors.New("subject mismatch"), want: false},
		{name: "404 not found", err: &transport.Error{StatusCode: http.StatusNotFound}, want: false},
		{name: "context canceled", err: fmt.Errorf("wrapped: %w", context.Canceled), want: true},
		{name: "context deadline exceeded", err: fmt.Errorf("wrapped: %w", context.DeadlineExceeded), want: true},
		{name: "net error", err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}, want: true},
		{name: "url error", err: &url.Error{Op: "Get", URL: "https://rekor.sigstore.dev", Err: errors.New("timeout")}, want: true},
		{name: "401 unauthorized", err: &transport.Error{StatusCode: http.StatusUnauthorized}, want: true},
		{name: "403 forbidden", err: &transport.Error{StatusCode: http.StatusForbidden}, want: true},
		{name: "408 request timeout", err: &transport.Error{StatusCode: http.StatusRequestTimeout}, want: true},
		{name: "429 too many requests", err: &transport.Error{StatusCode: http.StatusTooManyRequests}, want: true},
		{name: "503 service unavailable", err: &transport.Error{StatusCode: http.StatusServiceUnavailable}, want: true},
		{name: "tuf metadata error", err: errors.New("failed to update TUF root"), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isTransientVerifyError(tt.err))
		})
	}
}

func Test_VerifyImageSignature_NegativeCache(t *testing.T) {
	digestImg := "example.com/repo@sha256:0000000000000000000000000000000000000000000000000000000000000001"
	tagImg := "example.com/repo:latest"
	attestor := v1beta1.Attestor{
		Name:   "signer",
		Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: "KEY-A"}},
	}

	newPolicy := func(ns, secret string) *v1beta1.ImageValidatingPolicy {
		var creds *v1beta1.Credentials
		if secret != "" {
			creds = &v1beta1.Credentials{Secrets: []string{secret}}
		}
		return &v1beta1.ImageValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ivpol", Namespace: ns},
			Spec:       v1beta1.ImageValidatingPolicySpec{Credentials: creds},
		}
	}

	newIvFuncs := func(t *testing.T, pol *v1beta1.ImageValidatingPolicy, imgCtx imagedataloader.ImageContext, ivCache imageverifycache.Client, verifier cosignImageVerifier) Runtime {
		t.Helper()
		f := &IvFuncs{
			Adapter:        types.DefaultTypeAdapter,
			logger:         logr.Discard(),
			policy:         pol,
			creds:          pol.GetSpec().Credentials,
			cosignVerifier: verifier,
			notaryVerifier: &negTestNotaryVerifier{},
		}
		return NewRuntimeForPolicy(context.Background(), f, imgCtx, ivCache, &ImageVerificationResults{}, nil, "")
	}

	newNegativeTestCache := func(t *testing.T) imageverifycache.Client {
		t.Helper()
		ivCache, err := imageverifycache.New(
			imageverifycache.WithMaxSize(0),
			imageverifycache.WithTTLDuration(0),
			imageverifycache.WithNegativeTTLDuration(time.Minute),
		)
		require.NoError(t, err)
		return ivCache
	}

	t.Run("caches deterministic failure on digest and replays diagnostics", func(t *testing.T) {
		ivCache := newNegativeTestCache(t)

		verifier := &negTestCosignVerifier{err: errors.New("no matching signatures")}
		imgCtx := &countingImageContext{}
		pol := newPolicy("ns-a", "")

		rt1 := newIvFuncs(t, pol, imgCtx, ivCache, verifier)
		out1 := rt1.functions.verify_image_signature_string_stringarray(types.String(digestImg), rt1.functions.NativeToValue([]v1beta1.Attestor{attestor}))
		assert.Equal(t, int64(0), out1.Value())
		assert.Equal(t, int32(1), verifier.calls.Load())
		assert.Equal(t, int32(1), imgCtx.calls.Load())

		rt2 := newIvFuncs(t, pol, imgCtx, ivCache, verifier)
		out2 := rt2.functions.verify_image_signature_string_stringarray(types.String(digestImg), rt2.functions.NativeToValue([]v1beta1.Attestor{attestor}))
		assert.Equal(t, int64(0), out2.Value())
		assert.Equal(t, int32(1), verifier.calls.Load(), "negative cache hit must skip verifier")
		assert.Equal(t, int32(1), imgCtx.calls.Load(), "negative cache hit must skip imgCtx.Get")
		assert.Contains(t, rt2.VerificationDiagnostics(), "no matching signatures", "negative cache hit must replay diagnostics")
	})

	t.Run("doesn't share a failure across image pull secrets", func(t *testing.T) {
		ivCache := newNegativeTestCache(t)
		verifier := &negTestCosignVerifier{err: errors.New("no matching signatures")}
		imgCtx := &countingImageContext{}
		pol := newPolicy("", "")
		verify := func(pullSecrets []string, namespace string) {
			f := &IvFuncs{Adapter: types.DefaultTypeAdapter, logger: logr.Discard(), policy: pol, cosignVerifier: verifier, notaryVerifier: &negTestNotaryVerifier{}}
			rt := NewRuntimeForPolicy(context.Background(), f, imgCtx, ivCache, &ImageVerificationResults{}, pullSecrets, namespace)
			out := rt.functions.verify_image_signature_string_stringarray(types.String(digestImg), rt.functions.NativeToValue([]v1beta1.Attestor{attestor}))
			assert.Equal(t, int64(0), out.Value())
		}

		verify([]string{"pull-a"}, "tenant-a")
		assert.Equal(t, int32(1), verifier.calls.Load())
		verify([]string{"pull-a"}, "tenant-a")
		assert.Equal(t, int32(1), verifier.calls.Load(), "the same pull secrets reuse the failure")
		verify([]string{"pull-b"}, "tenant-a")
		assert.Equal(t, int32(2), verifier.calls.Load(), "a different pull secret verifies again")
		verify([]string{"pull-a"}, "tenant-b")
		assert.Equal(t, int32(3), verifier.calls.Load(), "a secret of the same name in another namespace verifies again")
		verify(nil, "tenant-a")
		assert.Equal(t, int32(4), verifier.calls.Load(), "no pull secrets verifies again")
	})

	t.Run("never caches transient errors", func(t *testing.T) {
		ivCache := newNegativeTestCache(t)

		verifier := &negTestCosignVerifier{err: context.DeadlineExceeded}
		imgCtx := &countingImageContext{}
		pol := newPolicy("ns-a", "")

		rt1 := newIvFuncs(t, pol, imgCtx, ivCache, verifier)
		_ = rt1.functions.verify_image_signature_string_stringarray(types.String(digestImg), rt1.functions.NativeToValue([]v1beta1.Attestor{attestor}))
		rt2 := newIvFuncs(t, pol, imgCtx, ivCache, verifier)
		_ = rt2.functions.verify_image_signature_string_stringarray(types.String(digestImg), rt2.functions.NativeToValue([]v1beta1.Attestor{attestor}))

		assert.Equal(t, int32(2), verifier.calls.Load(), "transient error must not be negatively cached")
	})

	t.Run("never caches mutable tag references", func(t *testing.T) {
		ivCache := newNegativeTestCache(t)

		verifier := &negTestCosignVerifier{err: errors.New("no matching signatures")}
		imgCtx := &countingImageContext{}
		pol := newPolicy("ns-a", "")

		rt1 := newIvFuncs(t, pol, imgCtx, ivCache, verifier)
		_ = rt1.functions.verify_image_signature_string_stringarray(types.String(tagImg), rt1.functions.NativeToValue([]v1beta1.Attestor{attestor}))
		rt2 := newIvFuncs(t, pol, imgCtx, ivCache, verifier)
		_ = rt2.functions.verify_image_signature_string_stringarray(types.String(tagImg), rt2.functions.NativeToValue([]v1beta1.Attestor{attestor}))

		assert.Equal(t, int32(2), verifier.calls.Load(), "mutable tag must not be negatively cached")
	})

	t.Run("isolates negative cache by credential scope", func(t *testing.T) {
		ivCache := newNegativeTestCache(t)

		verifier := &negTestCosignVerifier{err: errors.New("no matching signatures")}
		imgCtx := &countingImageContext{}

		rtA := newIvFuncs(t, newPolicy("ns-a", "secret-a"), imgCtx, ivCache, verifier)
		_ = rtA.functions.verify_image_signature_string_stringarray(types.String(digestImg), rtA.functions.NativeToValue([]v1beta1.Attestor{attestor}))

		rtB := newIvFuncs(t, newPolicy("ns-b", "secret-b"), imgCtx, ivCache, verifier)
		_ = rtB.functions.verify_image_signature_string_stringarray(types.String(digestImg), rtB.functions.NativeToValue([]v1beta1.Attestor{attestor}))

		assert.Equal(t, int32(2), verifier.calls.Load(), "different credential scopes must not share negative cache")
	})

	t.Run("caches deterministic attestation failure on digest", func(t *testing.T) {
		ivCache := newNegativeTestCache(t)
		attest := v1beta1.Attestation{
			Name:   "provenance",
			InToto: &v1beta1.InToto{Type: "https://slsa.dev/provenance/v1"},
		}
		verifier := &negTestCosignVerifier{}
		imgCtx := &countingImageContext{}
		pol := newPolicy("ns-a", "")

		newAttFuncs := func() Runtime {
			f := &IvFuncs{
				Adapter:         types.DefaultTypeAdapter,
				logger:          logr.Discard(),
				policy:          pol,
				attestationList: map[string]v1beta1.Attestation{"provenance": attest},
				cosignVerifier:  verifier,
				notaryVerifier:  &negTestNotaryVerifier{},
			}
			return NewRuntimeForPolicy(context.Background(), f, imgCtx, ivCache, &ImageVerificationResults{}, nil, "")
		}

		rt1 := newAttFuncs()
		out1 := rt1.functions.verify_image_attestations_string_string_stringarray(
			types.String(digestImg),
			types.String("provenance"),
			rt1.functions.NativeToValue([]v1beta1.Attestor{attestor}),
		)
		assert.Equal(t, int64(0), out1.Value())
		assert.Equal(t, int32(1), verifier.attCalls.Load())

		rt2 := newAttFuncs()
		out2 := rt2.functions.verify_image_attestations_string_string_stringarray(
			types.String(digestImg),
			types.String("provenance"),
			rt2.functions.NativeToValue([]v1beta1.Attestor{attestor}),
		)
		assert.Equal(t, int64(0), out2.Value())
		assert.Equal(t, int32(1), verifier.attCalls.Load(), "attestation negative cache hit must skip verifier")
		assert.Contains(t, rt2.VerificationDiagnostics(), "not implemented")
	})
}

type countingImageContext struct {
	imagedataloader.ImageContext
	calls atomic.Int32
}

func (c *countingImageContext) Get(context.Context, string, []remote.Option, []name.Option) (*imagedataloader.ImageData, error) {
	c.calls.Add(1)
	return &imagedataloader.ImageData{}, nil
}

type negTestCosignVerifier struct {
	calls    atomic.Int32
	attCalls atomic.Int32
	err      error
}

func (v *negTestCosignVerifier) VerifyImageSignature(context.Context, *imagedataloader.ImageData, *v1beta1.Attestor) error {
	v.calls.Add(1)
	return v.err
}

func (v *negTestCosignVerifier) VerifyAttestationSignature(context.Context, *imagedataloader.ImageData, *v1beta1.Attestation, *v1beta1.Attestor) error {
	v.attCalls.Add(1)
	return errors.New("not implemented")
}

type negTestNotaryVerifier struct{}

func (v *negTestNotaryVerifier) VerifyImageSignature(context.Context, *imagedataloader.ImageData, string, string) error {
	return nil
}

func (v *negTestNotaryVerifier) VerifyAttestationSignature(context.Context, *imagedataloader.ImageData, string, string, string) ([]gcrv1.Descriptor, error) {
	return nil, nil
}

func Test_pullSecretScope(t *testing.T) {
	assert.Empty(t, pullSecretScope("ns", nil))
	assert.Empty(t, pullSecretScope("ns", []string{""}))
<<<<<<< HEAD
	assert.Equal(t, "ns/a,b", pullSecretScope("ns", []string{"b", "a", "b", ""}))
=======
	assert.Equal(t, "ns/b,a", pullSecretScope("ns", []string{"b", "a", "b", ""}))
	assert.NotEqual(t, pullSecretScope("ns", []string{"a", "b"}), pullSecretScope("ns", []string{"b", "a"}), "the keychains try secrets in order")
>>>>>>> f2d613f62 (fix(ivpol): scope negative verification verdicts to image pull secrets (#19374))
}

// movingTagImageContext resolves a tag to digest A on the first read and to
// digest B after that, the way a tag pushed between two registry reads would.
type movingTagImageContext struct {
	imagedataloader.ImageContext
	tag, a, b string
	tagReads  atomic.Int32
}

func (c *movingTagImageContext) Get(_ context.Context, image string, _ []remote.Option, _ []name.Option) (*imagedataloader.ImageData, error) {
	if image == c.tag {
		digest := c.a
		if c.tagReads.Add(1) > 1 {
			digest = c.b
		}
		return &imagedataloader.ImageData{Image: image, Digest: digest, ResolvedImage: c.tag + "@" + digest}, nil
	}
	_, digest, _ := strings.Cut(image, "@")
	return &imagedataloader.ImageData{Image: image, Digest: digest, ResolvedImage: image}, nil
}

// digestRecorder records the digest each image signature check was given.
type digestRecorder struct {
	negTestCosignVerifier
	mu      sync.Mutex
	digests []string
}

func (v *digestRecorder) VerifyImageSignature(_ context.Context, img *imagedataloader.ImageData, _ *v1beta1.Attestor) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.digests = append(v.digests, img.Digest)
	return nil
}

// A tag is verified at the digest its cache key resolved to, even when the
// tag moves before the image is fetched for verification.
func Test_cache_miss_verifies_cache_key_digest(t *testing.T) {
	t.Parallel()
	const (
		a = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		b = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	imgCtx := &movingTagImageContext{tag: "example.com/repo:latest", a: a, b: b}
	verifier := &digestRecorder{}
	ivCache, err := imageverifycache.New(imageverifycache.WithMaxSize(100), imageverifycache.WithTTLDuration(time.Minute))
	require.NoError(t, err)
	attestor := v1beta1.Attestor{Name: "signer", Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: "KEY-A"}}}
	pol := &v1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "moving-tag"}}
	f := &IvFuncs{Adapter: types.DefaultTypeAdapter, logger: logr.Discard(), policy: pol, cosignVerifier: verifier, notaryVerifier: &negTestNotaryVerifier{}}
	rt := NewRuntimeForPolicy(context.Background(), f, imgCtx, ivCache, &ImageVerificationResults{}, nil, "")
	out := rt.functions.verify_image_signature_string_stringarray(types.String(imgCtx.tag), rt.functions.NativeToValue([]v1beta1.Attestor{attestor}))
	require.Equal(t, int64(1), out.Value())
	assert.Equal(t, []string{a}, verifier.digests, "verification checks the digest the cache key names")
}
