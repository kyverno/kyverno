package engine

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func setNamespacedPolicies(t *testing.T, enabled bool) {
	t.Helper()
	prev := namespacedPoliciesEnabled
	namespacedPoliciesEnabled = func() bool { return enabled }
	t.Cleanup(func() { namespacedPoliciesEnabled = prev })
}

func TestReconcile_NamespacedPolicyDisabled(t *testing.T) {
	ctx := context.Background()
	nmp := &policiesv1beta1.NamespacedMutatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "nmpol", Namespace: "tenant-a"}}
	rec := newReconciler(&fakeClient{nmpol: nmp}, compiler.NewCompiler(), nil, false)
	req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "nmpol"}}

	setNamespacedPolicies(t, true)
	_, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NotEmpty(t, rec.policies, "enabled: namespaced policy is loaded")

	// Turning the toggle off evicts the cached policy on the next reconcile.
	setNamespacedPolicies(t, false)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Empty(t, rec.policies, "disabled: namespaced policy is dropped")
	require.Empty(t, rec.Fetch(ctx, false))
}
