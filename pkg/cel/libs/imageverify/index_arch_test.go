package imageverify

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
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
