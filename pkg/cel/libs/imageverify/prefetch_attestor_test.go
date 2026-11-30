package imageverify

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/image/verification/variables"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/cel/lazy"
)

// TestPrefetchMatchesAttestorsSeenByCEL follows the evaluator: the attestor is
// compiled, exposed to CEL through a lazy map, and resolved in Go for the
// prefetch. The prefetched outcomes are only used if the attestor CEL passes to
// verifyImageSignatures keys the same as the one resolved in Go; otherwise every
// image would be verified twice.
func TestPrefetchMatchesAttestorsSeenByCEL(t *testing.T) {
	t.Parallel()
	env, err := cel.NewEnv(Lib(),
		cel.Variable("images", cel.ListType(cel.StringType)),
		cel.Variable("attestors", cel.MapType(cel.StringType, cel.DynType)),
	)
	require.NoError(t, err)
	spec := []policiesv1beta1.Attestor{{
		Name: "cosign-key",
		Cosign: &policiesv1beta1.Cosign{
			Key:   &policiesv1beta1.Key{Data: "-----BEGIN PUBLIC KEY-----\nMIICIjANBgkqhkiG9w0BAQEFAAOCAg8AMIICCgKCAgEA\n-----END PUBLIC KEY-----"},
			CTLog: &policiesv1beta1.CTLog{InsecureIgnoreTlog: true, InsecureIgnoreSCT: true},
		},
	}}
	compiled, errs := variables.CompileAttestors(field.NewPath("spec", "attestors"), spec, env)
	require.Empty(t, errs)

	images, unsigned := podImages(12)
	policy := &policiesv1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "test"}}
	ivFuncs := mustNewIvFuncs(t, logr.Discard(), policy, nil, env.CELTypeAdapter(), nil)
	imgs := newLatencyImages(5 * time.Millisecond)
	verifier := &latencyVerifier{delay: 5 * time.Millisecond, images: imgs, unsigned: unsigned}
	r := NewRuntimeForPolicy(context.Background(), ivFuncs, imgs, nil, NewImageVerificationResults())
	r.functions.cosignVerifier = verifier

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
	resolved := make([]policiesv1beta1.Attestor, 0, len(compiled))
	for _, attestor := range compiled {
		value, err := attestor.Evaluate(context.Background(), data)
		require.NoError(t, err)
		resolved = append(resolved, value)
	}

	r.PrefetchImageSignatures(images, resolved, 4)
	require.Equal(t, int32(len(images)), verifier.calls.Load())

	ast, issues := env.Compile(`images.map(i, verifyImageSignatures(i, [attestors["cosign-key"]]))`)
	require.NoError(t, issues.Err())
	program, err := env.Program(ast)
	require.NoError(t, err)
	r.BeginValidation()
	out, _, err := program.Eval(data)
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
	require.Equal(t, int32(len(images)), verifier.calls.Load(), "CEL must use the prefetched outcomes, not verify again")
}
