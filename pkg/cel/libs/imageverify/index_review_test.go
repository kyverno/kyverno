package imageverify

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/cel-go/common/types"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/trace"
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

func notaryAttestor(name string) v1beta1.Attestor {
	return v1beta1.Attestor{Name: name, Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: name}}}
}

func (it *indexTest) verifyAttestationsWith(f *IvFuncs, attestors []v1beta1.Attestor, arch string) any {
	if arch == "" {
		return f.verify_image_attestations_string_string_stringarray(f.NativeToValue(it.image), f.NativeToValue("sbom"), f.NativeToValue(attestors)).Value()
	}
	return f.verify_image_attestations_string_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue("sbom"), f.NativeToValue(attestors), f.NativeToValue(arch)).Value()
}

func (it *indexTest) extractPayload(f *IvFuncs) any {
	return f.payload_string_string(f.NativeToValue(it.image), f.NativeToValue("sbom")).Value()
}

// assertNeedsArch checks that extractPayload without arch failed because the
// attestation was verified on the platform images.
func assertNeedsArch(t *testing.T, payload any, msgAndArgs ...any) {
	t.Helper()
	assert.Contains(t, fmt.Sprint(payload), "pass an arch to extractPayload", msgAndArgs...)
}

// After a fallback, extractPayload without arch fails, even when another
// attestor verified the index: the platform images can carry different payloads,
// and a content check must not pass on another platform's document.
func Test_fallback_payload_needs_arch(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], `{"signed":true,"by":"b","arch":"amd64"}`)
	it.attach(t, it.children[1], `{"signed":true,"by":"b","arch":"arm64"}`)
	f := it.runtime(t, true)

	require.Equal(t, int64(1), it.verifyAttestationsWith(f, []v1beta1.Attestor{notaryAttestor("b")}, ""))
	assertNeedsArch(t, it.extractPayload(f))
	assert.Equal(t, map[string]any{"signed": true, "by": "b", "arch": "arm64"}, it.payloadForArch(f, "arm64"))
}

// When one attestor verifies the index and a later one falls back to the
// platform images, extractPayload needs an arch, also after a cache hit.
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
	require.Equal(t, int64(2), it.verifyAttestationsWith(f, attestors, ""))
	assertNeedsArch(t, it.extractPayload(f))
	assert.Equal(t, want, it.payloadForArch(f, "amd64"))

	second := it.runtimeWithCache(t, cache)
	calls := it.notary.calls
	require.Equal(t, int64(2), it.verifyAttestationsWith(second, attestors, ""))
	require.Equal(t, calls, it.notary.calls, "the second call is a cache hit")
	assertNeedsArch(t, it.extractPayload(second))
	assert.Equal(t, want, it.payloadForArch(second, "amd64"))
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

func Test_arch_results_are_dropped_when_the_tag_moves(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], amd64Payload)
	it.attach(t, it.children[1], arm64Payload)
	results := NewImageVerificationResults()
	require.Equal(t, int64(1), it.verifyAttestationsForArch(newResultsRuntime(t, it, results), "amd64"))
	require.Equal(t, int64(1), it.verifyAttestationsForArch(newResultsRuntime(t, it, results), "arm64"))
	verified, _ := results.Status(it.image)
	require.True(t, verified)

	it.moveTag(t)
	require.Equal(t, int64(0), it.verifyAttestationsForArch(newResultsRuntime(t, it, results), "amd64"))
	verified, _ = results.Status(it.image)
	assert.False(t, verified, "the platform passes were for the old index")
}

// An arch check that finds no matching platform still binds the digest, so a
// pass on the index the tag pointed to before doesn't count.
func Test_arch_check_without_match_binds_the_new_digest(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	for _, child := range it.children {
		it.attach(t, child, `{"signed":true}`)
	}
	results := NewImageVerificationResults()
	require.Equal(t, int64(1), it.verifyAttestations(newResultsRuntime(t, it, results)))

	img, err := random.Image(8, 1)
	require.NoError(t, err)
	idx := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64"}}})
	require.NoError(t, remote.WriteIndex(it.repo.Tag("v1"), idx))
	require.Equal(t, int64(0), it.verifyAttestationsForArch(newResultsRuntime(t, it, results), "s390x"))
	verified, _ := results.Status(it.image)
	assert.False(t, verified)
}

// Evidence on the outer index digest verifies an index that nests an index,
// also for a check with arch. Only the fallback rejects it.
func Test_arch_check_accepts_nested_index_with_outer_evidence(t *testing.T) {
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
	digest, err := idx.Digest()
	require.NoError(t, err)

	verify := func(f *IvFuncs) any {
		return f.verify_image_signature_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue(it.attestors), f.NativeToValue("amd64")).Value()
	}
	f := it.runtime(t, true)
	assert.Equal(t, int64(0), verify(f), "without evidence on the outer index")
	assert.Contains(t, strings.Join(f.diagnostics.entries, "\n"), "nests image index")

	it.notary.digest[digest.String()] = true
	assert.Equal(t, int64(1), verify(it.runtime(t, true)), "the outer index is signed")
}

// A call that returns an error is traced with it, and the next call on the same
// runtime gets its own trace without it.
func Test_trace_records_error_and_next_call(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.notary.digest[it.index.String()] = true
	r := traced(it.runtime(t, true))
	f := r.functions

	val := f.verify_image_attestations_string_string_stringarray(f.NativeToValue(it.image), f.NativeToValue("missing"), f.NativeToValue(it.attestors))
	require.True(t, types.IsError(val))
	require.Equal(t, int64(1), it.verifySignatures(f))

	calls, _ := r.VerificationTrace()
	require.Len(t, calls, 2)
	assert.Contains(t, calls[0].Error, "attestation not found in policy: missing")
	assert.Equal(t, trace.VerdictError, calls[0].Status())
	assert.Empty(t, calls[1].Error)
	assert.Equal(t, trace.VerdictPass, calls[1].Status())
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
		require.Equal(t, int64(1), it.verifyAttestationsWith(f, attestors, ""), run)
		assert.Equal(t, map[string]any{"signed": true, "by": "a", "arch": "amd64"}, it.payloadForArch(f, "amd64"), run)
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
	assertNeedsArch(t, extract("sbom-vendor"))
}

func Test_arch_check_on_platform_images_needs_arch_payload(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.indexDescriptor(t), `{"signed":true,"by":"a","on":"index"}`)
	it.attach(t, it.children[0], `{"signed":true,"by":"b","arch":"amd64"}`)
	it.attach(t, it.children[1], `{"signed":true,"by":"b","arch":"arm64"}`)
	it.image = it.repo.Digest(it.index.String()).String()
	f := it.runtime(t, false)

	require.Equal(t, int64(1), it.verifyAttestationsWith(f, []v1beta1.Attestor{notaryAttestor("a")}, ""))
	assert.Equal(t, map[string]any{"signed": true, "by": "a", "on": "index"}, it.extractPayload(f), "verified on the index only")
	require.Equal(t, int64(1), it.verifyAttestationsWith(f, []v1beta1.Attestor{notaryAttestor("b")}, "amd64"))
	assertNeedsArch(t, it.extractPayload(f))
	assert.Equal(t, map[string]any{"signed": true, "by": "b", "arch": "amd64"}, it.payloadForArch(f, "amd64"))
}
