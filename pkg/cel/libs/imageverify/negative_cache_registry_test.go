package imageverify

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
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
// referrer and returns its digest reference, its descriptor and the attestor
// that verifies it.
func signedV3Image(t *testing.T, reg *imagetest.Registry) (string, gcrv1.Descriptor, v1beta1.Attestor) {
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
	return reg.Repo.Digest(subject.Digest.String()).String(), subject, v1beta1.Attestor{
		Name: "signer",
		Cosign: &v1beta1.Cosign{
			Key:   &v1beta1.Key{Data: pubPEM},
			CTLog: &v1beta1.CTLog{InsecureIgnoreTlog: true},
		},
	}
}

// failReferrerManifests returns an outage that makes the registry answer the
// first referrer manifest it is asked for with first and every other referrer
// manifest with rest, so two referrers fail to load for different reasons.
func failReferrerManifests(first, rest int) func(*imagetest.Registry, gcrv1.Descriptor) {
	return func(reg *imagetest.Registry, subject gcrv1.Descriptor) {
		failManifests(reg, subject, first, rest)
	}
}

func failManifests(reg *imagetest.Registry, subject gcrv1.Descriptor, first, rest int) {
	var mu sync.Mutex
	statuses := map[string]int{}
	reg.SetFault(func(r *http.Request) int {
		_, ref, ok := strings.Cut(r.URL.Path, "/manifests/")
		if !ok || !strings.HasPrefix(ref, "sha256:") || ref == subject.Digest.String() {
			return 0
		}
		mu.Lock()
		defer mu.Unlock()
		if _, seen := statuses[ref]; !seen {
			statuses[ref] = rest
			if len(statuses) == 1 {
				statuses[ref] = first
			}
		}
		return statuses[ref]
	})
}

// Test_NegativeCache_ReferrersUnavailable covers registry failures while a
// correctly signed image is verified: the referrers API down, for signatures and
// for attestations, and two referrer manifests failing for different reasons.
// The failed verification must report every failure, must not be stored in the
// negative cache, and the image must verify again once the registry recovers.
func Test_NegativeCache_ReferrersUnavailable(t *testing.T) {
	attestation := v1beta1.Attestation{Name: "attest", InToto: &v1beta1.InToto{Type: predicateType}}
	failReferrers := func(reg *imagetest.Registry, _ gcrv1.Descriptor) { reg.FailReferrers.Store(true) }
	tests := []struct {
		name          string
		attestation   *v1beta1.Attestation
		extraReferrer bool
		outage        func(*imagetest.Registry, gcrv1.Descriptor)
		wantErrs      []string
	}{
		{
			name:     "signature, referrers API down",
			outage:   failReferrers,
			wantErrs: []string{"503 Service Unavailable"},
		},
		{
			name:        "attestation, referrers API down",
			attestation: &attestation,
			outage:      failReferrers,
			wantErrs:    []string{"503 Service Unavailable"},
		},
		{
			name:          "signature, two referrer manifests fail with 404 and 503",
			extraReferrer: true,
			outage:        failReferrerManifests(http.StatusNotFound, http.StatusServiceUnavailable),
			wantErrs:      []string{"image not found in registry", "503 Service Unavailable"},
		},
		{
			name:          "signature, two referrer manifests fail with 400 and 507",
			extraReferrer: true,
			outage:        failReferrerManifests(http.StatusBadRequest, http.StatusInsufficientStorage),
			wantErrs:      []string{"400 Bad Request", "507 Insufficient Storage"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := imagetest.NewRegistry(t)
			image, subject, attestor := signedV3Image(t, reg)
			if tt.extraReferrer {
				imagetest.PushReferrer(t, reg.Repo, subject, []byte(`{"unrelated":true}`), imagetest.BundleMediaType, imagetest.BundleMediaType)
			}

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
				rt := NewRuntimeForPolicy(context.Background(), f, imgCtx, ivCache, &ImageVerificationResults{}, nil, "")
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

			tt.outage(reg, subject)
			assert.Equal(t, int64(0), verify(), "verification fails during the outage")

			found, _, _, err := ivCache.GetNegative(image, []v1beta1.Attestor{attestor}, tt.attestation, "")
			require.NoError(t, err)
			assert.False(t, found, "a failure caused by the registry must not be negative-cached")

			// the verifier's error carries every registry failure, not only the first
			idf, err := imagedataloader.New(nil, nil, nil)
			require.NoError(t, err)
			img, err := idf.FetchImageData(context.Background(), image, nil, nil)
			require.NoError(t, err)
			var verr error
			if tt.attestation == nil {
				verr = verifier.VerifyImageSignature(context.Background(), img, &attestor)
			} else {
				verr = verifier.VerifyAttestationSignature(context.Background(), img, tt.attestation, &attestor)
			}
			require.Error(t, verr)
			for _, want := range tt.wantErrs {
				assert.Contains(t, verr.Error(), want)
			}

			reg.FailReferrers.Store(false)
			reg.SetFault(nil)
			assert.Equal(t, int64(1), verify(), "the image verifies once the registry recovers")
		})
	}
}
