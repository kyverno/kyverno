package engine

import (
	"context"
	"testing"

	"github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	"github.com/stretchr/testify/require"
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
	nsReq := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "require-team"}}
	fc := &fakeVpolClient{nsPolicy: namespacedDenyMissingTeamLabelPolicy("require-team", "tenant-a")}
	rec := newReconciler(compiler.NewCompiler(), fc, nil, false)

	setNamespacedPolicies(t, true)
	_, err := rec.Reconcile(ctx, nsReq)
	require.NoError(t, err)
	got, err := rec.Fetch(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, got, "enabled: namespaced policy is loaded")

	// Turning the toggle off evicts the cached policy on the next reconcile.
	setNamespacedPolicies(t, false)
	_, err = rec.Reconcile(ctx, nsReq)
	require.NoError(t, err)
	got, err = rec.Fetch(ctx)
	require.NoError(t, err)
	require.Empty(t, got, "disabled: namespaced policy is dropped")
}
