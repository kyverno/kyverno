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

// A full verification of the index that fails is still cached.
func Test_full_index_failure_is_cached(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.image = it.repo.Digest(it.index.String()).String()
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0), imageverifycache.WithNegativeTTLDuration(time.Minute))
	require.NoError(t, err)
	require.Equal(t, int64(0), it.verifySignatures(it.runtimeWithCache(t, cache)))
	// The runtime runs with the multi-arch fallback on, which is part of the scope.
	scope, ok := negativeCacheScope(nil, it.base.policy, "", true)
	require.True(t, ok)
	found, _, _, err := cache.GetNegative(it.image, it.attestors, nil, scope)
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
// Arch passes that together cover every platform image verify the image.
// An arch pass on the index digest covers every platform, so it verifies the image.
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

func notaryAttestor(name string) v1beta1.Attestor {
	return v1beta1.Attestor{Name: name, Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: name}}}
}

func (it *indexTest) verifyAttestationsWith(f *IvFuncs, attestors []v1beta1.Attestor) any {
	return f.verify_image_attestations_string_string_stringarray(f.NativeToValue(it.image), f.NativeToValue("sbom"), f.NativeToValue(attestors)).Value()
}

// platformPayload returns the payload verified on platform image i in this
// request, as the fallback recorded it on that image.
func (it *indexTest) platformPayload(f *IvFuncs, i int) any {
	payload, err := f.payload(f.requestContext(), it.repo.Digest(it.children[i].Digest.String()).String(), "sbom")
	if err != nil {
		return err.Error()
	}
	return f.NativeToValue(payload).Value()
}

func (it *indexTest) extractPayload(f *IvFuncs) any {
	return f.payload_string_string(f.NativeToValue(it.image), f.NativeToValue("sbom")).Value()
}

// assertPlatformPayloadRefused checks that extractPayload failed because the
// attestation was verified on the platform images.
func assertPlatformPayloadRefused(t *testing.T, payload any, msgAndArgs ...any) {
	t.Helper()
	assert.Contains(t, fmt.Sprint(payload), "verified on its platform images, which can carry different payloads", msgAndArgs...)
}

// After a fallback, extractPayload fails, even when another attestor verified
// the index: the platform images can carry different payloads, and a content
// check must not pass on another platform's document.
func Test_fallback_payload_is_refused(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], `{"signed":true,"by":"b","arch":"amd64"}`)
	it.attach(t, it.children[1], `{"signed":true,"by":"b","arch":"arm64"}`)
	f := it.runtime(t, true)

	require.Equal(t, int64(1), it.verifyAttestationsWith(f, []v1beta1.Attestor{notaryAttestor("b")}))
	assertPlatformPayloadRefused(t, it.extractPayload(f))
	assert.Equal(t, map[string]any{"signed": true, "by": "b", "arch": "arm64"}, it.platformPayload(f, 1))
}

// When one attestor verifies the index and a later one falls back to the
// platform images, extractPayload fails, also after a cache hit.
func Test_fallback_payload_comes_before_index_payload(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.indexDescriptor(t), `{"signed":true,"by":"a","on":"index"}`)
	it.attach(t, it.children[0], `{"signed":true,"by":"b","arch":"amd64"}`)
	it.attach(t, it.children[1], `{"signed":true,"by":"b","arch":"arm64"}`)
	it.image = it.repo.Digest(it.index.String()).String()
	attestors := []v1beta1.Attestor{notaryAttestor("a"), notaryAttestor("b")}
	want := map[string]any{"signed": true, "by": "b", "arch": "amd64"}
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(time.Hour))
	require.NoError(t, err)

	f := it.runtimeWithCache(t, cache)
	require.Equal(t, int64(2), it.verifyAttestationsWith(f, attestors))
	assertPlatformPayloadRefused(t, it.extractPayload(f))
	assert.Equal(t, want, it.platformPayload(f, 0))

	second := it.runtimeWithCache(t, cache)
	calls := it.notary.calls
	require.Equal(t, int64(2), it.verifyAttestationsWith(second, attestors))
	require.Equal(t, calls, it.notary.calls, "the second call is a cache hit")
	assertPlatformPayloadRefused(t, it.extractPayload(second))
}

// moveTag points tag v1 at a new index whose platform images carry no attestation.
func (it *indexTest) moveTag(t *testing.T) {
	t.Helper()
	var idx gcrv1.ImageIndex = empty.Index
	for _, arch := range []string{"amd64", "arm64"} {
		img, err := random.Image(64, 1)
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: arch}}})
	}
	require.NoError(t, remote.WriteIndex(it.repo.Tag("v1"), idx))
}

// Results for required are bound to the digest the tag resolved to, so a pass
// on the old index doesn't count once a later policy sees the tag moved.
func Test_required_result_is_dropped_when_the_tag_moves(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	for _, child := range it.children {
		it.attach(t, child, `{"signed":true}`)
	}
	results := NewImageVerificationResults()
	require.Equal(t, int64(1), it.verifyAttestations(newResultsRuntime(t, it, results)))
	verified, _ := results.Status(it.image)
	require.True(t, verified)

	it.moveTag(t)
	require.Equal(t, int64(0), it.verifyAttestations(newResultsRuntime(t, it, results)))
	verified, attempted := results.Status(it.image)
	assert.True(t, attempted)
	assert.False(t, verified, "the pass was for the old index")
}

// A partial attestation result isn't cached as a failure: a hit would restore the
// count but not the payload, so extractPayload would fail on a later evaluation.
func Test_partial_attestation_result_is_not_cached_as_failure(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], `{"signed":true,"by":"a","arch":"amd64"}`)
	it.attach(t, it.children[1], `{"signed":true,"by":"a","arch":"arm64"}`)
	it.image = it.repo.Digest(it.index.String()).String()
	attestors := []v1beta1.Attestor{notaryAttestor("a"), notaryAttestor("b")}
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(time.Hour), imageverifycache.WithNegativeTTLDuration(time.Hour))
	require.NoError(t, err)

	for _, run := range []string{"first", "second"} {
		f := it.runtimeWithCache(t, cache)
		require.Equal(t, int64(1), it.verifyAttestationsWith(f, attestors), run)
		assertPlatformPayloadRefused(t, it.extractPayload(f), run)
	}
}

// An index with more entries than Kyverno reads fails before its entries are
// copied, even when most of them aren't platform images.
func Test_index_with_too_many_entries_fails(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	img, err := random.Image(8, 1)
	require.NoError(t, err)
	var idx gcrv1.ImageIndex = mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64"}}})
	for range maxIndexEntries {
		att, err := random.Image(8, 1)
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: att, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: unknownPlatform, Architecture: unknownPlatform}}})
	}
	require.NoError(t, remote.WriteIndex(it.repo.Tag("entries"), idx))
	it.image = it.repo.Tag("entries").String()

	f := it.runtime(t, true)
	assert.Equal(t, int64(0), it.verifySignatures(f))
	assert.Contains(t, strings.Join(f.diagnostics.entries, "\n"), fmt.Sprintf("more than the %d Kyverno reads", maxIndexEntries))
}

// An index entry that sets artifactType is still a platform image: containerd
// and CRI-O pick an entry by platform alone. An unsigned arm64 image that sets
// artifactType must not let the index verify.
func Test_artifact_type_does_not_skip_a_platform_image(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	signed, err := random.Image(8, 1)
	require.NoError(t, err)
	unsigned, err := random.Image(8, 1)
	require.NoError(t, err)
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: signed, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: unsigned, Descriptor: gcrv1.Descriptor{ArtifactType: "application/vnd.example.anything", Platform: &gcrv1.Platform{OS: "linux", Architecture: "arm64"}}},
	)
	require.NoError(t, remote.WriteIndex(it.repo.Tag("artifact-type"), idx))
	it.image = it.repo.Tag("artifact-type").String()
	digest, err := signed.Digest()
	require.NoError(t, err)
	it.notary.digest[digest.String()] = true

	assert.Equal(t, int64(0), it.verifySignatures(it.runtime(t, true)))
}

// A check with arch that verifies on a platform image marks the attestation as
// verified on the platform images, as the fallback does, so extractPayload
// without arch fails even when another attestor verified the index.

// The index stores verified payloads by type, not by attestation name. So a
// fallback for one attestation must not record a platform payload on the index,
// or another attestation of the same type that verified on the index would
// return that platform's document.
func Test_fallback_payload_does_not_reach_another_attestation(t *testing.T) {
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
	for i, child := range it.children {
		it.attach(t, child, fmt.Sprintf(`{"signed":true,"by":"vendor","doc":"vendor-%d"}`, i))
	}

	f := it.runtime(t, true)
	verify := func(attestation, attestor string) any {
		return f.verify_image_attestations_string_string_stringarray(f.NativeToValue(it.image), f.NativeToValue(attestation), f.NativeToValue([]v1beta1.Attestor{notaryAttestor(attestor)})).Value()
	}
	extract := func(attestation string) any {
		return f.payload_string_string(f.NativeToValue(it.image), f.NativeToValue(attestation)).Value()
	}
	assert.Equal(t, int64(1), verify("sbom-internal", "internal"))
	assert.Equal(t, int64(1), verify("sbom-vendor", "vendor"), "vendor falls back to the platform images")

	assert.Equal(t, map[string]any{"signed": true, "by": "internal", "doc": "internal"}, extract("sbom-internal"))
	assertPlatformPayloadRefused(t, extract("sbom-vendor"))
}
