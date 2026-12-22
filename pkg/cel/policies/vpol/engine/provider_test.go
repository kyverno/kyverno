package engine

import (
	"context"
	"slices"
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestPolicyExceptionHandler_RequeuesNamespacedPoliciesWithNamespace(t *testing.T) {
	setNamespacedPolicies(t, true)
	scheme := runtime.NewScheme()
	require.NoError(t, policiesv1beta1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "require-team", Namespace: "team-a"}},
		&policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "require-team", Namespace: "team-b"}},
		&policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "team-a"}},
	).WithIndex(&policiesv1beta1.NamespacedValidatingPolicy{}, celengine.NamespacedPolicyNameIndex, celengine.IndexPolicyName).Build()
	polex := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "exempt", Namespace: "team-a"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{
				{Name: "require-team", Kind: policieskyvernoio.NamespacedValidatingPolicyKind},
				{Name: "cluster-policy", Kind: policieskyvernoio.ValidatingPolicyKind},
			},
		},
	}
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()

	newPolicyExceptionHandler(c).Create(context.Background(), event.TypedCreateEvent[client.Object]{Object: polex}, q)

	var got []reconcile.Request
	for q.Len() > 0 {
		item, _ := q.Get()
		got = append(got, item)
		q.Done(item)
	}
	assert.ElementsMatch(t, []reconcile.Request{
		{NamespacedName: client.ObjectKey{Namespace: "team-a", Name: "require-team"}},
		{NamespacedName: client.ObjectKey{Namespace: "team-b", Name: "require-team"}},
		{NamespacedName: client.ObjectKey{Name: "cluster-policy"}},
	}, got)
}

func TestPolicyExceptionHandler_RequeuesOldAndNewRefs(t *testing.T) {
	setNamespacedPolicies(t, true)
	scheme := runtime.NewScheme()
	require.NoError(t, policiesv1beta1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	polex := func(names ...string) *policiesv1beta1.PolicyException {
		var refs []policiesv1beta1.PolicyRef
		for _, name := range names {
			refs = append(refs, policiesv1beta1.PolicyRef{Name: name, Kind: policieskyvernoio.ValidatingPolicyKind})
		}
		return &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "exempt", Namespace: "team-a"},
			Spec:       policiesv1beta1.PolicyExceptionSpec{PolicyRefs: refs},
		}
	}
	drain := func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) []reconcile.Request {
		var got []reconcile.Request
		for q.Len() > 0 {
			item, _ := q.Get()
			got = append(got, item)
			q.Done(item)
		}
		return got
	}

	t.Run("update requeues refs removed from the exception", func(t *testing.T) {
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		defer q.ShutDown()
		newPolicyExceptionHandler(c).Update(context.Background(), event.TypedUpdateEvent[client.Object]{
			ObjectOld: polex("policy-a", "policy-b"),
			ObjectNew: polex("policy-a"),
		}, q)
		assert.ElementsMatch(t, []reconcile.Request{
			{NamespacedName: client.ObjectKey{Name: "policy-a"}},
			{NamespacedName: client.ObjectKey{Name: "policy-b"}},
		}, drain(q))
	})

	t.Run("delete requeues the refs", func(t *testing.T) {
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		defer q.ShutDown()
		newPolicyExceptionHandler(c).Delete(context.Background(), event.TypedDeleteEvent[client.Object]{
			Object: polex("policy-a"),
		}, q)
		assert.ElementsMatch(t, []reconcile.Request{
			{NamespacedName: client.ObjectKey{Name: "policy-a"}},
		}, drain(q))
	})
}

// TestNewProvider_AutogenExceptionRewrite is a regression test for #16952:
// a PolicyException's matchConditions must be rewritten the same way the
// policy's own expressions are for each autogen'd controller variant.
func TestNewProvider_AutogenExceptionRewrite(t *testing.T) {
	policy := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "disallow-privilege-escalation"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
					Controllers: []string{"daemonsets"},
				},
			},
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
							},
						},
					},
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.spec.containers.all(c, !has(c.securityContext) || !has(c.securityContext.allowPrivilegeEscalation) || c.securityContext.allowPrivilegeEscalation == false)"},
			},
		},
	}

	exception := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "exclude-privileged"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{
				{Name: "disallow-privilege-escalation", Kind: "ValidatingPolicy"},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{
					Name:       "privileged",
					Expression: "object.spec.containers.exists(c, has(c.securityContext) && has(c.securityContext.allowPrivilegeEscalation) && c.securityContext.allowPrivilegeEscalation == true)",
				},
			},
		},
	}

	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, []*policiesv1beta1.PolicyException{exception}, celengine.ExceptionScopeAll)
	require.NoError(t, err)

	policies, err := provider(context.Background())
	require.NoError(t, err)

	var daemonsetPolicy *Policy
	for i := range policies {
		spec := policies[i].Policy.GetValidatingPolicySpec()
		if spec.MatchConstraints != nil && len(spec.MatchConstraints.ResourceRules) > 0 &&
			slices.Contains(spec.MatchConstraints.ResourceRules[0].Resources, "daemonsets") {
			daemonsetPolicy = &policies[i]
			break
		}
	}
	require.NotNil(t, daemonsetPolicy, "expected an autogenerated daemonsets policy variant")

	tests := []struct {
		name            string
		object          map[string]any
		expectException bool
	}{
		{
			name: "daemonset matching exception",
			object: map[string]any{
				"spec": map[string]any{
					"template": map[string]any{
						"spec": map[string]any{
							"containers": []any{
								map[string]any{
									"name": "agent",
									"securityContext": map[string]any{
										"allowPrivilegeEscalation": true,
									},
								},
							},
						},
					},
				},
			},
			expectException: true,
		},
		{
			name: "daemonset not matching exception",
			object: map[string]any{
				"spec": map[string]any{
					"template": map[string]any{
						"spec": map[string]any{
							"containers": []any{
								map[string]any{
									"name": "agent",
									"securityContext": map[string]any{
										"allowPrivilegeEscalation": false,
									},
								},
							},
						},
					},
				},
			},
			expectException: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			object := &unstructured.Unstructured{Object: tt.object}
			gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DaemonSet"}
			object.SetGroupVersionKind(gvk)
			attr := admission.NewAttributesRecord(object, nil, gvk, "default", "agent", gvk.GroupVersion().WithResource("daemonsets"), "", admission.Create, nil, false, nil)
			result, err := daemonsetPolicy.CompiledPolicy.Evaluate(context.Background(), nil, attr, &admissionv1.AdmissionRequest{}, nil, nil, nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			if tt.expectException {
				assert.NotEmpty(t, result.Exceptions, "the privileged daemonset should be excepted")
				if len(result.Exceptions) > 0 {
					assert.Equal(t, "exclude-privileged", result.Exceptions[0].Name, "should match the exact exception identity")
				}
			} else {
				assert.Empty(t, result.Exceptions, "the unprivileged daemonset should not be excepted")
			}
		})
	}
}

// TestNewProvider_JSONModeDoesNotGenerateAutogenPolicies checks that a JSON mode policy matching pods is
// evaluated once: JSON evaluation ignores match constraints, so generated variants would run against
// the same payload and fail on the pod template paths it doesn't have.
func TestNewProvider_JSONModeDoesNotGenerateAutogenPolicies(t *testing.T) {
	spec := policiesv1beta1.ValidatingPolicySpec{
		EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
			Mode: policieskyvernoio.EvaluationModeJSON,
		},
		MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
				},
			}},
		},
		Validations: []admissionregistrationv1.Validation{
			{Expression: "object.spec.containers.all(c, c.image.startsWith('ghcr.io/'))"},
		},
	}
	policies := map[string]policiesv1beta1.ValidatingPolicyLike{
		"ValidatingPolicy":           &policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "registry"}, Spec: spec},
		"NamespacedValidatingPolicy": &policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "default"}, Spec: spec},
	}
	for kind, policy := range policies {
		t.Run(kind, func(t *testing.T) {
			provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
			require.NoError(t, err)

			for image, want := range map[string]engineapi.RuleStatus{
				"ghcr.io/app:v1":   engineapi.RuleStatusPass,
				"docker.io/app:v1": engineapi.RuleStatusFail,
			} {
				payload := &unstructured.Unstructured{Object: map[string]any{
					"spec": map[string]any{"containers": []any{map[string]any{"image": image}}},
				}}
				resp, err := NewEngine(provider, nil, nil).Handle(context.Background(), celengine.RequestFromJSON(nil, payload), nil)
				require.NoError(t, err)
				require.Len(t, resp.Policies, 1, "only the source policy should be evaluated")
				require.Len(t, resp.Policies[0].Rules, 1)
				assert.Equal(t, want, resp.Policies[0].Rules[0].Status(), image)
			}
		})
	}
}

// TestNewProvider_NamespacedPolicyOnlyAcceptsOwnNamespaceExceptions pins the namespace argument
// NewProvider passes to scope.Select: under scope "*" a namespaced policy must only accept
// exceptions filed in its own namespace, never a foreign one. It fails if NewProvider ever stops
// passing policy.GetNamespace() through to the exception match.
func TestNewProvider_NamespacedPolicyOnlyAcceptsOwnNamespaceExceptions(t *testing.T) {
	policy := &policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "guard", Namespace: "tenant-a"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
				Mode: policieskyvernoio.EvaluationModeJSON,
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.name == 'forbidden'", Message: "denied"},
			},
		},
	}
	ownException := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "own", Namespace: "tenant-a"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "guard", Kind: "NamespacedValidatingPolicy"}},
			Namespaces: []string{"tenant-a"},
		},
	}
	foreignException := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: "tenant-b"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "guard", Kind: "NamespacedValidatingPolicy"}},
			Namespaces: []string{"tenant-a"},
		},
	}

	provider, err := NewProvider(
		compiler.NewCompiler(),
		[]policiesv1beta1.ValidatingPolicyLike{policy},
		[]*policiesv1beta1.PolicyException{ownException, foreignException},
		celengine.ExceptionScopeAll,
	)
	require.NoError(t, err)

	policies, err := provider(context.Background())
	require.NoError(t, err)
	require.Len(t, policies, 1)

	result, err := policies[0].CompiledPolicy.Evaluate(context.Background(), map[string]any{"name": "forbidden"}, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, result.Exceptions, 1, "tenant-a's policy must only see its own namespace's exception")
	assert.Equal(t, "tenant-a", result.Exceptions[0].GetNamespace())
	assert.Equal(t, "own", result.Exceptions[0].GetName())
}

// TestNewProvider_ScopeGatesExceptionSelection pins the scope argument NewProvider passes to
// scope.Select: it must not be ignored or hardcoded to ExceptionScopeAll. ExceptionScopeNone must
// select nothing, and a concrete scope must select only the exception filed in that (central)
// namespace, even though the policy's own namespace would otherwise qualify.
func TestNewProvider_ScopeGatesExceptionSelection(t *testing.T) {
	policy := &policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "guard", Namespace: "tenant-a"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
				Mode: policieskyvernoio.EvaluationModeJSON,
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.name == 'forbidden'", Message: "denied"},
			},
		},
	}
	ownException := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "own", Namespace: "tenant-a"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "guard", Kind: "NamespacedValidatingPolicy"}},
			Namespaces: []string{"tenant-a"},
		},
	}
	centralException := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "central", Namespace: "central-ns"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "guard", Kind: "NamespacedValidatingPolicy"}},
			Namespaces: []string{"tenant-a"},
		},
	}

	tests := []struct {
		name          string
		scope         celengine.ExceptionScope
		expectedNames []string
	}{
		{name: "scope none selects nothing", scope: celengine.ExceptionScopeNone},
		{name: "concrete scope selects only the central namespace's exception", scope: celengine.ExceptionScope("central-ns"), expectedNames: []string{"central"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, err := NewProvider(
				compiler.NewCompiler(),
				[]policiesv1beta1.ValidatingPolicyLike{policy},
				[]*policiesv1beta1.PolicyException{ownException, centralException},
				tt.scope,
			)
			require.NoError(t, err)

			policies, err := provider(context.Background())
			require.NoError(t, err)
			require.Len(t, policies, 1)

			result, err := policies[0].CompiledPolicy.Evaluate(context.Background(), map[string]any{"name": "forbidden"}, nil, nil, nil, nil, nil)
			require.NoError(t, err)

			if len(tt.expectedNames) == 0 {
				assert.Empty(t, result.Exceptions)
				return
			}
			require.Len(t, result.Exceptions, len(tt.expectedNames))
			for i, name := range tt.expectedNames {
				assert.Equal(t, name, result.Exceptions[i].GetName())
			}
		})
	}
}

func TestPolicyExceptionHandler_NamespacedRefsSkippedWhenDisabled(t *testing.T) {
	setNamespacedPolicies(t, false)
	scheme := runtime.NewScheme()
	require.NoError(t, policiesv1beta1.AddToScheme(scheme))
	lists := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lists++
			return cl.List(ctx, list, opts...)
		},
	}).Build()
	polex := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "exempt", Namespace: "team-a"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "require-team", Kind: policieskyvernoio.NamespacedValidatingPolicyKind}},
		},
	}
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()

	newPolicyExceptionHandler(c).Create(context.Background(), event.TypedCreateEvent[client.Object]{Object: polex}, q)

	assert.Zero(t, lists)
	assert.Zero(t, q.Len())
}

func drainExceptionQueue(q workqueue.TypedRateLimitingInterface[reconcile.Request]) []reconcile.Request {
	var out []reconcile.Request
	for q.Len() > 0 {
		req, _ := q.Get()
		out = append(out, req)
		q.Done(req)
	}
	return out
}

// TestPolicyExceptionHandler_DisabledMixedRefs checks that, while namespaced policies are disabled, a namespaced
// ref is skipped without ending the loop: cluster-scoped refs before and after it are still requeued, and the
// namespaced kind is never listed.
func TestPolicyExceptionHandler_DisabledMixedRefs(t *testing.T) {
	setNamespacedPolicies(t, false)
	type queue = workqueue.TypedRateLimitingInterface[reconcile.Request]
	ref := func(kind, name string) policiesv1beta1.PolicyRef {
		return policiesv1beta1.PolicyRef{Kind: kind, Name: name}
	}
	polex := func(refs ...policiesv1beta1.PolicyRef) *policiesv1beta1.PolicyException {
		return &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "exempt", Namespace: "team-a"},
			Spec:       policiesv1beta1.PolicyExceptionSpec{PolicyRefs: refs},
		}
	}
	cluster := func(names ...string) []reconcile.Request {
		out := make([]reconcile.Request, 0, len(names))
		for _, name := range names {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
		}
		return out
	}
	ctx := context.Background()
	tests := []struct {
		name string
		fire func(h *handler.Funcs, q queue)
		want []reconcile.Request
	}{{
		name: "create, namespaced ref first",
		fire: func(h *handler.Funcs, q queue) {
			h.Create(ctx, event.TypedCreateEvent[client.Object]{Object: polex(ref("NamespacedValidatingPolicy", "ns"), ref("ValidatingPolicy", "after"))}, q)
		},
		want: cluster("after"),
	}, {
		name: "create, namespaced ref between cluster refs",
		fire: func(h *handler.Funcs, q queue) {
			h.Create(ctx, event.TypedCreateEvent[client.Object]{Object: polex(ref("ValidatingPolicy", "before"), ref("NamespacedValidatingPolicy", "ns"), ref("ValidatingPolicy", "after"))}, q)
		},
		want: cluster("before", "after"),
	}, {
		name: "update requeues a cluster ref removed from the new object",
		fire: func(h *handler.Funcs, q queue) {
			h.Update(ctx, event.TypedUpdateEvent[client.Object]{
				ObjectOld: polex(ref("NamespacedValidatingPolicy", "ns"), ref("ValidatingPolicy", "removed")),
				ObjectNew: polex(ref("NamespacedValidatingPolicy", "ns"), ref("ValidatingPolicy", "kept")),
			}, q)
		},
		want: cluster("kept", "removed"),
	}, {
		name: "delete, namespaced ref first",
		fire: func(h *handler.Funcs, q queue) {
			h.Delete(ctx, event.TypedDeleteEvent[client.Object]{Object: polex(ref("NamespacedValidatingPolicy", "ns"), ref("ValidatingPolicy", "after"))}, q)
		},
		want: cluster("after"),
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, policiesv1beta1.AddToScheme(scheme))
			lists := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					lists++
					return cl.List(ctx, list, opts...)
				},
			}).Build()
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()

			tt.fire(newPolicyExceptionHandler(c), q)

			assert.Zero(t, lists, "the disabled namespaced kind must not be listed")
			assert.ElementsMatch(t, tt.want, drainExceptionQueue(q))
		})
	}
}
