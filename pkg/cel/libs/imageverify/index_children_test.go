package imageverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	ggcrtypes "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// indexChildrenToggles turns on only the toggle under test.
type indexChildrenToggles struct {
	toggle.Toggles
	enabled bool
}

func (t indexChildrenToggles) EnableMultiArchImageVerification() bool { return t.enabled }

// signedDigests is a notary fake: an image signature verifies when its digest is
// in the set, and a referrer attestation when its payload is {"signed":true}.
type signedDigests struct {
	fakeNotary
	mu       sync.Mutex
	digest   map[string]bool
	sigCalls int
}

func (s *signedDigests) VerifyImageSignature(_ context.Context, img *imagedataloader.ImageData, _, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sigCalls++
	if s.digest[img.Digest] {
		return nil
	}
	return errors.New("no signature")
}

// VerifyAttestationSignature verifies the first referrer whose payload has
// "signed": true, and, when the payload has "by", whose "by" is the attestor's certs.
func (s *signedDigests) VerifyAttestationSignature(_ context.Context, img *imagedataloader.ImageData, referrerType, certs, _ string) ([]gcrv1.Descriptor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	referrers, err := img.FetchReferrers(referrerType)
	if err != nil {
		return nil, err
	}
	for _, r := range referrers {
		data, _, err := img.FetchReferrerData(r)
		if err != nil {
			continue
		}
		var payload map[string]any
		if json.Unmarshal(data, &payload) != nil {
			continue
		}
		if by, ok := payload["by"]; ok && by != certs {
			continue
		}
		if payload["signed"] == true {
			img.AddVerifiedReferrer(r)
			return []gcrv1.Descriptor{r}, nil
		}
	}
	return nil, errors.New("no signed referrer")
}

type indexTest struct {
	repo      name.Repository
	image     string
	index     gcrv1.Hash
	children  []gcrv1.Descriptor
	notary    *signedDigests
	base      *IvFuncs
	attestors []v1beta1.Attestor
}

// newIndexTest pushes a linux/amd64 + linux/arm64 index, plus a BuildKit-style
// attestation manifest when withBuildKit is set, and tags it v1.
func newIndexTest(t *testing.T, withBuildKit bool) *indexTest {
	t.Helper()
	srv := httptest.NewServer(registry.New(registry.WithReferrersSupport(true)))
	t.Cleanup(srv.Close)
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/app")
	require.NoError(t, err)

	it := &indexTest{repo: repo, notary: &signedDigests{digest: map[string]bool{}}}
	var idx gcrv1.ImageIndex = empty.Index
	for _, arch := range []string{"amd64", "arm64"} {
		img, err := random.Image(64, 1)
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: arch}}})
	}
	if withBuildKit {
		img, err := random.Image(64, 1)
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: unknownPlatform, Architecture: unknownPlatform}}})
	}
	require.NoError(t, remote.WriteIndex(repo.Tag("v1"), idx))
	manifest, err := idx.IndexManifest()
	require.NoError(t, err)
	it.children = manifest.Manifests
	it.index, err = idx.Digest()
	require.NoError(t, err)
	it.image = repo.Tag("v1").String()

	it.attestors = []v1beta1.Attestor{{Name: "notary", Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "cert"}}}}
	pol := &v1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "index-children"},
		Spec: v1beta1.ImageValidatingPolicySpec{
			Attestors:    it.attestors,
			Attestations: []v1beta1.Attestation{{Name: "sbom", Referrer: &v1beta1.Referrer{Type: sbomType}}},
		},
	}
	it.base = &IvFuncs{Adapter: types.DefaultTypeAdapter, logger: logr.Discard(), policy: pol, attestationList: attestationMap(pol), notaryVerifier: it.notary}
	return it
}

// attach adds an SBOM referrer with payload to subject.
func (it *indexTest) attach(t *testing.T, subject gcrv1.Descriptor, payload string) {
	t.Helper()
	it.attachType(t, subject, sbomType, payload)
}

// attachType adds a referrer of artifactType with payload to subject.
func (it *indexTest) attachType(t *testing.T, subject gcrv1.Descriptor, artifactType, payload string) {
	t.Helper()
	img, err := mutate.AppendLayers(empty.Image, static.NewLayer([]byte(payload), ggcrtypes.MediaType("application/json")))
	require.NoError(t, err)
	img = mutate.ConfigMediaType(mutate.MediaType(img, ggcrtypes.OCIManifestSchema1), ggcrtypes.MediaType(artifactType))
	referrer, ok := mutate.Subject(img, subject).(gcrv1.Image)
	require.True(t, ok)
	digest, err := referrer.Digest()
	require.NoError(t, err)
	require.NoError(t, remote.Write(it.repo.Digest(digest.String()), referrer))
}

func (it *indexTest) runtime(t *testing.T, enabled bool) *IvFuncs {
	t.Helper()
	imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
	require.NoError(t, err)
	ctx := toggle.NewContext(context.Background(), indexChildrenToggles{enabled: enabled})
	return NewRuntimeForPolicy(ctx, it.base, imgCtx, nil, NewImageVerificationResults(), nil, "").functions
}

func (it *indexTest) verifyAttestations(f *IvFuncs) any {
	return f.verify_image_attestations_string_string_stringarray(f.NativeToValue(it.image), f.NativeToValue("sbom"), f.NativeToValue(it.attestors)).Value()
}

func (it *indexTest) verifySignatures(f *IvFuncs) any {
	return f.verify_image_signature_string_stringarray(f.NativeToValue(it.image), f.NativeToValue(it.attestors)).Value()
}

func Test_index_children_attestation_disabled(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	for _, child := range it.children {
		it.attach(t, child, `{"signed":true}`)
	}
	assert.Equal(t, int64(0), it.verifyAttestations(it.runtime(t, false)))
}

func Test_index_children_attestation_every_platform_verified(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, true)
	for _, child := range it.children[:2] {
		it.attach(t, child, `{"signed":true}`)
	}
	f := it.runtime(t, true)
	assert.Equal(t, int64(1), it.verifyAttestations(f))

	assertNeedsArch(t, it.extractPayload(f))
	assert.Equal(t, map[string]any{"signed": true}, it.payloadForArch(f, "amd64"))
}

func Test_index_children_attestation_missing_platform_denies(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], `{"signed":true}`)
	f := it.runtime(t, true)
	assert.Equal(t, int64(0), it.verifyAttestations(f))
	assert.Contains(t, strings.Join(f.diagnostics.entries, "\n"), "platform image "+it.children[1].Digest.String())
}

// Test_index_children_release_layout mirrors how AICR publishes release
// images: SLSA provenance on the index and on every platform manifest, and the
// SBOM and VEX on the platform manifests only. A tag must be denied when any
// platform is missing any required attestation.
func Test_index_children_release_layout(t *testing.T) {
	t.Parallel()
	const (
		provenanceType = "application/vnd.in-toto+json; predicate=slsa-provenance"
		vexType        = "application/vnd.in-toto+json; predicate=openvex"
	)
	artifactTypes := map[string]string{"provenance": provenanceType, "sbom": sbomType, "vex": vexType}
	tests := []struct {
		name string
		// missing maps an attestation name to the platform index that lacks it.
		missing map[string]int
	}{
		{name: "every platform has all evidence"},
		{name: "arm64 missing SBOM", missing: map[string]int{"sbom": 1}},
		{name: "amd64 missing VEX", missing: map[string]int{"vex": 0}},
		{name: "arm64 missing provenance", missing: map[string]int{"provenance": 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			it := newIndexTest(t, true)
			pol := it.base.policy.(*v1beta1.ImageValidatingPolicy).DeepCopy()
			pol.Spec.Attestations = nil
			for _, name := range []string{"provenance", "sbom", "vex"} {
				pol.Spec.Attestations = append(pol.Spec.Attestations, v1beta1.Attestation{Name: name, Referrer: &v1beta1.Referrer{Type: artifactTypes[name]}})
			}
			it.base.policy = pol
			it.base.attestationList = attestationMap(pol)

			it.attachType(t, it.indexDescriptor(t), provenanceType, `{"signed":true}`)
			for i, child := range it.children[:2] {
				for name, artifactType := range artifactTypes {
					if platform, ok := tt.missing[name]; ok && platform == i {
						continue
					}
					it.attachType(t, child, artifactType, `{"signed":true}`)
				}
			}

			f := it.runtime(t, true)
			for name := range artifactTypes {
				got := f.verify_image_attestations_string_string_stringarray(f.NativeToValue(it.image), f.NativeToValue(name), f.NativeToValue(it.attestors)).Value()
				platform, missing := tt.missing[name]
				switch {
				case !missing:
					assert.Equal(t, int64(1), got, "%s should verify", name)
				case name == "provenance":
					// Provenance on the index verifies before the platform images are checked.
					assert.Equal(t, int64(1), got, "index provenance satisfies the rule")
				default:
					assert.Equal(t, int64(0), got, "%s is missing on platform %d, so the tag must be denied", name, platform)
					assert.Contains(t, strings.Join(f.diagnostics.entries, "\n"), "platform image "+it.children[platform].Digest.String())
				}
			}
		})
	}
}

func Test_index_children_attestation_on_index_skips_children(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.indexDescriptor(t), `{"signed":true}`)
	f := it.runtime(t, true)
	assert.Equal(t, int64(1), it.verifyAttestations(f))
	assert.Equal(t, 1, it.notary.calls, "children are only checked when the index fails")
}

func Test_index_children_signature(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, true)
	it.notary.digest[it.children[0].Digest.String()] = true
	assert.Equal(t, int64(0), it.verifySignatures(it.runtime(t, true)), "one platform image is unsigned")

	it.notary.digest[it.children[1].Digest.String()] = true
	assert.Equal(t, int64(0), it.verifySignatures(it.runtime(t, false)), "fallback disabled")
	assert.Equal(t, int64(1), it.verifySignatures(it.runtime(t, true)), "BuildKit attestation manifest is skipped")
}

// rawIndex is an image index manifest pushed as written.
type rawIndex []byte

func (r rawIndex) RawManifest() ([]byte, error)            { return r, nil }
func (r rawIndex) MediaType() (ggcrtypes.MediaType, error) { return ggcrtypes.OCIImageIndex, nil }

// An index that advertises a nested index as an image manifest still fails:
// Kyverno checks the fetched entry, not the parent descriptor's media type.
func Test_index_children_misdeclared_nested_index(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(registry.New(registry.WithReferrersSupport(true)))
	t.Cleanup(srv.Close)
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/app")
	require.NoError(t, err)

	img, err := random.Image(64, 1)
	require.NoError(t, err)
	require.NoError(t, remote.Write(repo.Tag("amd64"), img))
	imgDigest, err := img.Digest()
	require.NoError(t, err)
	imgSize, err := img.Size()
	require.NoError(t, err)
	inner := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64"}}})
	require.NoError(t, remote.WriteIndex(repo.Tag("inner"), inner))
	innerDigest, err := inner.Digest()
	require.NoError(t, err)
	innerSize, err := inner.Size()
	require.NoError(t, err)
	// Push the outer index as written, so its descriptor for the nested index
	// claims an image manifest media type.
	outer := gcrv1.IndexManifest{
		SchemaVersion: 2,
		MediaType:     ggcrtypes.OCIImageIndex,
		Manifests: []gcrv1.Descriptor{
			{MediaType: ggcrtypes.DockerManifestSchema2, Digest: imgDigest, Size: imgSize, Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64"}},
			{MediaType: ggcrtypes.OCIManifestSchema1, Digest: innerDigest, Size: innerSize, Platform: &gcrv1.Platform{OS: "linux", Architecture: "arm64"}},
		},
	}
	raw, err := json.Marshal(outer)
	require.NoError(t, err)
	require.NoError(t, remote.Put(repo.Tag("v1"), rawIndex(raw)))

	// Both entries carry a valid signature; the index itself doesn't.
	it := &indexTest{repo: repo, image: repo.Tag("v1").String(), notary: &signedDigests{digest: map[string]bool{imgDigest.String(): true, innerDigest.String(): true}}}
	it.attestors = []v1beta1.Attestor{{Name: "notary", Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "cert"}}}}
	pol := &v1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "index-children"}, Spec: v1beta1.ImageValidatingPolicySpec{Attestors: it.attestors}}
	it.base = &IvFuncs{Adapter: types.DefaultTypeAdapter, logger: logr.Discard(), policy: pol, attestationList: attestationMap(pol), notaryVerifier: it.notary}

	r := traced(it.runtime(t, true))
	f := r.functions
	assert.Equal(t, int64(0), it.verifySignatures(f), "the nested index's own signature doesn't count as a platform image check")
	assert.Contains(t, strings.Join(f.diagnostics.entries, "\n"), errNestedIndex.Error())

	// The trace doesn't show the nested index as a passing platform image.
	calls, _ := r.VerificationTrace()
	require.Len(t, calls, 1)
	var found bool
	for _, step := range calls[0].Steps {
		if step.Image == innerDigest.String() {
			found = true
			assert.NotEqual(t, trace.StepPass, step.Result, "nested index step: %+v", step)
		}
	}
	assert.True(t, found, "the trace lists the nested index entry")

	// A check with an arch that matches the nested index fails the same way.
	f = it.runtime(t, true)
	arm64 := f.verify_image_signature_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue(it.attestors), f.NativeToValue("arm64")).Value()
	assert.Equal(t, int64(0), arm64, "the nested index's own signature doesn't count for arm64")
	assert.Contains(t, strings.Join(f.diagnostics.entries, "\n"), errNestedIndex.Error())
	f = it.runtime(t, true)
	amd64 := f.verify_image_signature_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue(it.attestors), f.NativeToValue("amd64")).Value()
	assert.Equal(t, int64(1), amd64, "the amd64 image is a real platform image")

	// extractPayload with an arch that matches the nested index doesn't verify
	// and return the nested index's own attestation either.
	pol.Spec.Attestations = []v1beta1.Attestation{{Name: "sbom", Referrer: &v1beta1.Referrer{Type: sbomType}}}
	it.base.attestationList = attestationMap(pol)
	it.attach(t, gcrv1.Descriptor{MediaType: ggcrtypes.OCIImageIndex, Digest: innerDigest, Size: innerSize}, `{"signed":true,"doc":"inner-doc"}`)
	f = it.runtime(t, true)
	attested := f.verify_image_attestations_string_string_stringarray_string(f.NativeToValue(it.image), f.NativeToValue("sbom"), f.NativeToValue(it.attestors), f.NativeToValue("arm64")).Value()
	assert.Equal(t, int64(0), attested, "the nested index's own attestation doesn't count for arm64")
	payload := f.payload_string_string_string(f.NativeToValue(it.image), f.NativeToValue("sbom"), f.NativeToValue("arm64")).Value()
	assert.NotContains(t, fmt.Sprint(payload), "inner-doc", "extractPayload doesn't return the nested index's document")
	assert.Contains(t, fmt.Sprint(payload), "was not verified")
}

func Test_platformImages_single_image(t *testing.T) {
	t.Parallel()
	images, err := platformImages(&imagedataloader.ImageData{})
	require.NoError(t, err)
	assert.Empty(t, images)
}

func Test_describesPlatformImage(t *testing.T) {
	t.Parallel()
	img, err := random.Image(8, 1)
	require.NoError(t, err)
	base, err := partial.Descriptor(img)
	require.NoError(t, err)
	with := func(mod func(*gcrv1.Descriptor)) gcrv1.Descriptor {
		d := *base
		mod(&d)
		return d
	}
	tests := []struct {
		name string
		desc gcrv1.Descriptor
		want bool
	}{
		{"no platform", *base, true},
		{"linux/arm64", with(func(d *gcrv1.Descriptor) { d.Platform = &gcrv1.Platform{OS: "linux", Architecture: "arm64"} }), true},
		{"buildkit attestation", with(func(d *gcrv1.Descriptor) { d.Platform = &gcrv1.Platform{OS: "unknown", Architecture: "unknown"} }), false},
		{"oci config artifact type", with(func(d *gcrv1.Descriptor) { d.ArtifactType = string(ggcrtypes.OCIConfigJSON) }), true},
		{"docker config artifact type", with(func(d *gcrv1.Descriptor) { d.ArtifactType = string(ggcrtypes.DockerConfigJSON) }), true},
		// containerd and CRI-O ignore artifactType, so an entry that sets it can still be pulled
		{"referrer artifact type", with(func(d *gcrv1.Descriptor) { d.ArtifactType = sbomType }), true},
		{"nested index", with(func(d *gcrv1.Descriptor) { d.MediaType = ggcrtypes.OCIImageIndex }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, describesPlatformImage(tt.desc))
		})
	}
}
