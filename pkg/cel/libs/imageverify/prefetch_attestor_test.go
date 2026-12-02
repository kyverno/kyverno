package imageverify

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/image/verification/variables"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/cel/lazy"
)

const testPublicKey = "-----BEGIN PUBLIC KEY-----\nMIICIjANBgkqhkiG9w0BAQEFAAOCAg8AMIICCgKCAgEA\n-----END PUBLIC KEY-----"

// recordingNotary fails for unsigned images like latencyVerifier, and records the
// certificate material each verification received.
type recordingNotary struct {
	images   *latencyImages
	unsigned map[string]bool
	calls    atomic.Int32
	mu       sync.Mutex
	material map[string]bool
}

func (n *recordingNotary) VerifyImageSignature(_ context.Context, img *imagedataloader.ImageData, certs, tsaCerts string) error {
	n.calls.Add(1)
	n.mu.Lock()
	n.material[certs+"|"+tsaCerts] = true
	n.mu.Unlock()
	if image := n.images.nameOf(img); n.unsigned[image] {
		return fmt.Errorf("no signatures found for %s", image)
	}
	return nil
}

func (n *recordingNotary) VerifyAttestationSignature(context.Context, *imagedataloader.ImageData, string, string, string) ([]gcrv1.Descriptor, error) {
	return nil, errors.New("not used")
}

// TestPrefetchMatchesAttestorsSeenByCEL follows the evaluator: the attestor is
// compiled, exposed to CEL through a lazy map, and resolved in Go for the
// prefetch. The prefetched outcomes are only used if the attestor CEL passes to
// verifyImageSignatures keys the same as the one resolved in Go; otherwise every
// image would be verified twice.
func TestPrefetchMatchesAttestorsSeenByCEL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		attestor policiesv1beta1.Attestor
		// certificate material the notary verifier must receive, as "certs|tsaCerts"
		notaryMaterial string
		// the attestor fails to resolve: nothing is prefetched and CEL reports the error
		resolveErr bool
	}{{
		name: "cosign key data",
		attestor: policiesv1beta1.Attestor{Name: "signer", Cosign: &policiesv1beta1.Cosign{
			Key:   &policiesv1beta1.Key{Data: testPublicKey},
			CTLog: &policiesv1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true},
		}},
	}, {
		name: "cosign key from an expression",
		attestor: policiesv1beta1.Attestor{Name: "signer", Cosign: &policiesv1beta1.Cosign{
			Key:   &policiesv1beta1.Key{Expression: fmt.Sprintf("%q", testPublicKey)},
			CTLog: &policiesv1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true},
		}},
	}, {
		name: "notary certs",
		attestor: policiesv1beta1.Attestor{Name: "signer", Notary: &policiesv1beta1.Notary{
			Certs: &policiesv1beta1.StringOrExpression{Value: "notary-cert"},
		}},
		notaryMaterial: "notary-cert|",
	}, {
		name: "notary certs and tsa certs",
		attestor: policiesv1beta1.Attestor{Name: "signer", Notary: &policiesv1beta1.Notary{
			Certs:    &policiesv1beta1.StringOrExpression{Value: "notary-cert"},
			TSACerts: &policiesv1beta1.StringOrExpression{Value: "tsa-cert"},
		}},
		notaryMaterial: "notary-cert|tsa-cert",
	}, {
		name: "notary certs from an expression",
		attestor: policiesv1beta1.Attestor{Name: "signer", Notary: &policiesv1beta1.Notary{
			Certs: &policiesv1beta1.StringOrExpression{Expression: `"notary-" + "cert"`},
		}},
		notaryMaterial: "notary-cert|",
	}, {
		name: "key expression fails to resolve",
		attestor: policiesv1beta1.Attestor{Name: "signer", Cosign: &policiesv1beta1.Cosign{
			Key: &policiesv1beta1.Key{Expression: "images[100]"},
		}},
		resolveErr: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env, err := cel.NewEnv(Lib(),
				cel.Variable("images", cel.ListType(cel.StringType)),
				cel.Variable("attestors", cel.MapType(cel.StringType, cel.DynType)),
			)
			require.NoError(t, err)
			compiled, errs := variables.CompileAttestors(field.NewPath("spec", "attestors"), []policiesv1beta1.Attestor{tt.attestor}, env)
			require.Empty(t, errs)

			images, unsigned := podImages(12)
			policy := &policiesv1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "test"}}
			ivFuncs := mustNewIvFuncs(t, logr.Discard(), policy, nil, env.CELTypeAdapter(), nil)
			imgs := newLatencyImages(5 * time.Millisecond)
			cosign := &latencyVerifier{delay: 5 * time.Millisecond, images: imgs, unsigned: unsigned}
			notary := &recordingNotary{images: imgs, unsigned: unsigned, material: map[string]bool{}}
			r := NewRuntimeForPolicy(context.Background(), ivFuncs, imgs, nil, NewImageVerificationResults())
			r.functions.cosignVerifier = cosign
			r.functions.notaryVerifier = notary
			calls := func() int32 { return cosign.calls.Load() + notary.calls.Load() }

			data := map[string]any{RuntimeKey: r, "images": images}
			// as in evaluator.EvaluateWithActivation
			attestors := lazy.NewMapValue(cel.DynType)
			for _, attestor := range compiled {
				attestors.Append(attestor.Key, func(*lazy.MapValue) ref.Val {
					value, err := attestor.Evaluate(context.Background(), data)
					if err != nil {
						return types.WrapErr(err)
					}
					return value
				})
			}
			data["attestors"] = attestors
			// as in the evaluator: attestors that fail to resolve are not prefetched
			resolved := make([]policiesv1beta1.Attestor, 0, len(compiled))
			for _, attestor := range compiled {
				value, err := attestor.Evaluate(context.Background(), data)
				require.Equal(t, tt.resolveErr, err != nil, "resolve error: %v", err)
				if err == nil {
					resolved = append(resolved, value)
				}
			}

			r.PrefetchImageSignatures(images, resolved, 4)
			if tt.resolveErr {
				require.Zero(t, calls(), "an attestor that fails to resolve must not be prefetched")
			} else {
				require.Equal(t, int32(len(images)), calls())
			}

			ast, issues := env.Compile(`images.map(i, verifyImageSignatures(i, [attestors["signer"]]))`)
			require.NoError(t, issues.Err())
			program, err := env.Program(ast)
			require.NoError(t, err)
			r.BeginValidation()
			out, _, err := program.Eval(data)
			if tt.resolveErr {
				require.Error(t, err, "CEL must still report the resolution error")
				require.Zero(t, calls())
				return
			}
			require.NoError(t, err)
			native, err := out.ConvertToNative(sliceOfAny)
			require.NoError(t, err)
			for i, count := range native.([]any) {
				want := int64(1)
				if unsigned[images[i]] {
					want = 0
				}
				require.Equal(t, want, count, images[i])
			}
			require.Equal(t, int32(len(images)), calls(), "CEL must use the prefetched outcomes, not verify again")
			if tt.notaryMaterial != "" {
				require.Equal(t, map[string]bool{tt.notaryMaterial: true}, notary.material)
			}
		})
	}
}
