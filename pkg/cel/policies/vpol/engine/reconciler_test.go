package engine

import (
	"context"
	"strings"
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// fakeVpolClient serves a single ValidatingPolicy by name and a fixed list of
// PolicyExceptions, standing in for a controller-runtime manager cache that has
// already observed both objects (e.g. because it is the same cache that delivered
// the watch event which triggered reconciliation).
type fakeVpolClient struct {
	client.Client
	policy     *policiesv1beta1.ValidatingPolicy
	nsPolicy   *policiesv1beta1.NamespacedValidatingPolicy
	exceptions []policiesv1beta1.PolicyException
}

func (f *fakeVpolClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch o := obj.(type) {
	case *policiesv1beta1.ValidatingPolicy:
		if f.policy != nil && key.Name == f.policy.Name {
			*o = *f.policy
			return nil
		}
	case *policiesv1beta1.NamespacedValidatingPolicy:
		if f.nsPolicy != nil && key.Namespace == f.nsPolicy.Namespace && key.Name == f.nsPolicy.Name {
			*o = *f.nsPolicy
			return nil
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
}

func (f *fakeVpolClient) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if l, ok := list.(*policiesv1beta1.PolicyExceptionList); ok {
		l.Items = f.exceptions
		return nil
	}
	return nil
}

// fakeClient serves a fixed ValidatingPolicy by name so the reconciler can be driven without an API
// server.
type fakeClient struct {
	client.Client
	policy *policiesv1beta1.ValidatingPolicy
}

func (f *fakeClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if vp, ok := obj.(*policiesv1beta1.ValidatingPolicy); ok && f.policy != nil && key.Name == f.policy.Name {
		*vp = *f.policy
		return nil
	}
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
}

// staleExceptionLister always reports no exceptions. It stands in for the
// pre-fix wiring, where exceptions were read through a separate client-go
// SharedInformerFactory lister that is not guaranteed to have caught up with the
// controller-runtime manager cache that triggered the reconcile (issue #16989).
type staleExceptionLister struct{}

func (staleExceptionLister) List(labels.Selector) ([]*policiesv1beta1.PolicyException, error) {
	return nil, nil
}

func (staleExceptionLister) ListForPolicy(kind, name, namespace string) ([]*policiesv1beta1.PolicyException, error) {
	return nil, nil
}

// denyMissingTeamLabelPolicy is a ValidatingPolicy that fails any ConfigMap without a "team"
// label. ConfigMaps have no autogen variants, so the policy compiles to a single cache entry.
func denyMissingTeamLabelPolicy(name string) *policiesv1beta1.ValidatingPolicy {
	return &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps"},
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "has(object.metadata.labels) && 'team' in object.metadata.labels", Message: "object must carry a team label"},
			},
		},
	}
}

// newTestEngine returns an engine over provider that matches admission requests like the admission
// controller does.
func newTestEngine(provider Provider) Engine {
	return NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())
}

// configMapRequest is an admission request that creates a ConfigMap without a "team" label in the
// given namespace.
func configMapRequest(namespace string) celengine.EngineRequest {
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "no-team-label", "namespace": namespace},
	}}
	return celengine.Request(
		nil,
		schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
		schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
		"",
		object.GetName(),
		namespace,
		admissionv1.Create,
		authenticationv1.UserInfo{},
		object,
		nil,
		false,
		nil,
	)
}

// deploymentRequest is an admission request that creates the given Deployment.
func deploymentRequest(object *unstructured.Unstructured) celengine.EngineRequest {
	return celengine.Request(
		nil,
		schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
		schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		"",
		object.GetName(),
		object.GetNamespace(),
		admissionv1.Create,
		authenticationv1.UserInfo{},
		object,
		nil,
		false,
		nil,
	)
}

// disallowLatestTagPolicy matches Pods and autogens onto both a built-in kind (deployments) and a
// custom workload CRD named by the explicit "<resource>.<version>.<group>" format, which does not
// need a live cluster to resolve.
func disallowLatestTagPolicy() *policiesv1beta1.ValidatingPolicy {
	return &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "disallow-latest-tag"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
						},
					},
				}},
			},
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
					Controllers: []string{"deployments", "jobsets.v1alpha2.jobset.x-k8s.io"},
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.spec.containers.all(c, !c.image.endsWith(':latest'))"},
			},
		},
	}
}

// fullExemption is a PolicyException that unconditionally exempts every resource
// from policyName: no MatchConditions (always matches) and no Images/AllowedValues
// scoping (grants a full exemption rather than a partial CEL-visible allowlist).
func fullExemption(name, policyName string) policiesv1beta1.PolicyException {
	return policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{
				Name: policyName,
				Kind: policieskyvernoio.ValidatingPolicyKind,
			}},
		},
	}
}

// TestReconcile_ExceptionLister_StaleCacheMissesException reproduces the bug in
// issue #16989: when exceptions are looked up through a lister backed by a cache
// different from (and lagging behind) the one that triggered the reconcile, a
// PolicyException that already exists in the cluster is compiled out of the
// policy and the resource is denied as if the exception did not exist.
func TestReconcile_ExceptionLister_StaleCacheMissesException(t *testing.T) {
	ctx := context.Background()
	policy := denyMissingTeamLabelPolicy("require-team")
	fc := &fakeVpolClient{
		policy:     policy,
		exceptions: []policiesv1beta1.PolicyException{fullExemption("exempt-all", policy.Name)},
	}

	// The stale lister never sees the exception that fc (the reconciling cache)
	// already has, mirroring the dual-cache race.
	rec := newReconciler(compiler.NewCompiler(), fc, staleExceptionLister{}, true)
	_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: policy.Name}})
	require.NoError(t, err)

	eng := newTestEngine(rec)
	resp, err := eng.Handle(ctx, configMapRequest("default"), nil)
	require.NoError(t, err)
	require.Len(t, resp.Policies, 1)
	require.Len(t, resp.Policies[0].Rules, 1)

	// Bug reproduced: the exception is silently ignored and the rule fails.
	require.Equal(t, engineapi.RuleStatusFail, resp.Policies[0].Rules[0].Status(),
		"a stale exception lister must reproduce the pre-fix behavior of ignoring an existing PolicyException")
}

// TestReconcile_ManagerCacheExceptionLister_SeesException verifies the fix: sourcing
// exceptions from the same manager-cache-backed reader used to fetch the policy
// (celengine.NewManagerPolicyExceptionLister) guarantees a PolicyException that
// exists by the time reconciliation runs is always picked up, because
// controller-runtime only invokes watch handlers after the cache's local store has
// already been updated.
func TestReconcile_ManagerCacheExceptionLister_SeesException(t *testing.T) {
	ctx := context.Background()
	policy := denyMissingTeamLabelPolicy("require-team")
	fc := &fakeVpolClient{
		policy:     policy,
		exceptions: []policiesv1beta1.PolicyException{fullExemption("exempt-all", policy.Name)},
	}

	polexLister := celengine.NewManagerPolicyExceptionLister(fc, "*")
	rec := newReconciler(compiler.NewCompiler(), fc, polexLister, true)
	_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: policy.Name}})
	require.NoError(t, err)

	eng := newTestEngine(rec)
	resp, err := eng.Handle(ctx, configMapRequest("default"), nil)
	require.NoError(t, err)
	require.Len(t, resp.Policies, 1)
	require.Len(t, resp.Policies[0].Rules, 1)

	// Fixed: the exception is honored and the rule is skipped instead of failing.
	require.Equal(t, engineapi.RuleStatusSkip, resp.Policies[0].Rules[0].Status(),
		"the manager-cache-backed lister must honor a PolicyException present in the same cache used to trigger reconciliation")
}

// TestReconcile_ExtractionMode is the regression test for the gap that let the JobSet extraction
// mechanism ship without actually working end to end: provider.go (used by NewProvider, the CLI/test
// path) set Policy.ExtractionMode correctly, but reconciler.go (used by the live cluster controller)
// had its own separate copy of the same loop that never set it, so the live admission path evaluated
// the custom-CRD target directly against the real object instead of extracting its pod template -
// exactly the "no such key: containers" failure this test would have caught.
func TestReconcile_ExtractionMode(t *testing.T) {
	ctx := context.Background()
	rec := newReconciler(
		compiler.NewCompiler(),
		&fakeClient{policy: disallowLatestTagPolicy()},
		nil, false,
	)

	_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "disallow-latest-tag"}})
	require.NoError(t, err)

	fetched, err := rec.Fetch(ctx)
	require.NoError(t, err)
	require.Len(t, fetched, 3, "expected the base policy plus one autogen'd variant per ReplacementsRef group")

	var sawDeploymentVariant, sawJobSetVariant bool
	for _, p := range fetched {
		mc := p.Policy.GetValidatingPolicySpec().MatchConstraints
		if mc == nil || len(mc.ResourceRules) == 0 {
			continue // the base, Pod-targeted policy
		}
		resources := mc.ResourceRules[0].Resources
		switch {
		case len(resources) > 0 && resources[0] == "deployments":
			sawDeploymentVariant = true
			assert.False(t, p.ExtractionMode, "the built-in deployments variant must not be extraction-mode")
		case len(resources) > 0 && resources[0] == "jobsets":
			sawJobSetVariant = true
			assert.True(t, p.ExtractionMode, "the custom-CRD jobsets variant must be extraction-mode")
		}
	}
	assert.True(t, sawDeploymentVariant, "expected a deployments autogen variant")
	assert.True(t, sawJobSetVariant, "expected a jobsets autogen variant")
}

// TestReconcile_AutogeneratedExceptionRewriting verifies that PolicyExceptions containing
// path-based CEL expressions (e.g., `request.object.spec`) are correctly rewritten when evaluated
// against autogenerated workloads (like Deployments) in the live Reconciler loop.
func TestReconcile_AutogeneratedExceptionRewriting(t *testing.T) {
	ctx := context.Background()
	policy := disallowLatestTagPolicy() // targets Pods, autogens Deployments

	// Create a PolicyException with a path-based MatchCondition (object.spec...).
	// This exception should exempt Deployments only if the rewrite successfully updates it to
	// `object.spec.template.spec...`.
	exception := policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "exempt-nginx"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{
				Name: policy.Name,
				Kind: policieskyvernoio.ValidatingPolicyKind,
			}},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{
					Name:       "match-nginx",
					Expression: "object.spec.containers.exists(c, c.name == 'nginx')",
				},
			},
		},
	}

	fc := &fakeVpolClient{
		policy:     policy,
		exceptions: []policiesv1beta1.PolicyException{exception},
	}

	polexLister := celengine.NewManagerPolicyExceptionLister(fc, "*")
	rec := newReconciler(compiler.NewCompiler(), fc, polexLister, true)

	_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: policy.Name}})
	require.NoError(t, err)

	eng := newTestEngine(rec)

	// Construct a payload for a Deployment whose container is named nginx.
	payload := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": "nginx-deploy", "namespace": "default"},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{"name": "nginx", "image": "nginx:latest"},
						},
					},
				},
			},
		},
	}

	req := deploymentRequest(payload)
	resp, err := eng.Handle(ctx, req, nil)
	require.NoError(t, err)

	require.Len(t, resp.Policies, 3, "disallowLatestTagPolicy generates 3 variants (Pod, Deployment, JobSet)")

	// Find the deployment variant and assert it skipped.
	var checked bool
	for _, p := range resp.Policies {
		mc := p.Policy.GetValidatingPolicySpec().MatchConstraints
		if mc != nil && len(mc.ResourceRules) > 0 {
			resources := mc.ResourceRules[0].Resources
			if len(resources) > 0 && resources[0] == "deployments" {
				for _, r := range p.Rules {
					if r.Status() == engineapi.RuleStatusSkip && strings.Contains(r.Message(), "exempt-nginx") {
						checked = true
					}
				}
			}
		}
	}
	require.True(t, checked, "a path-based exception condition must be rewritten to match the structure of autogenerated variants via the Reconciler (expected an exception skip)")

	// Construct a payload for a Deployment whose container is NOT named nginx (negative case).
	payloadNegative := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": "other-deploy", "namespace": "default"},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{"name": "other", "image": "nginx:latest"},
						},
					},
				},
			},
		},
	}

	reqNegative := deploymentRequest(payloadNegative)
	respNegative, err := eng.Handle(ctx, reqNegative, nil)
	require.NoError(t, err)

	var checkedNegative bool
	for _, p := range respNegative.Policies {
		mc := p.Policy.GetValidatingPolicySpec().MatchConstraints
		if mc != nil && len(mc.ResourceRules) > 0 {
			resources := mc.ResourceRules[0].Resources
			if len(resources) > 0 && resources[0] == "deployments" {
				for _, r := range p.Rules {
					if r.Status() == engineapi.RuleStatusFail {
						checkedNegative = true
					}
					require.NotEqual(t, engineapi.RuleStatusSkip, r.Status(), "expected the negative case not to skip")
				}
			}
		}
	}
	require.True(t, checkedNegative, "a deployment without an nginx container should fail the policy and not be exempted")
}

// namespacedDenyMissingTeamLabelPolicy is denyMissingTeamLabelPolicy's NamespacedValidatingPolicy
// counterpart.
func namespacedDenyMissingTeamLabelPolicy(name, namespace string) *policiesv1beta1.NamespacedValidatingPolicy {
	cluster := denyMissingTeamLabelPolicy(name)
	return &policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       cluster.Spec,
	}
}

// TestReconcile_NamespacedPolicyOnlyAcceptsOwnNamespaceExceptions pins the namespace argument
// Reconcile passes to ListForPolicy: under scope "*" a namespaced policy must only accept
// exceptions filed in its own namespace, never a foreign one. It fails if Reconcile ever stops
// passing policy.GetNamespace() through to the exception lookup.
func TestReconcile_NamespacedPolicyOnlyAcceptsOwnNamespaceExceptions(t *testing.T) {
	ctx := context.Background()
	policy := namespacedDenyMissingTeamLabelPolicy("require-team", "tenant-a")
	ownException := policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "own", Namespace: "tenant-a"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "require-team", Kind: policieskyvernoio.NamespacedValidatingPolicyKind}},
			Namespaces: []string{"tenant-a"},
		},
	}
	foreignException := policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: "tenant-b"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "require-team", Kind: policieskyvernoio.NamespacedValidatingPolicyKind}},
			Namespaces: []string{"tenant-a"},
		},
	}
	fc := &fakeVpolClient{nsPolicy: policy, exceptions: []policiesv1beta1.PolicyException{ownException, foreignException}}

	polexLister := celengine.NewManagerPolicyExceptionLister(fc, "*")
	rec := newReconciler(compiler.NewCompiler(), fc, polexLister, true)
	_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "require-team"}})
	require.NoError(t, err)

	eng := newTestEngine(rec)
	resp, err := eng.Handle(ctx, configMapRequest("tenant-a"), nil)
	require.NoError(t, err)
	require.Len(t, resp.Policies, 1)
	require.Len(t, resp.Policies[0].Rules, 1)
	rule := resp.Policies[0].Rules[0]
	require.Len(t, rule.Exceptions(), 1, "tenant-a's policy must only see its own namespace's exception")
	assert.Equal(t, "tenant-a", rule.Exceptions()[0].GetNamespace())
	assert.Equal(t, "own", rule.Exceptions()[0].GetName())
}

// TestReconcile_SkipsPoliciesOwnedByOtherControllers verifies that the reconciler drops a policy from
// its cache when its evaluation mode belongs to another controller, such as Kyverno Authz.
func TestReconcile_SkipsPoliciesOwnedByOtherControllers(t *testing.T) {
	for _, mode := range []policiesv1beta1.EvaluationMode{"Envoy", "HTTP", "JSON"} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			policy := disallowLatestTagPolicy()
			fc := &fakeClient{policy: policy}
			rec := newReconciler(compiler.NewCompiler(), fc, nil, false)
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: policy.Name}}

			_, err := rec.Reconcile(ctx, req)
			require.NoError(t, err)
			fetched, err := rec.Fetch(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, fetched, "a Kubernetes-mode policy must be cached")

			// envoy.allowed() doesn't compile as a Kubernetes policy, so the reconciler would fail if it compiled it
			fc.policy = policy.DeepCopy()
			fc.policy.Spec.EvaluationConfiguration = &policiesv1beta1.EvaluationConfiguration{Mode: mode}
			fc.policy.Spec.Validations = []admissionregistrationv1.Validation{{Expression: "envoy.allowed()"}}
			_, err = rec.Reconcile(ctx, req)
			require.NoError(t, err)
			fetched, err = rec.Fetch(ctx)
			require.NoError(t, err)
			assert.Empty(t, fetched, "the policy must be removed from the cache")
		})
	}
}
