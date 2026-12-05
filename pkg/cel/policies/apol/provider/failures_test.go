package provider

import (
	"context"
	"errors"
	"testing"

	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	apolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/apol/compiler"
	apolengine "github.com/kyverno/kyverno/pkg/cel/policies/apol/engine"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var errAPI = errors.New("api unavailable")

func newFailingReconciler(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *reconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, policiesv1alpha1.Install(scheme))
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&policiesv1alpha1.AuthorizingPolicy{}).
		WithObjects(objs...).
		WithInterceptorFuncs(funcs).
		Build()
	return &reconciler{client: c, compiler: apolcompiler.NewCompiler(), policies: map[string]apolengine.CompiledPolicy{}}
}

func namedPolicy(name, expr string) *policiesv1alpha1.AuthorizingPolicy {
	return &policiesv1alpha1.AuthorizingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1alpha1.AuthorizingPolicySpec{
			MatchSubjects: []policiesv1alpha1.SubjectSelectorRequirement{{Key: "user", Operator: "In", Values: []string{"*"}}},
			Rules:         []policiesv1alpha1.AuthorizingRule{{Name: "r", Effect: policiesv1alpha1.AuthorizingRuleEffectDeny, Expression: expr}},
		},
	}
}

func request(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}
}

func policyNames(t *testing.T, r *reconciler) []string {
	t.Helper()
	snapshot, err := r.Snapshot(context.Background())
	require.NoError(t, err)
	var names []string
	for _, p := range snapshot.Policies() {
		names = append(names, p.Policy().Name)
	}
	return names
}

// A failed warm-up list must not publish a snapshot, so the engine keeps
// failing closed instead of serving an empty policy set.
func TestWarmUpListFailureLeavesNoSnapshot(t *testing.T) {
	t.Parallel()
	r := newFailingReconciler(t, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return errAPI },
	}, namedPolicy("p", "false"))
	require.ErrorIs(t, r.WarmUp(context.Background()), errAPI)
	_, err := r.Snapshot(context.Background())
	require.ErrorIs(t, err, apolengine.ErrNoSnapshot)
}

// A transient Get failure returns the error for a retry and keeps the
// published snapshot, so a Deny policy is not dropped.
func TestReconcileGetFailureKeepsSnapshot(t *testing.T) {
	t.Parallel()
	failGet := false
	r := newFailingReconciler(t, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if failGet {
				return errAPI
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, namedPolicy("p", "false"))
	ctx := context.Background()
	require.NoError(t, r.WarmUp(ctx))
	before, err := r.Snapshot(ctx)
	require.NoError(t, err)

	failGet = true
	_, err = r.Reconcile(ctx, request("p"))
	require.ErrorIs(t, err, errAPI)
	after, err := r.Snapshot(ctx)
	require.NoError(t, err)
	require.Same(t, before, after, "a failed Get does not republish")
	require.Equal(t, []string{"p"}, policyNames(t, r))
}

// A failed status update is retried, but the policy is already active.
func TestReconcileStatusUpdateFailureKeepsPolicyActive(t *testing.T) {
	t.Parallel()
	r := newFailingReconciler(t, interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return errAPI
		},
	}, namedPolicy("p", "false"))
	ctx := context.Background()
	require.NoError(t, r.WarmUp(ctx))
	require.NoError(t, r.client.Create(ctx, namedPolicy("q", "false")))
	_, err := r.Reconcile(ctx, request("q"))
	require.ErrorIs(t, err, errAPI)
	require.ElementsMatch(t, []string{"p", "q"}, policyNames(t, r))
}

// A policy that fails to compile stays in the snapshot with its compile
// error, so its Deny rules fail closed, and its status reports the error.
func TestReconcileKeepsPolicyThatFailsToCompile(t *testing.T) {
	t.Parallel()
	r := newFailingReconciler(t, interceptor.Funcs{}, namedPolicy("bad", "object.spec.("))
	ctx := context.Background()
	require.NoError(t, r.WarmUp(ctx))
	_, err := r.Reconcile(ctx, request("bad"))
	require.NoError(t, err)
	snapshot, err := r.Snapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, snapshot.Len())
	require.Error(t, snapshot.Policies()[0].CompileError())

	var stored policiesv1alpha1.AuthorizingPolicy
	require.NoError(t, r.client.Get(ctx, types.NamespacedName{Name: "bad"}, &stored))
	require.NotNil(t, stored.Status.ConditionStatus.Ready)
	require.False(t, *stored.Status.ConditionStatus.Ready)
	require.NotEmpty(t, stored.Status.ConditionStatus.Message)
}
