package engine

import (
	"context"
	"testing"

	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	eval "github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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
	scheme := runtime.NewScheme()
	require.NoError(t, policiesv1beta1.AddToScheme(scheme))
	policy := &policiesv1beta1.NamespacedImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-policy", Namespace: "tenant-a"},
		Spec:       autogennablePolicy("tenant-policy").Spec,
	}
	policy.Spec.Validations = []admissionregistrationv1.Validation{{Expression: "true"}}
	policy.Spec.ValidationConfigurations = policiesv1alpha1.ValidationConfiguration{VerifyDigest: ptr.To(false), Required: ptr.To(false), MutateDigest: ptr.To(false)}
	rec := newReconciler(eval.NewCompiler(nil), fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build(), nil, false)
	req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "tenant-policy"}}

	setNamespacedPolicies(t, true)
	_, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	got, err := rec.Fetch(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, got, "enabled: namespaced policy is loaded")

	// Turning the toggle off evicts the cached policy on the next reconcile.
	setNamespacedPolicies(t, false)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	got, err = rec.Fetch(ctx)
	require.NoError(t, err)
	require.Empty(t, got, "disabled: namespaced policy is dropped")
}
