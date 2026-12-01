package engine

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func policyCachedTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(warmUpTestScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&policiesv1beta1.ValidatingPolicy{}, &policiesv1beta1.NamespacedValidatingPolicy{}).
		Build()
}

func reconcileVpol(t *testing.T, rec *reconciler, key types.NamespacedName) error {
	t.Helper()
	_, err := rec.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	return err
}

func getVpol(t *testing.T, cl client.Client, name string) *policiesv1beta1.ValidatingPolicy {
	t.Helper()
	var vpol policiesv1beta1.ValidatingPolicy
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: name}, &vpol))
	return &vpol
}

// TestReconcile_PolicyCachedCondition verifies that a replica that fails to compile a policy sets
// PolicyCached to False and status.ready to false, and that a later successful compile sets the
// condition back to True.
func TestReconcile_PolicyCachedCondition(t *testing.T) {
	ready := true
	policy := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "broken"},
		Spec:       jsonPolicySpec("object.("),
		Status: policiesv1beta1.ValidatingPolicyStatus{
			ConditionStatus: policiesv1beta1.ConditionStatus{
				Ready: &ready,
				Conditions: []metav1.Condition{{
					Type:   string(policiesv1beta1.PolicyConditionTypeWebhookConfigured),
					Status: metav1.ConditionTrue,
					Reason: "Succeeded",
				}},
			},
		},
	}
	cl := policyCachedTestClient(t, policy)
	rec := newReconciler(compiler.NewCompiler(), cl, nil, false)
	WithPolicyCachedCondition()(rec)
	key := types.NamespacedName{Name: policy.Name}

	require.NoError(t, reconcileVpol(t, rec, key))
	got := getVpol(t, cl, policy.Name)
	cond := meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "Failed", cond.Reason)
	assert.Contains(t, cond.Message, "Policy failed to compile")
	require.NotNil(t, got.Status.ConditionStatus.Ready)
	assert.False(t, *got.Status.ConditionStatus.Ready)
	assert.NotNil(t, meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypeWebhookConfigured)),
		"other conditions must be kept")
	assert.Empty(t, fetchedNames(t, rec))

	// a second failed compile with the same error doesn't write again
	rv := got.ResourceVersion
	require.NoError(t, reconcileVpol(t, rec, key))
	assert.Equal(t, rv, getVpol(t, cl, policy.Name).ResourceVersion)

	// fixing the policy sets the condition back to True
	got.Spec = jsonPolicySpec("true")
	require.NoError(t, cl.Update(context.Background(), got))
	require.NoError(t, reconcileVpol(t, rec, key))
	got = getVpol(t, cl, policy.Name)
	cond = meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, []string{policy.Name}, fetchedNames(t, rec))
}

// TestReconcile_PolicyCachedCondition_NoWrite verifies that the reconciler doesn't write the
// status of a policy that compiles and has no PolicyCached condition, and never writes it when the
// option is off.
func TestReconcile_PolicyCachedCondition_NoWrite(t *testing.T) {
	tests := []struct {
		name   string
		expr   string
		option bool
	}{
		{name: "compiles", expr: "true", option: true},
		{name: "fails without option", expr: "object.(", option: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "p"},
				Spec:       jsonPolicySpec(tt.expr),
			}
			cl := policyCachedTestClient(t, policy)
			rec := newReconciler(compiler.NewCompiler(), cl, nil, false)
			if tt.option {
				WithPolicyCachedCondition()(rec)
			}
			rv := getVpol(t, cl, policy.Name).ResourceVersion
			require.NoError(t, reconcileVpol(t, rec, types.NamespacedName{Name: policy.Name}))
			got := getVpol(t, cl, policy.Name)
			assert.Equal(t, rv, got.ResourceVersion)
			assert.Nil(t, meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached)))
		})
	}
}

// TestReconcile_PolicyCachedCondition_Namespaced covers the NamespacedValidatingPolicy type.
func TestReconcile_PolicyCachedCondition_Namespaced(t *testing.T) {
	policy := namespacedJSONPolicy("broken", "default")
	policy.Spec = jsonPolicySpec("object.(")
	cl := policyCachedTestClient(t, policy)
	rec := newReconciler(compiler.NewCompiler(), cl, nil, false)
	WithPolicyCachedCondition()(rec)
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}

	require.NoError(t, reconcileVpol(t, rec, key))
	var got policiesv1beta1.NamespacedValidatingPolicy
	require.NoError(t, cl.Get(context.Background(), key, &got))
	cond := meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	require.NotNil(t, got.Status.ConditionStatus.Ready)
	assert.False(t, *got.Status.ConditionStatus.Ready)
}

// TestReconcile_PolicyCachedCondition_Generated verifies that a failure recorded before the
// policy was converted to a ValidatingAdmissionPolicy is cleared, since the engine no longer
// enforces the policy.
func TestReconcile_PolicyCachedCondition_Generated(t *testing.T) {
	ctx := context.Background()
	policy := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "broken"},
		Spec:       jsonPolicySpec("object.("),
	}
	cl := policyCachedTestClient(t, policy)
	rec := newReconciler(compiler.NewCompiler(), cl, nil, false)
	WithPolicyCachedCondition()(rec)
	key := types.NamespacedName{Name: policy.Name}

	require.NoError(t, reconcileVpol(t, rec, key))
	got := getVpol(t, cl, policy.Name)
	got.Status.Generated = true
	require.NoError(t, cl.Status().Update(ctx, got))

	require.NoError(t, reconcileVpol(t, rec, key))
	got = getVpol(t, cl, policy.Name)
	cond := meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Empty(t, fetchedNames(t, rec))
}
