package imageverify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	amd64Payload = `{"signed":true,"arch":"amd64"}`
	arm64Payload = `{"signed":true,"arch":"arm64"}`
)

func Test_cached_failure_keeps_reason_and_skips_registry(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], amd64Payload)
	it.image = it.repo.Digest(it.index.String()).String()
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0), imageverifycache.WithNegativeTTLDuration(time.Minute))
	require.NoError(t, err)

	require.Equal(t, int64(0), it.verifyAttestations(it.runtimeWithCache(t, cache)))
	calls := it.notary.calls

	second := it.runtimeWithCache(t, cache)
	require.Equal(t, int64(0), it.verifyAttestations(second))
	assert.Equal(t, calls, it.notary.calls, "a recent failure is not retried")
	diagnostics := strings.Join(second.diagnostics.entries, "\n")
	assert.Contains(t, diagnostics, "platform image "+it.children[1].Digest.String())
}

func (it *indexTest) indexDescriptor(t *testing.T) gcrv1.Descriptor {
	t.Helper()
	desc, err := remote.Head(it.repo.Digest(it.index.String()))
	require.NoError(t, err)
	return *desc
}

func (it *indexTest) runtimeWithCache(t *testing.T, cache imageverifycache.Client) *IvFuncs {
	t.Helper()
	imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
	require.NoError(t, err)
	ctx := toggle.NewContext(context.Background(), indexChildrenToggles{enabled: true})
	return NewRuntimeForPolicy(ctx, it.base, imgCtx, cache, NewImageVerificationResults(), nil, "").functions
}

// nameRefRecorder records the reference each image signature check was given.
type nameRefRecorder struct {
	*signedDigests
	refs []string
}

func (r *nameRefRecorder) VerifyImageSignature(ctx context.Context, img *imagedataloader.ImageData, certs, tsaCerts string) error {
	r.mu.Lock()
	r.refs = append(r.refs, img.NameRef().String())
	r.mu.Unlock()
	return r.signedDigests.VerifyImageSignature(ctx, img, certs, tsaCerts)
}

// The cosign verifier resolves the reference it's given, so a tag must reach
// it as the digest the cache key was resolved to. Otherwise a tag that moves
// between the two reads is verified at one digest and cached under another.
func Test_tag_is_verified_at_the_cached_digest(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.notary.digest[it.index.String()] = true
	recorder := &nameRefRecorder{signedDigests: it.notary}
	it.base.notaryVerifier = recorder
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(100), imageverifycache.WithTTLDuration(time.Minute))
	require.NoError(t, err)

	require.Equal(t, int64(1), it.verifySignatures(it.runtimeWithCache(t, cache)))
	require.NotEmpty(t, recorder.refs)
	for _, ref := range recorder.refs {
		assert.True(t, strings.HasSuffix(ref, "@"+it.index.String()), "verifier got %s, not the resolved digest", ref)
	}
}

// On a cache hit for a tag, Kyverno resolves the tag and doesn't fetch the
// digest-pinned image.
func Test_cache_hit_fetches_tag_only(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	digestGets := 0
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/sha256:") {
			mu.Lock()
			digestGets++
			mu.Unlock()
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/app")
	require.NoError(t, err)
	img, err := random.Image(64, 1)
	require.NoError(t, err)
	require.NoError(t, remote.Write(repo.Tag("v1"), img))
	digest, err := img.Digest()
	require.NoError(t, err)

	it := &indexTest{repo: repo, image: repo.Tag("v1").String(), notary: &signedDigests{digest: map[string]bool{digest.String(): true}}}
	it.attestors = []v1beta1.Attestor{{Name: "notary", Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "cert"}}}}
	pol := &v1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cache-hit"}, Spec: v1beta1.ImageValidatingPolicySpec{Attestors: it.attestors}}
	it.base = &IvFuncs{Adapter: types.DefaultTypeAdapter, logger: logr.Discard(), policy: pol, attestationList: attestationMap(pol), notaryVerifier: it.notary}
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(100), imageverifycache.WithTTLDuration(time.Minute))
	require.NoError(t, err)

	require.Equal(t, int64(1), it.verifySignatures(it.runtimeWithCache(t, cache)))
	mu.Lock()
	digestGets = 0
	mu.Unlock()
	require.Equal(t, int64(1), it.verifySignatures(it.runtimeWithCache(t, cache)))
	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, digestGets, "a cache hit doesn't fetch the digest-pinned image")
}

// A failure cached with the multi-arch fallback off isn't reused with it on:
// the platform images can verify where the index alone failed.
func Test_negative_cache_scoped_to_multi_arch_fallback(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], `{"signed":true}`)
	it.attach(t, it.children[1], `{"signed":true}`)
	it.image = it.repo.Digest(it.index.String()).String()
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0), imageverifycache.WithNegativeTTLDuration(time.Minute))
	require.NoError(t, err)
	runtime := func(enabled bool) *IvFuncs {
		imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
		require.NoError(t, err)
		ctx := toggle.NewContext(context.Background(), indexChildrenToggles{enabled: enabled})
		return NewRuntimeForPolicy(ctx, it.base, imgCtx, cache, NewImageVerificationResults(), nil, "").functions
	}

	require.Equal(t, int64(0), it.verifyAttestations(runtime(false)), "the index alone has no SBOM")
	offScope, ok := negativeCacheScope(nil, it.base.policy, "", false)
	require.True(t, ok)
	found, _, _, err := cache.GetNegative(it.image, it.attestors, &it.base.policy.GetSpec().Attestations[0], offScope)
	require.NoError(t, err)
	require.True(t, found, "the failure with the fallback off is cached")
	calls := it.notary.calls
	require.Equal(t, int64(0), it.verifyAttestations(runtime(false)))
	require.Equal(t, calls, it.notary.calls, "another request with the fallback off reuses the cached failure")

	assert.Equal(t, int64(1), it.verifyAttestations(runtime(true)), "the cached failure without the fallback isn't reused")
}

// A success reached only through the platform images is cached for requests
// with the multi-arch fallback on, and isn't reused with it off.
func Test_positive_cache_scoped_to_multi_arch_fallback(t *testing.T) {
	t.Parallel()
	newRuntime := func(it *indexTest, cache imageverifycache.Client, enabled bool) *IvFuncs {
		imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
		require.NoError(t, err)
		ctx := toggle.NewContext(context.Background(), indexChildrenToggles{enabled: enabled})
		return NewRuntimeForPolicy(ctx, it.base, imgCtx, cache, NewImageVerificationResults(), nil, "").functions
	}
	newCache := func() imageverifycache.Client {
		cache, err := imageverifycache.New(imageverifycache.WithMaxSize(1000), imageverifycache.WithTTLDuration(time.Minute))
		require.NoError(t, err)
		return cache
	}

	t.Run("attestations", func(t *testing.T) {
		t.Parallel()
		it := newIndexTest(t, false)
		it.attach(t, it.children[0], `{"signed":true}`)
		it.attach(t, it.children[1], `{"signed":true}`)
		it.image = it.repo.Digest(it.index.String()).String()
		cache := newCache()
		require.Equal(t, int64(1), it.verifyAttestations(newRuntime(it, cache, true)))
		calls := it.notary.calls
		require.Equal(t, int64(1), it.verifyAttestations(newRuntime(it, cache, true)))
		require.Equal(t, calls, it.notary.calls, "a request with the fallback on reuses the cached success")
		assert.Equal(t, int64(0), it.verifyAttestations(newRuntime(it, cache, false)), "the success needs the fallback")
	})

	t.Run("signatures", func(t *testing.T) {
		t.Parallel()
		it := newIndexTest(t, false)
		it.notary.digest[it.children[0].Digest.String()] = true
		it.notary.digest[it.children[1].Digest.String()] = true
		it.image = it.repo.Digest(it.index.String()).String()
		cache := newCache()
		require.Equal(t, int64(1), it.verifySignatures(newRuntime(it, cache, true)))
		calls := it.notary.sigCalls
		require.Equal(t, int64(1), it.verifySignatures(newRuntime(it, cache, true)))
		assert.Equal(t, calls, it.notary.sigCalls, "a second request with the fallback on reuses the cached success")
		assert.Equal(t, int64(0), it.verifySignatures(newRuntime(it, cache, false)), "the success needs the fallback")
		assert.Greater(t, it.notary.sigCalls, calls, "a request with the fallback off verifies again")
	})

	t.Run("a success on the index itself is reused with the fallback off", func(t *testing.T) {
		t.Parallel()
		it := newIndexTest(t, false)
		it.attach(t, it.indexDescriptor(t), `{"signed":true}`)
		it.image = it.repo.Digest(it.index.String()).String()
		cache := newCache()
		require.Equal(t, int64(1), it.verifyAttestations(newRuntime(it, cache, true)))
		calls := it.notary.calls
		require.Equal(t, int64(1), it.verifyAttestations(newRuntime(it, cache, false)))
		assert.Equal(t, calls, it.notary.calls)
	})
}
