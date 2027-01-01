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

// TestReconcile_NamespacedDisabledKeepsClusterPolicy checks that dropping a disabled namespaced policy evicts only
// that policy: a cluster-scoped policy with the same name stays cached.
func TestReconcile_NamespacedDisabledKeepsClusterPolicy(t *testing.T) {
	ctx := context.Background()
	cluster := &policiesv1beta1.MutatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "shared"}}
	namespaced := &policiesv1beta1.NamespacedMutatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "tenant-a"}}
	rec := newReconciler(&fakeClient{policy: cluster, nmpol: namespaced}, compiler.NewCompiler(), nil, false)
	clusterReq := reconcile.Request{NamespacedName: types.NamespacedName{Name: "shared"}}
	namespacedReq := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "shared"}}

	setNamespacedPolicies(t, true)
	for _, req := range []reconcile.Request{clusterReq, namespacedReq} {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.Len(t, rec.Fetch(ctx, false), 2, "enabled: both policies are loaded")

	setNamespacedPolicies(t, false)
	_, err := rec.Reconcile(ctx, namespacedReq)
	require.NoError(t, err)
	got := rec.Fetch(ctx, false)
	require.Len(t, got, 1, "disabled: only the namespaced policy is dropped")
	require.Equal(t, "shared", got[0].Policy.GetName())
	require.Empty(t, got[0].Policy.GetNamespace(), "the remaining policy is the cluster-scoped one")
	require.Contains(t, rec.policies, clusterReq.NamespacedName.String())
	require.NotContains(t, rec.policies, namespacedReq.NamespacedName.String())
}
