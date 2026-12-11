package imageverify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	cosignverifier "github.com/kyverno/kyverno/pkg/image/verifiers/ivpol/cosign"
	"github.com/kyverno/kyverno/test/integration/framework/imagetest"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	faultReferrers     = "referrers"
	faultTruncatedBody = "truncated"
	negTestAttestation = "slsa"
)

type fixedImageContext struct {
	imagedataloader.ImageContext
	img *imagedataloader.ImageData
}

func (c *fixedImageContext) Get(context.Context, string, []remote.Option, []name.Option) (*imagedataloader.ImageData, error) {
	return c.img, nil
}

// Test_VerifyImage_RegistryFailures_AreNotNegativelyCached covers #19191 end to
// end against an in-process registry: both a 503 on the referrers endpoint and a
// response body cut short must surface as transient errors for signature and
// attestation verification, and must not be served from the negative cache once
// the registry recovers.
func Test_VerifyImage_RegistryFailures_AreNotNegativelyCached(t *testing.T) {
	vs := imagetest.NewVirtualSigstore(t)
	trustedRoot := vs.TrustedRootJSON(t)
	attestor := v1beta1.Attestor{Name: "private-sigstore", Cosign: &v1beta1.Cosign{
		Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{
			Issuer:  imagetest.DefaultIssuer,
			Subject: imagetest.DefaultSubject,
		}}},
		CTLog:       &v1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true},
		TrustedRoot: &v1beta1.StringOrExpression{Value: trustedRoot},
	}}
	attestation := &v1beta1.Attestation{Name: negTestAttestation, InToto: &v1beta1.InToto{Type: imagetest.DefaultPredicateType}}

	cases := []struct {
		name        string
		fault       string
		wantErr     string
		attestation *v1beta1.Attestation
	}{
		{name: "referrers failure signature", fault: faultReferrers, wantErr: "failed to list image referrers"},
		{name: "referrers failure attestation", fault: faultReferrers, wantErr: "failed to list image referrers", attestation: attestation},
		{name: "truncated response signature", fault: faultTruncatedBody, wantErr: "failed to read bundle layer"},
		{name: "truncated response attestation", fault: faultTruncatedBody, wantErr: "failed to read bundle layer", attestation: attestation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var armed atomic.Bool
			inner := registry.New(registry.WithReferrersSupport(true))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if armed.Load() && r.Method == http.MethodGet {
					switch {
					case tc.fault == faultReferrers && strings.Contains(r.URL.Path, "/referrers/"):
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					case tc.fault == faultTruncatedBody && strings.Contains(r.URL.Path, "/blobs/sha256:"):
						// Advertise the full blob size, then send only half of it, so the
						// reader reports unexpected EOF as a mid-stream truncation would.
						rec := httptest.NewRecorder()
						inner.ServeHTTP(rec, r)
						body := rec.Body.Bytes()
						for k, v := range rec.Header() {
							w.Header()[k] = v
						}
						w.Header().Set("Content-Length", strconv.Itoa(len(body)))
						w.WriteHeader(rec.Code)
						if len(body) > 1 {
							_, _ = w.Write(body[:len(body)/2])
						}
						return
					}
				}
				inner.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/test/img")
			require.NoError(t, err)

			subject := imagetest.PushSubject(t, repo, "subject")
			imagetest.PushReferrer(t, repo, subject,
				vs.SignKeylessBundle(t, subject.Digest.Hex, imagetest.DefaultSubject, imagetest.DefaultIssuer, imagetest.DefaultPredicateType),
				imagetest.BundleMediaType, imagetest.BundleMediaType)

			loader, err := imagedataloader.New(nil, nil, nil)
			require.NoError(t, err)
			img, err := loader.FetchImageData(context.TODO(), repo.Tag("subject").String(), nil, nil)
			require.NoError(t, err)

			// Fixture sanity: the bundle verifies while the registry is healthy.
			require.NoError(t, cosignverifier.NewVerifier(nil, logr.Discard()).VerifyImageSignature(context.TODO(), img, &attestor))

			ivCache, err := imageverifycache.New(
				imageverifycache.WithMaxSize(0),
				imageverifycache.WithTTLDuration(0),
				imageverifycache.WithNegativeTTLDuration(time.Minute),
			)
			require.NoError(t, err)
			imgCtx := &fixedImageContext{img: img}
			pol := &v1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "test-ivpol", Namespace: "ns-a"}}
			newRuntime := func() Runtime {
				f := &IvFuncs{
					Adapter:        types.DefaultTypeAdapter,
					logger:         logr.Discard(),
					policy:         pol,
					cosignVerifier: cosignverifier.NewVerifier(nil, logr.Discard()),
					notaryVerifier: &negTestNotaryVerifier{},
				}
				if tc.attestation != nil {
					f.attestationList = map[string]v1beta1.Attestation{tc.attestation.Name: *tc.attestation}
				}
				return NewRuntimeForPolicy(context.Background(), f, imgCtx, ivCache, &ImageVerificationResults{})
			}
			imageRef := repo.Digest(subject.Digest.String()).String()
			verify := func(rt Runtime) ref.Val {
				attestors := rt.functions.NativeToValue([]v1beta1.Attestor{attestor})
				if tc.attestation == nil {
					return rt.functions.verify_image_signature_string_stringarray(types.String(imageRef), attestors)
				}
				return rt.functions.verify_image_attestations_string_string_stringarray(types.String(imageRef), types.String(tc.attestation.Name), attestors)
			}

			armed.Store(true)
			rt1 := newRuntime()
			out1 := verify(rt1)
			assert.Equal(t, int64(0), out1.Value())
			assert.Contains(t, rt1.VerificationDiagnostics(), tc.wantErr)
			assert.NotContains(t, rt1.VerificationDiagnostics(), "no signatures found")
			if tc.fault == faultTruncatedBody {
				assert.Contains(t, rt1.VerificationDiagnostics(), "unexpected EOF")
			}

			armed.Store(false)
			rt2 := newRuntime()
			out2 := verify(rt2)
			assert.Equal(t, int64(1), out2.Value(), "the transient registry failure must not be served from the negative cache")
			if tc.attestation != nil {
				payload, err := img.GetPayload(*tc.attestation)
				require.NoError(t, err, "the verified attestation payload must be available after recovery")
				assert.NotNil(t, payload)
			}
		})
	}
}
