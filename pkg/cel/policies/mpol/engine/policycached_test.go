package engine

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// TestReconcile_PolicyCachedCondition verifies that a replica that fails to compile a
// MutatingPolicy sets PolicyCached to False and status.ready to false, still returns the compile
// error so the policy is requeued, and sets the condition back to True once the policy compiles.
func TestReconcile_PolicyCachedCondition(t *testing.T) {
	ctx := context.Background()
	policy := mutationPolicy("broken")
	policy.Spec.Mutations[0].ApplyConfiguration.Expression = "Object{"
	cl := fake.NewClientBuilder().
		WithScheme(warmUpTestScheme(t)).
		WithObjects(policy).
		WithStatusSubresource(&policiesv1beta1.MutatingPolicy{}).
		Build()
	rec := newReconciler(cl, compiler.NewCompiler(), nil, false)
	WithPolicyCachedCondition()(rec)
	key := types.NamespacedName{Name: policy.Name}

	_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.Error(t, err)
	var got policiesv1beta1.MutatingPolicy
	require.NoError(t, cl.Get(ctx, key, &got))
	cond := meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Contains(t, cond.Message, "Policy failed to compile")
	require.NotNil(t, got.Status.ConditionStatus.Ready)
	assert.False(t, *got.Status.ConditionStatus.Ready)

	got.Spec = mutationPolicy("broken").Spec
	require.NoError(t, cl.Update(ctx, &got))
	_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, key, &got))
	cond = meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.NotEmpty(t, rec.Fetch(ctx, false))
}
