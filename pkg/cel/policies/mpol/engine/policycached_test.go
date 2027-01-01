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

const injectedCompileFailure = "injected compile failure"

var errStatusWriteRejected = errors.New("status write rejected")

func policyCachedTestClient(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	builder := fake.NewClientBuilder().
		WithScheme(warmUpTestScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&policiesv1beta1.MutatingPolicy{}, &policiesv1beta1.NamespacedMutatingPolicy{})
	if funcs != nil {
		builder = builder.WithInterceptorFuncs(*funcs)
	}
	return builder.Build()
}

func newPolicyCachedReconciler(c compiler.Compiler, cl client.Client) *reconciler {
	rec := newReconciler(cl, c, nil, nil, false)
	WithPolicyCachedCondition()(rec)
	return rec
}

func getMpol(t *testing.T, cl client.Client, key types.NamespacedName, obj policiesv1beta1.MutatingPolicyLike) policiesv1beta1.MutatingPolicyLike {
	t.Helper()
	require.NoError(t, cl.Get(context.Background(), key, obj))
	return obj
}

func mpolPolicyCachedCondition(policy policiesv1beta1.MutatingPolicyLike) *metav1.Condition {
	return meta.FindStatusCondition(policy.GetStatus().ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
}

// mpolKinds builds a MutatingPolicy and a NamespacedMutatingPolicy, so each test runs against both
// kinds.
var mpolKinds = []struct {
	name      string
	newPolicy func() policiesv1beta1.MutatingPolicyLike
	empty     func() policiesv1beta1.MutatingPolicyLike
}{
	{
		name:      "MutatingPolicy",
		newPolicy: func() policiesv1beta1.MutatingPolicyLike { return mutationPolicy("p") },
		empty:     func() policiesv1beta1.MutatingPolicyLike { return &policiesv1beta1.MutatingPolicy{} },
	},
	{
		name: "NamespacedMutatingPolicy",
		newPolicy: func() policiesv1beta1.MutatingPolicyLike {
			return &policiesv1beta1.NamespacedMutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"},
				Spec:       mutationPolicy("p").Spec,
			}
		},
		empty: func() policiesv1beta1.MutatingPolicyLike { return &policiesv1beta1.NamespacedMutatingPolicy{} },
	},
}

// failingCompiler fails every policy with injectedCompileFailure, so tests can check that the
// compile error reaches the caller.
type failingCompiler struct{}

func (failingCompiler) Compile(policiesv1beta1.MutatingPolicyLike, []*policiesv1beta1.PolicyException) (*compiler.Policy, field.ErrorList) {
	return nil, field.ErrorList{field.InternalError(field.NewPath("spec"), errors.New(injectedCompileFailure))}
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

// TestReconcile_PolicyCachedCondition verifies that a replica that fails to compile a mutating
// policy, or one of its autogen variants, sets PolicyCached to False and status.ready to false,
// still returns the compile error so the policy is requeued, and sets the condition back to True
// once the policy compiles, leaving status.ready to the policy status controller.
func TestReconcile_PolicyCachedCondition(t *testing.T) {
	// exercises namespaced policies, which are disabled by default
	setNamespacedPolicies(t, true)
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
	for _, kind := range mpolKinds {
		for _, tt := range tests {
			t.Run(kind.name+"/"+tt.name, func(t *testing.T) {
				ctx := context.Background()
				policy := kind.newPolicy()
				if tt.expression != "" {
					policy.GetSpec().Mutations[0].ApplyConfiguration.Expression = tt.expression
				}
				cl := policyCachedTestClient(t, nil, policy)
				rec := newPolicyCachedReconciler(tt.compiler, cl)
				key := client.ObjectKeyFromObject(policy)

				_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				require.Error(t, err)
				got := getMpol(t, cl, key, kind.empty())
				cond := mpolPolicyCachedCondition(got)
				require.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Contains(t, cond.Message, tt.wantMessage)
				require.NotNil(t, got.GetStatus().ConditionStatus.Ready)
				assert.False(t, *got.GetStatus().ConditionStatus.Ready)
				assert.Empty(t, rec.Fetch(ctx, false), "no partial policy set may be cached")

				// recover with a policy and compiler that both succeed
				*got.GetSpec() = *kind.newPolicy().GetSpec()
				require.NoError(t, cl.Update(ctx, got))
				rec.compiler = compiler.NewCompiler()
				_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				require.NoError(t, err)
				got = getMpol(t, cl, key, kind.empty())
				cond = mpolPolicyCachedCondition(got)
				require.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				require.NotNil(t, got.GetStatus().ConditionStatus.Ready)
				assert.False(t, *got.GetStatus().ConditionStatus.Ready, "only the policy status controller may set ready back to true")
				assert.NotEmpty(t, rec.Fetch(ctx, false))
			})
		}
	}
}

// TestReconcile_PolicyCachedCondition_OtherController verifies that Kyverno doesn't write the status
// of a policy that moved to another controller, such as Kyverno Authz, even when it recorded a
// PolicyCached condition while it owned the policy.
func TestReconcile_PolicyCachedCondition_OtherController(t *testing.T) {
	// exercises namespaced policies, which are disabled by default
	setNamespacedPolicies(t, true)
	for _, kind := range mpolKinds {
		t.Run(kind.name, func(t *testing.T) {
			ctx := context.Background()
			policy := kind.newPolicy()
			policy.GetSpec().Mutations[0].ApplyConfiguration.Expression = "Object{"
			writes := 0
			cl := policyCachedTestClient(t, &interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					writes++
					return c.SubResource(subResource).Update(ctx, obj, opts...)
				},
			}, policy)
			rec := newPolicyCachedReconciler(compiler.NewCompiler(), cl)
			key := client.ObjectKeyFromObject(policy)

			_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.Error(t, err)
			require.Equal(t, 1, writes)
			got := getMpol(t, cl, key, kind.empty())
			got.GetSpec().EvaluationConfiguration = &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: "Envoy"}
			require.NoError(t, cl.Update(ctx, got))

			_, err = rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			assert.Equal(t, 1, writes)
			cond := mpolPolicyCachedCondition(getMpol(t, cl, key, kind.empty()))
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionFalse, cond.Status)
			assert.Empty(t, rec.Fetch(ctx, false))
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
		compiler    compiler.Compiler
		wantCompile bool
	}{
		{name: "compile fails", compiler: failingCompiler{}, wantCompile: false},
		{name: "compile succeeds after a failure", compiler: compiler.NewCompiler(), wantCompile: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			policy := mutationPolicy("p")
			// a recorded failure makes the reconciler write on success too
			policy.Status.ConditionStatus.Conditions = []metav1.Condition{{
				Type:    string(policiesv1beta1.PolicyConditionTypePolicyCached),
				Status:  metav1.ConditionFalse,
				Reason:  "Failed",
				Message: "previous failure",
			}}
			cl := policyCachedTestClient(t, reject, policy)
			rec := newPolicyCachedReconciler(tt.compiler, cl)

			_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: policy.Name}})
			require.ErrorIs(t, err, errStatusWriteRejected)
			if tt.wantCompile {
				assert.NotEmpty(t, rec.Fetch(ctx, false))
			} else {
				assert.ErrorContains(t, err, injectedCompileFailure, "the compile error must be kept")
				assert.Empty(t, rec.Fetch(ctx, false))
			}
		})
	}
}
