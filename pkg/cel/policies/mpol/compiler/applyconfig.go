package compiler

import (
	"context"
	"fmt"

	cel "github.com/google/cel-go/cel"
	celtypes "github.com/google/cel-go/common/types"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	patch "k8s.io/apiserver/pkg/admission/plugin/policy/mutating/patch"
	"k8s.io/apiserver/pkg/cel/mutation/dynamic"
)

var applyConfigObjectType = celtypes.NewObjectType("Object")

type applyConfigPatcher struct {
	prog cel.Program
	// useServerSideApply routes the merge through the local guard-free implementation when set,
	// allowing atomic fields to be mutated. When false the upstream guarded implementation is used.
	useServerSideApply bool
}

func newApplyConfigPatcher(prog cel.Program, useServerSideApply bool) Patcher {
	return &applyConfigPatcher{
		prog:               prog,
		useServerSideApply: useServerSideApply,
	}
}

func (a *applyConfigPatcher) Patch(ctx context.Context, evalData map[string]any, patchRequest patch.Request, runtimeCELCostBudget int64) (runtime.Object, MutationEval, error) {
	out, _, err := a.prog.ContextEval(ctx, evalData)
	eval := MutationEval{Result: out}
	if err != nil {
		return nil, eval, err
	}

	// The compiler ensures that the return type is an ObjectVal with type name of "Object".
	objVal, ok := out.(*dynamic.ObjectVal)
	if !ok {
		// Should not happen since the compiler type checks the return type.
		return nil, eval, fmt.Errorf("unsupported return type from ApplyConfiguration expression: %v", out.Type())
	}

	err = objVal.CheckTypeNamesMatchFieldPathNames()
	if err != nil {
		return nil, eval, fmt.Errorf("type mismatch: %w", err)
	}

	value, ok := objVal.Value().(map[string]any)
	if !ok {
		return nil, eval, fmt.Errorf("invalid return type: %T", out)
	}

	patchObject := unstructured.Unstructured{Object: value}
	if gvk := patchRequest.VersionedAttributes.VersionedObject.Object().GetObjectKind().GroupVersionKind(); !gvk.Empty() {
		patchObject.SetGroupVersionKind(gvk)
	}

	mergeFn := patch.ApplyStructuredMergeDiff
	if a.useServerSideApply {
		mergeFn = applyStructuredMergeDiff
	}
	patched, err := mergeFn(patchRequest.TypeConverter, patchRequest.VersionedAttributes.VersionedObject.Object(), &patchObject)
	if err != nil {
		return nil, eval, fmt.Errorf("error applying patch: %w", err)
	}

	return patched, eval, nil
}
