package compiler

import (
	"context"
	"errors"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type valueProgram struct{}

func (v *valueProgram) Eval(_ any) (ref.Val, *cel.EvalDetails, error) { return nil, nil, nil }
func (v *valueProgram) ContextEval(_ context.Context, _ any) (ref.Val, *cel.EvalDetails, error) {
	return types.String("test"), nil, nil
}
func (v *valueProgram) ConcurrentEval(_ context.Context, _ any) <-chan cel.EvalResult { return nil }

type errorProgram struct{}

func (e *errorProgram) Eval(_ any) (ref.Val, *cel.EvalDetails, error) { return nil, nil, nil }
func (e *errorProgram) ContextEval(_ context.Context, _ any) (ref.Val, *cel.EvalDetails, error) {
	return nil, nil, errors.New("forced variable error")
}
func (e *errorProgram) ConcurrentEval(_ context.Context, _ any) <-chan cel.EvalResult { return nil }

type trueProgram struct{}

func (t *trueProgram) Eval(_ any) (ref.Val, *cel.EvalDetails, error) {
	return types.Bool(true), nil, nil
}
func (t *trueProgram) ContextEval(_ context.Context, _ any) (ref.Val, *cel.EvalDetails, error) {
	return types.Bool(true), nil, nil
}
func (t *trueProgram) ConcurrentEval(_ context.Context, _ any) <-chan cel.EvalResult { return nil }

type falseProgram struct{}

func (f *falseProgram) Eval(_ any) (ref.Val, *cel.EvalDetails, error) {
	return types.Bool(false), nil, nil
}
func (f *falseProgram) ContextEval(_ context.Context, _ any) (ref.Val, *cel.EvalDetails, error) {
	return types.Bool(false), nil, nil
}
func (f *falseProgram) ConcurrentEval(_ context.Context, _ any) <-chan cel.EvalResult { return nil }

type evalErrorProgram struct{}

func (e *evalErrorProgram) Eval(_ any) (ref.Val, *cel.EvalDetails, error) {
	return nil, nil, errors.New("forced match error")
}
func (e *evalErrorProgram) ContextEval(_ context.Context, _ any) (ref.Val, *cel.EvalDetails, error) {
	return nil, nil, errors.New("forced match error")
}
func (e *evalErrorProgram) ConcurrentEval(_ context.Context, _ any) <-chan cel.EvalResult { return nil }

func TestEvaluate(t *testing.T) {
	ctx := context.Background()
	obj := unstructured.Unstructured{}
	ns := unstructured.Unstructured{}
	ctxLib := &libs.FakeContextProvider{}

	t.Run("variable returns value", func(t *testing.T) {
		p := &Policy{variables: map[string]cel.Program{"test": &valueProgram{}}}
		result, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.NoError(t, err)
		require.NotNil(t, result)
	})

	t.Run("variable returns error", func(t *testing.T) {
		p := &Policy{variables: map[string]cel.Program{"test": &errorProgram{}}}
		result, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.NoError(t, err)
		require.NotNil(t, result)
	})

	t.Run("match returns true (conditions)", func(t *testing.T) {
		p := &Policy{conditions: []cel.Program{&trueProgram{}}}
		result, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.NoError(t, err)
		require.True(t, result.Result)
	})

	t.Run("match returns false (conditions)", func(t *testing.T) {
		p := &Policy{conditions: []cel.Program{&falseProgram{}}}
		result, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.NoError(t, err)
		require.False(t, result.Result)
	})

	t.Run("match returns error (conditions)", func(t *testing.T) {
		p := &Policy{conditions: []cel.Program{&evalErrorProgram{}}}
		result, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.Error(t, err)
		require.Nil(t, result)
	})

	t.Run("exception match returns true", func(t *testing.T) {
		p := &Policy{
			exceptions: []compiler.Exception{{
				Exception:       &policiesv1beta1.PolicyException{},
				MatchConditions: []cel.Program{&trueProgram{}},
			}},
		}
		result, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.NoError(t, err)
		require.Len(t, result.Exceptions, 1)
	})

	t.Run("exception match returns false", func(t *testing.T) {
		p := &Policy{
			exceptions: []compiler.Exception{{
				Exception:       &policiesv1beta1.PolicyException{},
				MatchConditions: []cel.Program{&falseProgram{}},
			}},
		}
		result, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.NoError(t, err)
		require.Empty(t, result.Exceptions)
	})

	t.Run("exception match returns error", func(t *testing.T) {
		p := &Policy{
			exceptions: []compiler.Exception{{
				Exception:       &policiesv1beta1.PolicyException{},
				MatchConditions: []cel.Program{&evalErrorProgram{}},
			}},
		}
		result, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.Error(t, err)
		require.Nil(t, result)
	})
}

// mock Programs

type boolProgram struct {
	result bool
}

func (b *boolProgram) Eval(_ any) (ref.Val, *cel.EvalDetails, error) {
	return nil, nil, nil
}
func (b *boolProgram) ContextEval(_ context.Context, _ any) (ref.Val, *cel.EvalDetails, error) {
	return types.Bool(b.result), nil, nil
}
func (b *boolProgram) ConcurrentEval(_ context.Context, _ any) <-chan cel.EvalResult { return nil }

type errorEvalProgram struct{}

func (e *errorEvalProgram) Eval(_ any) (ref.Val, *cel.EvalDetails, error) {
	return nil, nil, nil
}
func (e *errorEvalProgram) ContextEval(_ context.Context, _ any) (ref.Val, *cel.EvalDetails, error) {
	return nil, nil, errors.New("eval error")
}
func (e *errorEvalProgram) ConcurrentEval(_ context.Context, _ any) <-chan cel.EvalResult { return nil }

type errorConvertProgram struct{}

func (e *errorConvertProgram) Eval(_ any) (ref.Val, *cel.EvalDetails, error) {
	return nil, nil, nil
}
func (e *errorConvertProgram) ContextEval(_ context.Context, _ any) (ref.Val, *cel.EvalDetails, error) {
	return types.String("notBool"), nil, nil
}
func (e *errorConvertProgram) ConcurrentEval(_ context.Context, _ any) <-chan cel.EvalResult {
	return nil
}

func TestMatch(t *testing.T) {
	ctx := context.TODO()
	p := &Policy{}
	data := map[string]any{}

	t.Run("single condition true", func(t *testing.T) {
		result, err := p.match(ctx, data, []cel.Program{&boolProgram{true}}, nil)
		require.NoError(t, err)
		require.True(t, result)
	})

	t.Run("single condition false", func(t *testing.T) {
		result, err := p.match(ctx, data, []cel.Program{&boolProgram{false}}, nil)
		require.NoError(t, err)
		require.False(t, result)
	})

	t.Run("condition with eval error", func(t *testing.T) {
		result, err := p.match(ctx, data, []cel.Program{&errorEvalProgram{}}, nil)
		require.Error(t, err)
		require.False(t, result)
		require.Contains(t, err.Error(), "eval error")
	})

	t.Run("multiple errors combined", func(t *testing.T) {
		conditions := []cel.Program{
			&errorEvalProgram{},
			&errorConvertProgram{},
		}
		result, err := p.match(ctx, data, conditions, nil)
		require.Error(t, err)
		require.False(t, result)
	})
}

func TestEvaluate_ExceptionMatchErrorOrder(t *testing.T) {
	ctx := context.Background()
	obj := unstructured.Unstructured{}
	ns := unstructured.Unstructured{}
	ctxLib := &libs.FakeContextProvider{}

	brokenEx := &policiesv1beta1.PolicyException{}
	brokenEx.SetName("a-broken")
	fullEx := &policiesv1beta1.PolicyException{}
	fullEx.SetName("z-full")

	t.Run("broken exception before matching exemption still exempts", func(t *testing.T) {
		p := &Policy{
			exceptions: []compiler.Exception{
				{MatchConditions: []cel.Program{&evalErrorProgram{}}, Exception: brokenEx},
				{MatchConditions: []cel.Program{&trueProgram{}}, Exception: fullEx},
			},
		}
		res, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, []*policiesv1beta1.PolicyException{fullEx}, res.Exceptions)
	})

	t.Run("broken exception without matching exemption returns error", func(t *testing.T) {
		p := &Policy{
			exceptions: []compiler.Exception{
				{MatchConditions: []cel.Program{&evalErrorProgram{}}, Exception: brokenEx},
				{MatchConditions: []cel.Program{&falseProgram{}}, Exception: fullEx},
			},
		}
		_, err := p.Evaluate(ctx, obj, &ns, ctxLib)
		require.Error(t, err)
	})
}
