package compiler

import (
	"errors"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestEvaluateExceptionsOrderIndependence(t *testing.T) {
	firstErr := errors.New("first match error")
	secondErr := errors.New("second match error")

	makeEx := func(name string, images ...string) Exception {
		return Exception{
			Exception: &policiesv1beta1.PolicyException{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec:       policiesv1beta1.PolicyExceptionSpec{Images: images},
			},
		}
	}

	matchResults := map[string]struct {
		match bool
		err   error
	}{
		"a-broken":     {err: firstErr},
		"b-broken":     {err: secondErr},
		"full-exempt":  {match: true},
		"partial-only": {match: true},
		"non-match":    {match: false},
		"refused-full": {match: true},
	}

	matchFn := func(ex Exception) (bool, error) {
		res := matchResults[ex.Exception.Name]
		return res.match, res.err
	}
	acceptFn := func(ex Exception) bool {
		return ex.Exception.Name != "refused-full"
	}

	t.Run("errored exception before full exemption", func(t *testing.T) {
		outcome, err := EvaluateExceptions(
			[]Exception{makeEx("a-broken"), makeEx("full-exempt")},
			true,
			matchFn,
			acceptFn,
		)
		if err != nil {
			t.Fatalf("expected nil error when full exemption matches, got %v", err)
		}
		if !outcome.FullExemption || len(outcome.Matched) != 1 || outcome.Matched[0].Name != "full-exempt" {
			t.Fatalf("unexpected outcome: %#v", outcome)
		}
	})

	t.Run("errored exception after full exemption", func(t *testing.T) {
		outcome, err := EvaluateExceptions(
			[]Exception{makeEx("full-exempt"), makeEx("a-broken")},
			true,
			matchFn,
			acceptFn,
		)
		if err != nil {
			t.Fatalf("expected nil error when full exemption matches, got %v", err)
		}
		if !outcome.FullExemption || len(outcome.Matched) != 1 || outcome.Matched[0].Name != "full-exempt" {
			t.Fatalf("unexpected outcome: %#v", outcome)
		}
	})

	t.Run("errored exception with only partial exemption stays fail-closed", func(t *testing.T) {
		_, err := EvaluateExceptions(
			[]Exception{makeEx("partial-only", "nginx:*"), makeEx("a-broken")},
			true,
			matchFn,
			acceptFn,
		)
		if !errors.Is(err, firstErr) {
			t.Fatalf("expected %v, got %v", firstErr, err)
		}
	})

	t.Run("partial exemption treated as full when supportsPartial is false", func(t *testing.T) {
		outcome, err := EvaluateExceptions(
			[]Exception{makeEx("a-broken"), makeEx("partial-only", "nginx:*")},
			false,
			matchFn,
			nil,
		)
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		if !outcome.FullExemption || len(outcome.Matched) != 1 {
			t.Fatalf("unexpected outcome: %#v", outcome)
		}
	})

	t.Run("multiple match errors preserve first error in sorted order", func(t *testing.T) {
		_, err := EvaluateExceptions(
			[]Exception{makeEx("b-broken"), makeEx("a-broken"), makeEx("non-match")},
			true,
			matchFn,
			acceptFn,
		)
		if !errors.Is(err, firstErr) {
			t.Fatalf("expected first error %v, got %v", firstErr, err)
		}
	})

	t.Run("refused full exemption does not suppress error or grant exemption", func(t *testing.T) {
		_, err := EvaluateExceptions(
			[]Exception{makeEx("refused-full"), makeEx("a-broken")},
			true,
			matchFn,
			acceptFn,
		)
		if !errors.Is(err, firstErr) {
			t.Fatalf("expected %v when full exemption refused, got %v", firstErr, err)
		}

		outcome, err := EvaluateExceptions(
			[]Exception{makeEx("refused-full"), makeEx("a-broken"), makeEx("full-exempt")},
			true,
			matchFn,
			acceptFn,
		)
		if err != nil || !outcome.FullExemption || len(outcome.Matched) != 1 || outcome.Matched[0].Name != "full-exempt" {
			t.Fatalf("expected fallback full exemption after refusal+error, got outcome=%#v err=%v", outcome, err)
		}
	})
}
