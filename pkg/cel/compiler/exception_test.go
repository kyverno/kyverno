package compiler

import (
	"errors"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func testException(name string, images, allowedValues []string, expiresAt *metav1.Time) Exception {
	return Exception{
		Exception: &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				Images:        images,
				AllowedValues: allowedValues,
				ExpiresAt:     expiresAt,
			},
		},
	}
}

func TestEvaluateExceptions(t *testing.T) {
	t.Parallel()
	errFirst := errors.New("no such key: team")
	errSecond := errors.New("another match error")

	t.Run("error before full exemption still grants full exemption", func(t *testing.T) {
		t.Parallel()
		broken := testException("a-broken", nil, nil, nil)
		full := testException("z-full", nil, nil, nil)

		outcome, err := EvaluateExceptions(
			[]Exception{broken, full},
			true,
			func(ex Exception) (bool, error) {
				if ex.Exception.Name == "a-broken" {
					return false, errFirst
				}
				return true, nil
			},
			nil,
		)
		require.NoError(t, err)
		assert.True(t, outcome.FullExemption)
		assert.Equal(t, []*policiesv1beta1.PolicyException{full.Exception}, outcome.Matched)
		assert.Nil(t, outcome.AllowedImages)
		assert.Nil(t, outcome.AllowedValues)
	})

	t.Run("error after full exemption grants full exemption", func(t *testing.T) {
		t.Parallel()
		full := testException("a-full", nil, nil, nil)
		broken := testException("z-broken", nil, nil, nil)

		outcome, err := EvaluateExceptions(
			[]Exception{full, broken},
			true,
			func(ex Exception) (bool, error) {
				if ex.Exception.Name == "z-broken" {
					return false, errFirst
				}
				return true, nil
			},
			nil,
		)
		require.NoError(t, err)
		assert.True(t, outcome.FullExemption)
		assert.Equal(t, []*policiesv1beta1.PolicyException{full.Exception}, outcome.Matched)
	})

	t.Run("error with only partial exemption fails closed with first error", func(t *testing.T) {
		t.Parallel()
		broken1 := testException("a-broken", nil, nil, nil)
		partial := testException("b-partial", []string{"ghcr.io/kyverno/*"}, nil, nil)
		broken2 := testException("c-broken", nil, nil, nil)

		_, err := EvaluateExceptions(
			[]Exception{broken1, partial, broken2},
			true,
			func(ex Exception) (bool, error) {
				switch ex.Exception.Name {
				case "a-broken":
					return false, errFirst
				case "c-broken":
					return false, errSecond
				default:
					return true, nil
				}
			},
			nil,
		)
		require.ErrorIs(t, err, errFirst)
	})

	t.Run("refused exception and error before full exemption still grants full exemption", func(t *testing.T) {
		t.Parallel()
		broken := testException("a-broken", nil, nil, nil)
		refused := testException("b-refused", nil, nil, nil)
		full := testException("z-full", nil, nil, nil)

		outcome, err := EvaluateExceptions(
			[]Exception{broken, refused, full},
			true,
			func(ex Exception) (bool, error) {
				if ex.Exception.Name == "a-broken" {
					return false, errFirst
				}
				return true, nil
			},
			func(ex Exception) bool {
				return ex.Exception.Name != "b-refused"
			},
		)
		require.NoError(t, err)
		assert.True(t, outcome.FullExemption)
		assert.Equal(t, []*policiesv1beta1.PolicyException{full.Exception}, outcome.Matched)
	})

	t.Run("expired broken exception is skipped", func(t *testing.T) {
		t.Parallel()
		past := metav1.NewTime(time.Now().Add(-time.Hour))
		expired := testException("a-expired", nil, nil, &past)
		partial := testException("b-partial", nil, []string{"v1"}, nil)

		outcome, err := EvaluateExceptions(
			[]Exception{expired, partial},
			true,
			func(ex Exception) (bool, error) {
				if ex.Exception.Name == "a-expired" {
					return false, errFirst
				}
				return true, nil
			},
			nil,
		)
		require.NoError(t, err)
		assert.False(t, outcome.FullExemption)
		assert.Equal(t, []string{"v1"}, outcome.AllowedValues)
	})

	t.Run("supportsPartial false treats any matching exception as full exemption", func(t *testing.T) {
		t.Parallel()
		broken := testException("a-broken", nil, nil, nil)
		matched := testException("z-match", []string{"ignored"}, nil, nil)

		outcome, err := EvaluateExceptions(
			[]Exception{broken, matched},
			false,
			func(ex Exception) (bool, error) {
				if ex.Exception.Name == "a-broken" {
					return false, errFirst
				}
				return true, nil
			},
			nil,
		)
		require.NoError(t, err)
		assert.True(t, outcome.FullExemption)
		assert.Equal(t, []*policiesv1beta1.PolicyException{matched.Exception}, outcome.Matched)
	})
}

func TestCompileExceptionsSorted(t *testing.T) {
	t.Parallel()
	env, err := cel.NewEnv()
	require.NoError(t, err)

	exZB := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "b-name", Namespace: "z-ns"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "ok", Expression: "true"}},
		},
	}
	exAB := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "b-name", Namespace: "a-ns"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "ok", Expression: "true"}},
		},
	}
	exAA := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "a-name", Namespace: "a-ns"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "ok", Expression: "true"}},
		},
	}

	compiled, errs := CompileExceptions(env, []*policiesv1beta1.PolicyException{exZB, exAB, exAA})
	require.Empty(t, errs)
	require.Len(t, compiled, 3)
	assert.Equal(t, []*policiesv1beta1.PolicyException{exAA, exAB, exZB}, []*policiesv1beta1.PolicyException{
		compiled[0].Exception,
		compiled[1].Exception,
		compiled[2].Exception,
	})
}
