package imageverify

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/image/verifiers/ivpol/cosign"
	"github.com/kyverno/kyverno/test/integration/framework/imagetest"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

// bundleTestPredicateType is the in-toto predicate type of the bundle tests.
const bundleTestPredicateType = "https://example.com/platform-sbom"

// newCosignBundleTest returns an indexTest verified by the production cosign
// verifier with a key attestor, and the key that attestor trusts.
func newCosignBundleTest(t *testing.T) (*indexTest, *sign.EphemeralKeypair) {
	t.Helper()
	it := newIndexTest(t, false)
	kp, err := sign.NewEphemeralKeypair(nil)
	require.NoError(t, err)
	pub, err := kp.GetPublicKeyPem()
	require.NoError(t, err)
	it.attestors = []v1beta1.Attestor{{Name: "cosign", Cosign: &v1beta1.Cosign{
		Key:   &v1beta1.Key{Data: pub},
		CTLog: &v1beta1.CTLog{InsecureIgnoreTlog: true},
	}}}
	pol, ok := it.base.policy.(*v1beta1.ImageValidatingPolicy)
	require.True(t, ok)
	pol.Spec.Attestors = it.attestors
	pol.Spec.Attestations = []v1beta1.Attestation{{Name: "sbom", InToto: &v1beta1.InToto{Type: bundleTestPredicateType}}}
	it.base.attestationList = attestationMap(pol)
	it.base.cosignVerifier = cosign.NewVerifier(nil, logr.Discard())
	return it, kp
}

// attachBundle attaches to target a sigstore v0.3 bundle, signed by kp without a
// transparency log entry, of an in-toto statement about subject with an "arch"
// predicate.
func (it *indexTest) attachBundle(t *testing.T, target, subject gcrv1.Descriptor, kp *sign.EphemeralKeypair, arch string) {
	t.Helper()
	statement := fmt.Sprintf(
		`{"_type":"https://in-toto.io/Statement/v1","predicateType":%q,"subject":[{"name":"subject","digest":{"sha256":%q}}],"predicate":{"arch":%q}}`,
		bundleTestPredicateType, subject.Digest.Hex, arch,
	)
	pb, err := sign.Bundle(&sign.DSSEData{Data: []byte(statement), PayloadType: "application/vnd.in-toto+json"}, kp, sign.BundleOptions{})
	require.NoError(t, err)
	raw, err := protojson.Marshal(pb)
	require.NoError(t, err)
	imagetest.PushReferrer(t, it.repo, target, raw, imagetest.BundleMediaType, imagetest.BundleMediaType)
}

func predicateArch(t *testing.T, payload any) any {
	t.Helper()
	statement, ok := payload.(map[string]any)
	require.True(t, ok, "payload %v", payload)
	predicate, ok := statement["predicate"].(map[string]any)
	require.True(t, ok, "statement %v", statement)
	return predicate["arch"]
}

// The fallback verifies cosign attestations on the platform images with the
// production verifier, and rejects the image when a platform image's evidence
// is for another image or signed by another key, without exposing a payload.
func Test_cosign_bundle_attestation_fallback(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// arm64 attaches the arm64 platform image's bundle.
		arm64    func(t *testing.T, it *indexTest, kp *sign.EphemeralKeypair)
		verified int64
	}{{
		name: "valid bundles on every platform image",
		arm64: func(t *testing.T, it *indexTest, kp *sign.EphemeralKeypair) {
			it.attachBundle(t, it.children[1], it.children[1], kp, "arm64")
		},
		verified: 1,
	}, {
		name: "bundle about another image",
		arm64: func(t *testing.T, it *indexTest, kp *sign.EphemeralKeypair) {
			it.attachBundle(t, it.children[1], it.children[0], kp, "arm64")
		},
	}, {
		name: "bundle signed by another key",
		arm64: func(t *testing.T, it *indexTest, _ *sign.EphemeralKeypair) {
			other, err := sign.NewEphemeralKeypair(nil)
			require.NoError(t, err)
			it.attachBundle(t, it.children[1], it.children[1], other, "arm64")
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			it, kp := newCosignBundleTest(t)
			it.attachBundle(t, it.children[0], it.children[0], kp, "amd64")
			tt.arm64(t, it, kp)

			f := it.runtime(t, true)
			require.Equal(t, tt.verified, it.verifyAttestations(f))
			payload := f.payload_string_string(f.NativeToValue(it.image), f.NativeToValue("sbom"))
			if tt.verified == 0 {
				assert.Contains(t, fmt.Sprint(payload.Value()), "failed to get payload", "no unverified payload is exposed")
				return
			}
			assertPlatformPayloadRefused(t, payload.Value(), "without arch")
			assert.Equal(t, "amd64", predicateArch(t, it.platformPayload(f, 0)))
			assert.Equal(t, "arm64", predicateArch(t, it.platformPayload(f, 1)))
		})
	}
}
