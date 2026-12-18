package engine

import (
	"context"
	"errors"
	"slices"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var errStatusWriteRejected = errors.New("status write rejected")

func policyCachedTestClient(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	builder := fake.NewClientBuilder().
		WithScheme(warmUpTestScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&policiesv1beta1.ValidatingPolicy{}, &policiesv1beta1.NamespacedValidatingPolicy{})
	if funcs != nil {
		builder = builder.WithInterceptorFuncs(*funcs)
	}
	return builder.Build()
}

// rejectStatusWrites makes every status update fail.
func rejectStatusWrites() *interceptor.Funcs {
	return &interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return errStatusWriteRejected
		},
	}
}

func newPolicyCachedReconciler(c compiler.Compiler, cl client.Client) *reconciler {
	rec := newReconciler(c, cl, nil, false)
	WithPolicyCachedCondition()(rec)
	return rec
}

func reconcileVpol(t *testing.T, rec *reconciler, key types.NamespacedName) error {
	t.Helper()
	_, err := rec.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	return err
}

func getPolicy(t *testing.T, cl client.Client, key types.NamespacedName, obj policiesv1beta1.ValidatingPolicyLike) policiesv1beta1.ValidatingPolicyLike {
	t.Helper()
	require.NoError(t, cl.Get(context.Background(), key, obj))
	return obj
}

func policyCachedCondition(policy policiesv1beta1.ValidatingPolicyLike) *metav1.Condition {
	return meta.FindStatusCondition(policy.GetStatus().ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
}

func webhookConfigured() metav1.Condition {
	return metav1.Condition{
		Type:   string(policiesv1beta1.PolicyConditionTypeWebhookConfigured),
		Status: metav1.ConditionTrue,
		Reason: "Succeeded",
	}
}

// policyKinds builds a ValidatingPolicy and a NamespacedValidatingPolicy with the given validation
// expression, so each test runs against both kinds.
var policyKinds = []struct {
	name      string
	newPolicy func(expression string) policiesv1beta1.ValidatingPolicyLike
	empty     func() policiesv1beta1.ValidatingPolicyLike
}{
	{
		name: "ValidatingPolicy",
		newPolicy: func(expression string) policiesv1beta1.ValidatingPolicyLike {
			return &policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Spec: jsonPolicySpec(expression)}
		},
		empty: func() policiesv1beta1.ValidatingPolicyLike { return &policiesv1beta1.ValidatingPolicy{} },
	},
	{
		name: "NamespacedValidatingPolicy",
		newPolicy: func(expression string) policiesv1beta1.ValidatingPolicyLike {
			return &policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}, Spec: jsonPolicySpec(expression)}
		},
		empty: func() policiesv1beta1.ValidatingPolicyLike { return &policiesv1beta1.NamespacedValidatingPolicy{} },
	},
}

// TestReconcile_PolicyCachedCondition verifies that a replica that fails to compile a policy sets
// PolicyCached to False and status.ready to false, doesn't write again for the same failure, and
// sets the condition back to True once the policy compiles.
func TestReconcile_PolicyCachedCondition(t *testing.T) {
	// exercises namespaced policies, which are disabled by default
	setNamespacedPolicies(t, true)
	for _, kind := range policyKinds {
		t.Run(kind.name, func(t *testing.T) {
			ctx := context.Background()
			ready := true
			policy := kind.newPolicy("object.(")
			policy.GetStatus().ConditionStatus = policiesv1beta1.ConditionStatus{
				Ready:      &ready,
				Conditions: []metav1.Condition{webhookConfigured()},
			}
			cl := policyCachedTestClient(t, nil, policy)
			rec := newPolicyCachedReconciler(compiler.NewCompiler(), cl)
			key := client.ObjectKeyFromObject(policy)

			require.NoError(t, reconcileVpol(t, rec, key))
			got := getPolicy(t, cl, key, kind.empty())
			cond := policyCachedCondition(got)
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionFalse, cond.Status)
			assert.Equal(t, "Failed", cond.Reason)
			assert.Contains(t, cond.Message, "Policy failed to compile")
			require.NotNil(t, got.GetStatus().ConditionStatus.Ready)
			assert.False(t, *got.GetStatus().ConditionStatus.Ready)
			assert.NotNil(t, meta.FindStatusCondition(got.GetStatus().ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypeWebhookConfigured)),
				"other conditions must be kept")
			assert.Empty(t, fetchedNames(t, rec))

			// a second failed compile with the same error doesn't write again
			rv := got.GetResourceVersion()
			require.NoError(t, reconcileVpol(t, rec, key))
			assert.Equal(t, rv, getPolicy(t, cl, key, kind.empty()).GetResourceVersion())

			// fixing the policy sets the condition back to True
			*got.GetValidatingPolicySpec() = jsonPolicySpec("true")
			require.NoError(t, cl.Update(ctx, got))
			require.NoError(t, reconcileVpol(t, rec, key))
			got = getPolicy(t, cl, key, kind.empty())
			cond = policyCachedCondition(got)
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			require.NotNil(t, got.GetStatus().ConditionStatus.Ready)
			assert.False(t, *got.GetStatus().ConditionStatus.Ready, "only the policy status controller may set ready back to true")
			assert.Equal(t, []string{policy.GetName()}, fetchedNames(t, rec))
		})
	}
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
	for _, kind := range policyKinds {
		for _, tt := range tests {
			t.Run(kind.name+"/"+tt.name, func(t *testing.T) {
				policy := kind.newPolicy(tt.expr)
				cl := policyCachedTestClient(t, nil, policy)
				rec := newReconciler(compiler.NewCompiler(), cl, nil, false)
				if tt.option {
					WithPolicyCachedCondition()(rec)
				}
				key := client.ObjectKeyFromObject(policy)
				rv := getPolicy(t, cl, key, kind.empty()).GetResourceVersion()
				require.NoError(t, reconcileVpol(t, rec, key))
				got := getPolicy(t, cl, key, kind.empty())
				assert.Equal(t, rv, got.GetResourceVersion())
				assert.Nil(t, policyCachedCondition(got))
			})
		}
	}
}

// TestReconcile_PolicyCachedCondition_Generated verifies that a failure recorded before the
// policy was converted to a ValidatingAdmissionPolicy is cleared, since the engine no longer
// enforces the policy.
func TestReconcile_PolicyCachedCondition_Generated(t *testing.T) {
	// exercises namespaced policies, which are disabled by default
	setNamespacedPolicies(t, true)
	for _, kind := range policyKinds {
		t.Run(kind.name, func(t *testing.T) {
			ctx := context.Background()
			policy := kind.newPolicy("object.(")
			rejectWrites := false
			cl := policyCachedTestClient(t, &interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if rejectWrites {
						return errStatusWriteRejected
					}
					return c.SubResource(subResource).Update(ctx, obj, opts...)
				},
			}, policy)
			rec := newPolicyCachedReconciler(compiler.NewCompiler(), cl)
			key := client.ObjectKeyFromObject(policy)

			require.NoError(t, reconcileVpol(t, rec, key))
			got := getPolicy(t, cl, key, kind.empty())
			got.GetStatus().Generated = true
			require.NoError(t, cl.Status().Update(ctx, got))

			// a rejected write is returned so the reconcile is retried, and the failure stays recorded
			rejectWrites = true
			require.ErrorIs(t, reconcileVpol(t, rec, key), errStatusWriteRejected)
			cond := policyCachedCondition(getPolicy(t, cl, key, kind.empty()))
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionFalse, cond.Status)

			rejectWrites = false
			require.NoError(t, reconcileVpol(t, rec, key))
			cond = policyCachedCondition(getPolicy(t, cl, key, kind.empty()))
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			assert.Empty(t, fetchedNames(t, rec))
		})
	}
}

// TestReconcile_PolicyCachedCondition_OtherController verifies that Kyverno doesn't write the status
// of a policy that moved to another controller, such as Kyverno Authz, even when it recorded a
// PolicyCached condition while it owned the policy.
func TestReconcile_PolicyCachedCondition_OtherController(t *testing.T) {
	// exercises namespaced policies, which are disabled by default
	setNamespacedPolicies(t, true)
	for _, kind := range policyKinds {
		t.Run(kind.name, func(t *testing.T) {
			ctx := context.Background()
			policy := kind.newPolicy("object.(")
			writes := 0
			cl := policyCachedTestClient(t, &interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					writes++
					return c.SubResource(subResource).Update(ctx, obj, opts...)
				},
			}, policy)
			rec := newPolicyCachedReconciler(compiler.NewCompiler(), cl)
			key := client.ObjectKeyFromObject(policy)

			require.NoError(t, reconcileVpol(t, rec, key))
			require.Equal(t, 1, writes)
			got := getPolicy(t, cl, key, kind.empty())
			got.GetValidatingPolicySpec().EvaluationConfiguration.Mode = "Envoy"
			require.NoError(t, cl.Update(ctx, got))

			require.NoError(t, reconcileVpol(t, rec, key))
			assert.Equal(t, 1, writes)
			cond := policyCachedCondition(getPolicy(t, cl, key, kind.empty()))
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionFalse, cond.Status)
			assert.Empty(t, fetchedNames(t, rec))
		})
	}
}

// autogenFailingCompiler compiles the base policy, which targets Pods, and fails every autogen
// variant.
type autogenFailingCompiler struct {
	compiler.Compiler
}

func (c autogenFailingCompiler) Compile(policy policiesv1beta1.ValidatingPolicyLike, exceptions []*policiesv1beta1.PolicyException) (*compiler.Policy, field.ErrorList) {
	if mc := policy.GetValidatingPolicySpec().MatchConstraints; mc != nil && len(mc.ResourceRules) > 0 &&
		!slices.Contains(mc.ResourceRules[0].Resources, "pods") {
		return nil, field.ErrorList{field.Invalid(field.NewPath("spec"), mc.ResourceRules[0].Resources, "autogen variant rejected")}
	}
	return c.Compiler.Compile(policy, exceptions)
}

// TestReconcile_PolicyCachedCondition_AutogenFailure verifies that a failure to compile only an
// autogen variant marks the policy not cached, and that the reconciler doesn't cache the base
// policy without its variants.
func TestReconcile_PolicyCachedCondition_AutogenFailure(t *testing.T) {
	policy := disallowLatestTagPolicy()
	cl := policyCachedTestClient(t, nil, policy)
	rec := newPolicyCachedReconciler(autogenFailingCompiler{compiler.NewCompiler()}, cl)
	key := client.ObjectKeyFromObject(policy)

	require.NoError(t, reconcileVpol(t, rec, key))
	got := getPolicy(t, cl, key, &policiesv1beta1.ValidatingPolicy{})
	cond := policyCachedCondition(got)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Contains(t, cond.Message, "autogen variant rejected")
	require.NotNil(t, got.GetStatus().ConditionStatus.Ready)
	assert.False(t, *got.GetStatus().ConditionStatus.Ready)
	assert.Empty(t, fetchedNames(t, rec))
}

// TestReconcile_PolicyCachedCondition_StatusWriteRejected verifies that a failed status write is
// returned, so the reconcile is retried, and that it doesn't change what the engine caches.
func TestReconcile_PolicyCachedCondition_StatusWriteRejected(t *testing.T) {
	tests := []struct {
		name        string
		expression  string
		wantFetched []string
	}{
		{name: "compile fails", expression: "object.(", wantFetched: nil},
		{name: "compile succeeds after a failure", expression: "true", wantFetched: []string{"p"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := policyKinds[0].newPolicy(tt.expression)
			// a recorded failure makes the reconciler write on success too
			policy.GetStatus().ConditionStatus.Conditions = []metav1.Condition{{
				Type:    string(policiesv1beta1.PolicyConditionTypePolicyCached),
				Status:  metav1.ConditionFalse,
				Reason:  "Failed",
				Message: "previous failure",
			}}
			cl := policyCachedTestClient(t, rejectStatusWrites(), policy)
			rec := newPolicyCachedReconciler(compiler.NewCompiler(), cl)

			err := reconcileVpol(t, rec, client.ObjectKeyFromObject(policy))
			require.ErrorIs(t, err, errStatusWriteRejected)
			if tt.wantFetched == nil {
				assert.Empty(t, fetchedNames(t, rec))
			} else {
				assert.Equal(t, tt.wantFetched, fetchedNames(t, rec))
			}
		})
	}
}
