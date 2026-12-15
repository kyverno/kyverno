package imageverify

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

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
)

// An arch call checks the index digest alone first. That check must not be
// cached as a failure, or a later call without arch would deny the image
// without checking its platform images.
func Test_arch_index_check_does_not_cache_failure(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"signature", "attestation"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			it := newIndexTest(t, false)
			for _, child := range it.children {
				it.notary.digest[child.Digest.String()] = true
				it.attach(t, child, `{"signed":true}`)
			}
			it.image = it.repo.Digest(it.index.String()).String()
			cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0), imageverifycache.WithNegativeTTLDuration(time.Minute))
			require.NoError(t, err)

			first := it.runtimeWithCache(t, cache)
			second := it.runtimeWithCache(t, cache)
			if kind == "signature" {
				require.Equal(t, int64(1), first.verify_image_signature_string_stringarray_string(first.NativeToValue(it.image), first.NativeToValue(it.attestors), first.NativeToValue("arm64")).Value())
				assert.Equal(t, int64(1), it.verifySignatures(second), "the platform images verify")
				return
			}
			require.Equal(t, int64(1), it.verifyAttestationsForArch(first, "arm64"))
			assert.Equal(t, int64(1), it.verifyAttestations(second), "the platform images verify")
		})
	}
}

// A full verification of the index that fails is still cached.
func Test_full_index_failure_is_cached(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.image = it.repo.Digest(it.index.String()).String()
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0), imageverifycache.WithNegativeTTLDuration(time.Minute))
	require.NoError(t, err)
	require.Equal(t, int64(0), it.verifySignatures(it.runtimeWithCache(t, cache)))
	found, _, _, err := cache.GetNegative(it.image, it.attestors, nil, "")
	require.NoError(t, err)
	assert.True(t, found)
}

func newResultsRuntime(t *testing.T, it *indexTest, results *ImageVerificationResults) *IvFuncs {
	t.Helper()
	imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
	require.NoError(t, err)
	ctx := toggle.NewContext(context.Background(), indexChildrenToggles{enabled: true})
	return NewRuntimeForPolicy(ctx, it.base, imgCtx, nil, results, nil, "").functions
}

// A pass for one arch covers only that platform, so it must not satisfy a
// required policy for the whole image. A failure is still recorded.
func Test_arch_pass_is_not_recorded_as_verified(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[1], arm64Payload)
	results := NewImageVerificationResults()
	f := newResultsRuntime(t, it, results)

	require.Equal(t, int64(1), it.verifyAttestationsForArch(f, "arm64"))
	verified, _ := results.Status(it.image)
	assert.False(t, verified, "an arch pass says nothing about the other platforms")
	assert.Equal(t, []string{it.children[0].Digest.String()}, results.UnverifiedPlatforms(it.image))

	require.Equal(t, int64(0), it.verifyAttestationsForArch(f, "amd64"))
	verified, attempted := results.Status(it.image)
	assert.True(t, attempted)
	assert.False(t, verified)
}

// Arch passes that together cover every platform image verify the image.
func Test_arch_passes_covering_every_platform_verify_the_image(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], `{"signed":true,"arch":"amd64"}`)
	it.attach(t, it.children[1], arm64Payload)
	results := NewImageVerificationResults()
	f := newResultsRuntime(t, it, results)

	require.Equal(t, int64(1), it.verifyAttestationsForArch(f, "arm64"))
	verified, _ := results.Status(it.image)
	require.False(t, verified)
	require.Equal(t, int64(1), it.verifyAttestationsForArch(newResultsRuntime(t, it, results), "amd64"))
	verified, attempted := results.Status(it.image)
	assert.True(t, verified, "every platform image passed")
	assert.True(t, attempted)
	assert.Empty(t, results.UnverifiedPlatforms(it.image))
}

// An arch pass on the index digest covers every platform, so it verifies the image.
func Test_arch_pass_on_index_verifies_the_image(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.indexDescriptor(t), `{"signed":true}`)
	results := NewImageVerificationResults()

	require.Equal(t, int64(1), it.verifyAttestationsForArch(newResultsRuntime(t, it, results), "arm64"))
	verified, _ := results.Status(it.image)
	assert.True(t, verified)
}

// A nested index can hold platform images a runtime pulls, so an index that
// nests one fails rather than being verified through its other entries.
func Test_index_with_nested_index_fails(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	nested, err := random.Index(8, 1, 1)
	require.NoError(t, err)
	img, err := random.Image(8, 1)
	require.NoError(t, err)
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: nested},
	)
	require.NoError(t, remote.WriteIndex(it.repo.Tag("nested"), idx))
	it.image = it.repo.Tag("nested").String()
	d, err := img.Digest()
	require.NoError(t, err)
	it.notary.digest[d.String()] = true

	f := it.runtime(t, true)
	assert.Equal(t, int64(0), it.verifySignatures(f))
	assert.Contains(t, strings.Join(f.diagnostics.entries, "\n"), "nests image index")
}

// An index entry without a platform can be pulled on any node, so an arch check
// must verify it along with the entries whose platform matches.
func Test_arch_check_verifies_entries_without_platform(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	amd64, err := random.Image(8, 1)
	require.NoError(t, err)
	unplatformed, err := random.Image(8, 1)
	require.NoError(t, err)
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: amd64, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: unplatformed},
	)
	require.NoError(t, remote.WriteIndex(it.repo.Tag("noplatform"), idx))
	it.image = it.repo.Tag("noplatform").String()
	d, err := amd64.Digest()
	require.NoError(t, err)
	it.notary.digest[d.String()] = true

	verify := func() any {
		f := it.runtime(t, true)
		return f.verify_image_signature_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue(it.attestors), f.NativeToValue("arm64")).Value()
	}
	assert.Equal(t, int64(0), verify(), "the entry without a platform matches arm64 and isn't signed")

	d, err = unplatformed.Digest()
	require.NoError(t, err)
	it.notary.digest[d.String()] = true
	assert.Equal(t, int64(1), verify())
}

func Test_index_with_too_many_platform_images_fails(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	var idx gcrv1.ImageIndex = empty.Index
	for i := range maxPlatformImages + 1 {
		img, err := random.Image(8, 1)
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64", Variant: fmt.Sprintf("v%d", i)}}})
	}
	require.NoError(t, remote.WriteIndex(it.repo.Tag("many"), idx))
	it.image = it.repo.Tag("many").String()
	manifest, err := idx.IndexManifest()
	require.NoError(t, err)
	for _, child := range manifest.Manifests {
		it.notary.digest[child.Digest.String()] = true
	}

	f := it.runtime(t, true)
	assert.Equal(t, int64(0), it.verifySignatures(f))
	assert.Contains(t, strings.Join(f.diagnostics.entries, "\n"), fmt.Sprintf("more than the %d Kyverno verifies", maxPlatformImages))
}

// A tag is cached under the digest it resolves to, so a later Pod with the same
// tag skips verifying the platform images again.
func Test_tag_result_is_cached_by_digest(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	for _, child := range it.children {
		it.attach(t, child, `{"signed":true}`)
	}
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(time.Hour))
	require.NoError(t, err)

	require.Equal(t, int64(1), it.verifyAttestations(it.runtimeWithCache(t, cache)))
	calls := it.notary.calls
	require.Equal(t, int64(1), it.verifyAttestations(it.runtimeWithCache(t, cache)))
	assert.Equal(t, calls, it.notary.calls, "the second call is a cache hit")

	found, _, err := cache.Get(it.repo.Digest(it.index.String()).String(), it.attestors, &v1beta1.Attestation{Name: "sbom", Referrer: &v1beta1.Referrer{Type: sbomType}})
	require.NoError(t, err)
	assert.True(t, found, "the entry is keyed by the index digest")
}
