package imageverify

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	amd64Payload = `{"signed":true,"arch":"amd64"}`
	arm64Payload = `{"signed":true,"arch":"arm64"}`
)

func (it *indexTest) verifyAttestationsForArch(f *IvFuncs, arch string) any {
	return f.verify_image_attestations_string_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue("sbom"), f.NativeToValue(it.attestors), f.NativeToValue(arch)).Value()
}

func (it *indexTest) payloadForArch(f *IvFuncs, arch string) any {
	return f.payload_string_string_string(f.NativeToValue(it.image), f.NativeToValue("sbom"), f.NativeToValue(arch)).Value()
}

func Test_matchesArch(t *testing.T) {
	t.Parallel()
	armv7 := gcrv1.Platform{OS: "linux", Architecture: "arm", Variant: "v7"}
	amd64 := gcrv1.Platform{OS: "linux", Architecture: "amd64"}
	tests := []struct {
		platform gcrv1.Platform
		arch     string
		want     bool
	}{
		{amd64, "amd64", true},
		{amd64, "linux/amd64", true},
		{amd64, "arm64", false},
		{amd64, "windows/amd64", false},
		{armv7, "arm", true},
		{armv7, "arm/v7", true},
		{armv7, "linux/arm/v7", true},
		{armv7, "arm/v6", false},
	}
	for _, tt := range tests {
		t.Run(tt.platform.String()+"="+tt.arch, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, matchesArch(tt.platform, tt.arch))
		})
	}
}

func Test_arch_attestation_checks_only_matching_platform(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, true)
	it.attach(t, it.children[0], amd64Payload)
	f := it.runtime(t, true)

	assert.Equal(t, int64(1), it.verifyAttestationsForArch(f, "amd64"))
	assert.Equal(t, int64(1), it.verifyAttestationsForArch(f, "linux/amd64"))
	assert.Equal(t, int64(0), it.verifyAttestationsForArch(f, "arm64"), "arm64 has no attestation")
	assert.Equal(t, int64(0), it.verifyAttestationsForArch(f, "s390x"), "no platform matches")
	assert.Equal(t, int64(0), it.verifyAttestations(f), "without arch, every platform must verify")
}

func Test_arch_attestation_on_index_covers_every_platform(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.indexDescriptor(t), `{"signed":true,"on":"index"}`)
	f := it.runtime(t, true)

	assert.Equal(t, int64(1), it.verifyAttestationsForArch(f, "arm64"))
	assert.Equal(t, map[string]any{"signed": true, "on": "index"}, it.payloadForArch(f, "arm64"))
}

func Test_arch_payload_returns_each_platform(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, true)
	it.attach(t, it.children[0], amd64Payload)
	it.attach(t, it.children[1], arm64Payload)
	f := it.runtime(t, true)

	require.Equal(t, int64(1), it.verifyAttestations(f))
	assert.Equal(t, map[string]any{"signed": true, "arch": "arm64"}, it.payloadForArch(f, "arm64"))
	assert.Equal(t, map[string]any{"signed": true, "arch": "amd64"}, it.payloadForArch(f, "amd64"))
	assertNeedsArch(t, it.extractPayload(f), "without arch")
}

func Test_arch_payload_after_cache_hit(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], amd64Payload)
	it.attach(t, it.children[1], arm64Payload)
	// the cache keeps only digest references
	it.image = it.repo.Digest(it.index.String()).String()
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0), imageverifycache.WithNegativeTTLDuration(time.Minute))
	require.NoError(t, err)

	first := it.runtimeWithCache(t, cache)
	require.Equal(t, int64(1), it.verifyAttestations(first))

	second := it.runtimeWithCache(t, cache)
	calls := it.notary.calls
	require.Equal(t, int64(1), it.verifyAttestations(second))
	assert.Equal(t, calls, it.notary.calls, "the second admission is a cache hit")
	assert.Equal(t, map[string]any{"signed": true, "arch": "arm64"}, it.payloadForArch(second, "arm64"),
		"the arm64 payload, not the cached amd64 one")
}

func Test_arch_signature(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.notary.digest[it.children[1].Digest.String()] = true
	f := it.runtime(t, true)
	sig := func(arch string) any {
		return f.verify_image_signature_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue(it.attestors), f.NativeToValue(arch)).Value()
	}
	assert.Equal(t, int64(1), sig("arm64"))
	assert.Equal(t, int64(0), sig("amd64"))
}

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

func Test_arch_overloads_compile(t *testing.T) {
	t.Parallel()
	env, err := cel.NewEnv(cel.Variable("attestors", cel.MapType(cel.StringType, cel.DynType)), Lib())
	require.NoError(t, err)
	for _, expr := range []string{
		`verifyImageSignatures("img", [attestors.a])`,
		`verifyImageSignatures("img", [attestors.a], "arm64")`,
		`verifyAttestationSignatures("img", "sbom", [attestors.a])`,
		`verifyAttestationSignatures("img", "sbom", [attestors.a], "linux/arm64")`,
		`extractPayload("img", "sbom")`,
		`extractPayload("img", "sbom", "arm/v7")`,
	} {
		_, issues := env.Compile(expr)
		assert.NoError(t, issues.Err(), expr)
	}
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

// An arch that matches several platform images, such as "amd64" for amd64/v2
// and amd64/v3, can't choose one payload, so extractPayload fails closed. A full
// platform chooses one.
func Test_arch_payload_fails_when_arch_matches_several_platforms(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	var idx gcrv1.ImageIndex = empty.Index
	for _, variant := range []string{"v2", "v3"} {
		img, err := random.Image(8, 1)
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64", Variant: variant}}})
	}
	require.NoError(t, remote.WriteIndex(it.repo.Tag("variants"), idx))
	digest, err := idx.Digest()
	require.NoError(t, err)
	it.image = it.repo.Digest(digest.String()).String()
	manifest, err := idx.IndexManifest()
	require.NoError(t, err)
	it.children = manifest.Manifests
	it.attach(t, it.children[0], `{"signed":true,"variant":"v2"}`)
	it.attach(t, it.children[1], `{"signed":true,"variant":"v3"}`)
	f := it.runtime(t, true)

	require.Equal(t, int64(1), it.verifyAttestations(f))
	assert.Contains(t, fmt.Sprint(it.payloadForArch(f, "amd64")), "matches 2 platform images")
	assert.Equal(t, map[string]any{"signed": true, "variant": "v3"}, it.payloadForArch(f, "linux/amd64/v3"))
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

// A platform image stores verified payloads by type, not by attestation. So
// extractPayload with an arch returns a platform image's payload only for an
// attestation that verified on it, never a document another attestation of the
// same type verified there.
func Test_arch_payload_needs_this_attestation_on_the_platform_image(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	pol := it.base.policy.(*v1beta1.ImageValidatingPolicy).DeepCopy()
	pol.Spec.Attestations = []v1beta1.Attestation{
		{Name: "sbom-internal", Referrer: &v1beta1.Referrer{Type: sbomType}},
		{Name: "sbom-vendor", Referrer: &v1beta1.Referrer{Type: sbomType}},
	}
	it.base.policy = pol
	it.base.attestationList = attestationMap(pol)

	it.attach(t, it.indexDescriptor(t), `{"signed":true,"by":"internal","doc":"internal"}`)
	it.attach(t, it.children[0], `{"signed":true,"by":"vendor","doc":"vendor-amd64"}`)

	f := it.runtime(t, true)
	verify := func(attestation, attestor, arch string) any {
		return f.verify_image_attestations_string_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue(attestation), f.NativeToValue([]v1beta1.Attestor{notaryAttestor(attestor)}), f.NativeToValue(arch)).Value()
	}
	extract := func(attestation string) any {
		return f.payload_string_string_string(f.NativeToValue(it.image), f.NativeToValue(attestation), f.NativeToValue("amd64")).Value()
	}
	require.Equal(t, int64(1), verify("sbom-internal", "internal", "amd64"), "internal verifies on the index")
	require.Equal(t, int64(1), verify("sbom-vendor", "vendor", "amd64"), "vendor verifies on the amd64 image")

	assert.Equal(t, map[string]any{"signed": true, "by": "vendor", "doc": "vendor-amd64"}, extract("sbom-vendor"))
	assert.Equal(t, map[string]any{"signed": true, "by": "internal", "doc": "internal"}, extract("sbom-internal"),
		"the internal attestation never verified on the amd64 image, so its payload comes from the index")
}

// When the matching platform image can't be fetched, extractPayload with an arch
// still returns the index payload of an attestation that verified on the index.
func Test_arch_payload_from_the_index_when_the_platform_image_is_missing(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.indexDescriptor(t), `{"signed":true,"on":"index"}`)
	f := it.runtime(t, true)
	require.Equal(t, int64(1), it.verifyAttestationsForArch(f, "amd64"), "the index covers amd64")

	require.NoError(t, remote.Delete(it.repo.Digest(it.children[0].Digest.String())))
	assert.Equal(t, map[string]any{"signed": true, "on": "index"}, it.payloadForArch(f, "amd64"))
}

// extractPayload with an arch returns the index payload only for an attestation
// that verified on the index, never a document another attestation of the same
// type verified there.
func Test_arch_payload_needs_this_attestation_on_the_index(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	pol := it.base.policy.(*v1beta1.ImageValidatingPolicy).DeepCopy()
	pol.Spec.Attestations = []v1beta1.Attestation{
		{Name: "sbom-internal", Referrer: &v1beta1.Referrer{Type: sbomType}},
		{Name: "sbom-vendor", Referrer: &v1beta1.Referrer{Type: sbomType}},
	}
	it.base.policy = pol
	it.base.attestationList = attestationMap(pol)
	it.attach(t, it.indexDescriptor(t), `{"signed":true,"by":"vendor","doc":"vendor"}`)

	f := it.runtime(t, true)
	verified := f.verify_image_attestations_string_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue("sbom-vendor"), f.NativeToValue([]v1beta1.Attestor{notaryAttestor("vendor")}), f.NativeToValue("amd64")).Value()
	require.Equal(t, int64(1), verified, "vendor verifies on the index")
	extract := func(attestation string) any {
		return f.payload_string_string_string(f.NativeToValue(it.image), f.NativeToValue(attestation), f.NativeToValue("amd64")).Value()
	}
	assert.Equal(t, map[string]any{"signed": true, "by": "vendor", "doc": "vendor"}, extract("sbom-vendor"))
	assert.Contains(t, fmt.Sprint(extract("sbom-internal")), "was not verified", "the internal attestation never verified")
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
