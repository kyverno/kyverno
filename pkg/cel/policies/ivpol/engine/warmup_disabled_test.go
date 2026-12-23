package engine

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	iveval "github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestWarmUp_NamespacedDisabledSkipsList checks that WarmUp does not list the namespaced kind while
// namespaced policies are disabled: a List through the manager's cache would start an informer for it.
//
//nolint:paralleltest // overrides the package-level namespacedPoliciesEnabled
func TestWarmUp_NamespacedDisabledSkipsList(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		setNamespacedPolicies(t, enabled)
		namespacedLists := 0
		cl := fake.NewClientBuilder().
			WithScheme(warmUpTestScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*policiesv1beta1.NamespacedImageValidatingPolicyList); ok {
						namespacedLists++
					}
					return c.List(ctx, list, opts...)
				},
			}).
			Build()
		rec := newReconciler(iveval.NewCompiler(nil), cl, nil, false)
		require.NoError(t, rec.WarmUp(context.Background()))
		if enabled {
			assert.Equal(t, 1, namespacedLists, "enabled: namespaced policies are listed")
		} else {
			assert.Zero(t, namespacedLists, "disabled: namespaced policies must not be listed")
		}
	}
}
