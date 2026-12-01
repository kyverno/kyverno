package engine

import (
	"context"
	"errors"
	"slices"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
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
		WithStatusSubresource(&policiesv1beta1.MutatingPolicy{})
	if funcs != nil {
		builder = builder.WithInterceptorFuncs(*funcs)
	}
	return builder.Build()
}

func newPolicyCachedReconciler(c compiler.Compiler, cl client.Client) *reconciler {
	rec := newReconciler(cl, c, nil, false)
	WithPolicyCachedCondition()(rec)
	return rec
}

func getMpol(t *testing.T, cl client.Client, key types.NamespacedName) *policiesv1beta1.MutatingPolicy {
	t.Helper()
	var got policiesv1beta1.MutatingPolicy
	require.NoError(t, cl.Get(context.Background(), key, &got))
	return &got
}

func mpolPolicyCachedCondition(policy *policiesv1beta1.MutatingPolicy) *metav1.Condition {
	return meta.FindStatusCondition(policy.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
}

// autogenFailingCompiler compiles the base policy, which targets Pods, and fails every autogen
// variant.
type autogenFailingCompiler struct {
	compiler.Compiler
}

func (c autogenFailingCompiler) Compile(policy policiesv1beta1.MutatingPolicyLike, exceptions []*policiesv1beta1.PolicyException) (*compiler.Policy, field.ErrorList) {
	if mc := policy.GetSpec().MatchConstraints; mc != nil && len(mc.ResourceRules) > 0 &&
		!slices.Contains(mc.ResourceRules[0].Resources, "pods") {
		return nil, field.ErrorList{field.Invalid(field.NewPath("spec"), mc.ResourceRules[0].Resources, "autogen variant rejected")}
	}
	return c.Compiler.Compile(policy, exceptions)
}

// TestReconcile_PolicyCachedCondition verifies that a replica that fails to compile a
// MutatingPolicy, or one of its autogen variants, sets PolicyCached to False and status.ready to
// false, still returns the compile error so the policy is requeued, and sets the condition back to
// True once the policy compiles.
func TestReconcile_PolicyCachedCondition(t *testing.T) {
	tests := []struct {
		name        string
		compiler    compiler.Compiler
		expression  string
		wantMessage string
	}{
		{
			name:        "base policy fails",
			compiler:    compiler.NewCompiler(),
			expression:  "Object{",
			wantMessage: "Policy failed to compile",
		},
		{
			name:        "autogen variant fails",
			compiler:    autogenFailingCompiler{compiler.NewCompiler()},
			wantMessage: "autogen variant rejected",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			policy := mutationPolicy("broken")
			if tt.expression != "" {
				policy.Spec.Mutations[0].ApplyConfiguration.Expression = tt.expression
			}
			cl := policyCachedTestClient(t, nil, policy)
			rec := newPolicyCachedReconciler(tt.compiler, cl)
			key := types.NamespacedName{Name: policy.Name}

			_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.Error(t, err)
			got := getMpol(t, cl, key)
			cond := mpolPolicyCachedCondition(got)
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionFalse, cond.Status)
			assert.Contains(t, cond.Message, tt.wantMessage)
			require.NotNil(t, got.Status.ConditionStatus.Ready)
			assert.False(t, *got.Status.ConditionStatus.Ready)
			assert.Empty(t, rec.Fetch(ctx, false), "no partial policy set may be cached")

			// recover with a policy and compiler that both succeed
			got.Spec = mutationPolicy("broken").Spec
			require.NoError(t, cl.Update(ctx, got))
			rec.compiler = compiler.NewCompiler()
			_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			cond = mpolPolicyCachedCondition(getMpol(t, cl, key))
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
			assert.NotEmpty(t, rec.Fetch(ctx, false))
		})
	}
}

// TestReconcile_PolicyCachedCondition_StatusWriteRejected verifies that a failed status write is
// returned together with the compile error, and that a failed write after a successful compile
// doesn't drop the compiled policy.
func TestReconcile_PolicyCachedCondition_StatusWriteRejected(t *testing.T) {
	reject := &interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return errStatusWriteRejected
		},
	}
	tests := []struct {
		name        string
		expression  string
		wantCompile bool
	}{
		{name: "compile fails", expression: "Object{", wantCompile: false},
		{name: "compile succeeds after a failure", wantCompile: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			policy := mutationPolicy("p")
			if tt.expression != "" {
				policy.Spec.Mutations[0].ApplyConfiguration.Expression = tt.expression
			}
			// a recorded failure makes the reconciler write on success too
			policy.Status.ConditionStatus.Conditions = []metav1.Condition{{
				Type:    string(policiesv1beta1.PolicyConditionTypePolicyCached),
				Status:  metav1.ConditionFalse,
				Reason:  "Failed",
				Message: "previous failure",
			}}
			cl := policyCachedTestClient(t, reject, policy)
			rec := newPolicyCachedReconciler(compiler.NewCompiler(), cl)

			_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: policy.Name}})
			require.ErrorIs(t, err, errStatusWriteRejected)
			if tt.wantCompile {
				assert.NotEmpty(t, rec.Fetch(ctx, false))
			} else {
				assert.NotEqual(t, errStatusWriteRejected.Error(), err.Error(), "the compile error must be kept")
				assert.Empty(t, rec.Fetch(ctx, false))
			}
		})
	}
}
