package imageverify

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/kyverno/pkg/image/verifiers/ivpol/cosign"
	"github.com/kyverno/kyverno/test/integration/framework/imagetest"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const predicateType = "https://example.com/predicate"

// signedV3Image pushes an image with a key-signed cosign v3 bundle attached as a
// referrer and returns its digest reference and the attestor that verifies it.
func signedV3Image(t *testing.T, reg *imagetest.Registry) (string, v1beta1.Attestor) {
	t.Helper()
	subject := imagetest.PushSubject(t, reg.Repo, "subject")
	kp, err := sign.NewEphemeralKeypair(nil)
	require.NoError(t, err)
	statement := fmt.Sprintf(
		`{"_type":"https://in-toto.io/Statement/v1","predicateType":%q,"subject":[{"name":"subject","digest":{"sha256":%q}}],"predicate":{}}`,
		predicateType, subject.Digest.Hex,
	)
	pb, err := sign.Bundle(&sign.DSSEData{Data: []byte(statement), PayloadType: "application/vnd.in-toto+json"}, kp, sign.BundleOptions{})
	require.NoError(t, err)
	raw, err := protojson.Marshal(pb)
	require.NoError(t, err)
	imagetest.PushReferrer(t, reg.Repo, subject, raw, imagetest.BundleMediaType, imagetest.BundleMediaType)
	pubPEM, err := kp.GetPublicKeyPem()
	require.NoError(t, err)
	return reg.Repo.Digest(subject.Digest.String()).String(), v1beta1.Attestor{
		Name: "signer",
		Cosign: &v1beta1.Cosign{
			Key:   &v1beta1.Key{Data: pubPEM},
			CTLog: &v1beta1.CTLog{InsecureIgnoreTlog: true},
		},
	}
}

// Test_NegativeCache_ReferrersUnavailable covers a registry whose referrers API
// fails while a correctly signed image is verified, for signatures and for
// attestations. The failed verification must not be stored in the negative
// cache, so the image verifies again as soon as the registry recovers.
func Test_NegativeCache_ReferrersUnavailable(t *testing.T) {
	attestation := v1beta1.Attestation{Name: "attest", InToto: &v1beta1.InToto{Type: predicateType}}
	tests := []struct {
		name        string
		attestation *v1beta1.Attestation
	}{
		{name: "signature"},
		{name: "attestation", attestation: &attestation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := imagetest.NewRegistry(t)
			image, attestor := signedV3Image(t, reg)

			ivCache, err := imageverifycache.New(
				imageverifycache.WithMaxSize(0),
				imageverifycache.WithTTLDuration(0),
				imageverifycache.WithNegativeTTLDuration(time.Minute),
			)
			require.NoError(t, err)

			pol := &v1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "test-ivpol"}}
			verifier := cosign.NewVerifier(nil, logr.Discard())
			verify := func() int64 {
				t.Helper()
				imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
				require.NoError(t, err)
				f := &IvFuncs{
					Adapter:         types.DefaultTypeAdapter,
					logger:          logr.Discard(),
					policy:          pol,
					cosignVerifier:  verifier,
					notaryVerifier:  &negTestNotaryVerifier{},
					attestationList: map[string]v1beta1.Attestation{attestation.Name: attestation},
				}
				rt := NewRuntimeForPolicy(context.Background(), f, imgCtx, ivCache, &ImageVerificationResults{})
				attestors := rt.functions.NativeToValue([]v1beta1.Attestor{attestor})
				var out ref.Val
				if tt.attestation == nil {
					out = rt.functions.verify_image_signature_string_stringarray(types.String(image), attestors)
				} else {
					out = rt.functions.verify_image_attestations_string_string_stringarray(types.String(image), types.String(tt.attestation.Name), attestors)
				}
				count, ok := out.Value().(int64)
				require.True(t, ok, "unexpected result %v", out)
				return count
			}

			reg.FailReferrers.Store(true)
			assert.Equal(t, int64(0), verify(), "verification fails while the referrers API is down")

			found, _, _, err := ivCache.GetNegative(image, []v1beta1.Attestor{attestor}, tt.attestation, "")
			require.NoError(t, err)
			assert.False(t, found, "a failure caused by the registry must not be negative-cached")

			reg.FailReferrers.Store(false)
			assert.Equal(t, int64(1), verify(), "the image verifies once the registry recovers")
		})
	}
}
