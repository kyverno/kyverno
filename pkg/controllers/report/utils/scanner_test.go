package utils

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
)

var podMatchSpec = policiesv1beta1.ImageValidatingPolicySpec{
	MatchConstraints: &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{"CREATE"},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods"},
				},
			},
		}},
	},
}

func newTestScanner(t *testing.T) Scanner {
	t.Helper()
	scheme := runtime.NewScheme()
	assert.NoError(t, kubescheme.AddToScheme(scheme))
	dClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	return NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nil, celengine.ExceptionScopeAll)
}

// nilTypeConverterManager is a no-op TypeConverterManager for tests that exercise
// JSONPatch mutations, which do not need a type converter. Server-side-apply
// (ApplyConfiguration) mutations would need a real one backed by an OpenAPI client.
type nilTypeConverterManager struct{}

func (nilTypeConverterManager) GetTypeConverter(schema.GroupVersionKind) managedfields.TypeConverter {
	return nil
}

func (nilTypeConverterManager) Run(context.Context) {}

// newTestScannerWithScope is newTestScanner parametrized on exceptionScope, so a test can pin that
// ScanResource forwards the scanner's own configured scope to NewProvider rather than some
// independently hardcoded value.
func newTestScannerWithScope(t *testing.T, scope celengine.ExceptionScope) Scanner {
	t.Helper()
	scheme := runtime.NewScheme()
	assert.NoError(t, kubescheme.AddToScheme(scheme))
	dClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	return NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nil, scope)
}

func newTestScannerWithTypeConverter(t *testing.T) Scanner {
	t.Helper()
	scheme := runtime.NewScheme()
	assert.NoError(t, kubescheme.AddToScheme(scheme))
	dClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	return NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nilTypeConverterManager{}, celengine.ExceptionScopeAll)
}

func newDeploymentResource() (unstructured.Unstructured, schema.GroupVersionResource) {
	resource := unstructured.Unstructured{}
	resource.SetGroupVersionKind(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"})
	resource.SetName("test-deploy")
	resource.SetNamespace("test-ns")
	return resource, schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
}

func TestScanResource_NamespacedImageValidatingPolicy(t *testing.T) {
	nivp := &policiesv1beta1.NamespacedImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-nivp", Namespace: "test-ns", ResourceVersion: "1"},
		Spec:       podMatchSpec,
	}
	policy := engineapi.NewNamespacedImageValidatingPolicy(nivp)

	resource, gvr := newDeploymentResource()
	results := newTestScanner(t).ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, nil, policy)

	assert.Len(t, results, 1, "NamespacedImageValidatingPolicy must not be silently skipped by the scanner")
}

func TestScanResource_RejectsNamespacedPoliciesForOtherResourceNamespaces(t *testing.T) {
	resource := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata": map[string]any{
			"name":        "cluster-node-k2",
			"labels":      map[string]any{"k2-sentinel": "cluster-only-data"},
			"annotations": map[string]any{},
		},
	}}
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	nodeMatch := &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"nodes", "pods"}},
		},
	}}}
	message := "cluster object " + resource.GetName() + "/" + resource.GetLabels()["k2-sentinel"]

	tests := []struct {
		name   string
		policy engineapi.GenericPolicy
	}{
		{
			name: "NamespacedValidatingPolicy",
			policy: engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-vpol", Namespace: "tenant-a", ResourceVersion: "1"},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: nodeMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: message}},
				},
			}),
		},
		{
			name: "NamespacedMutatingPolicy",
			policy: engineapi.NewNamespacedMutatingPolicy(&policiesv1beta1.NamespacedMutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-mpol", Namespace: "tenant-a", ResourceVersion: "1"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
						MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: ptr.To(true)},
					},
					MatchConstraints: nodeMatch,
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
						JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels/k2-leak", value: "` + message + `"}]`},
					}},
				},
			}),
		},
		{
			name: "NamespacedImageValidatingPolicy",
			policy: engineapi.NewNamespacedImageValidatingPolicy(&policiesv1beta1.NamespacedImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-ivpol", Namespace: "tenant-a", ResourceVersion: "1"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					MatchConstraints:     nodeMatch,
					ImageExtractors:      []policiesv1beta1.ImageExtractor{{Name: "containers", Expression: "['example.invalid/k2@sha256:0000000000000000000000000000000000000000000000000000000000000000']"}},
					MatchImageReferences: []policiesv1beta1.MatchImageReference{{Glob: "*"}},
					Validations:          []admissionregistrationv1.Validation{{Expression: "false", Message: message}},
				},
			}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+" cluster-scoped resource", func(t *testing.T) {
			scanner := newTestScanner(t)
			if tt.name == "NamespacedMutatingPolicy" {
				scanner = newTestScannerWithTypeConverter(t)
			}
			results := scanner.ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, nil, tt.policy)
			if len(results) != 0 {
				for _, result := range results {
					if result.EngineResponse != nil && len(result.EngineResponse.PolicyResponse.Rules) != 0 {
						rule := result.EngineResponse.PolicyResponse.Rules[0]
						patchedMarker := result.EngineResponse.PatchedResource.GetLabels()["k2-leak"]
						t.Fatalf("RED: %s from %s evaluated cluster-scoped %s/%s: status=%s message=%q patched-marker=%q", tt.name, tt.policy.GetNamespace(), resource.GetKind(), resource.GetName(), rule.Status(), rule.Message(), patchedMarker)
					}
				}
				t.Fatalf("cross-namespace policy produced a scan result for cluster-scoped object: %+v", results)
			}
		})
		t.Run(tt.name+" tenant-b resource", func(t *testing.T) {
			namespaced := unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata": map[string]any{
					"name":      "tenant-b-pod-k2",
					"namespace": "tenant-b",
					"labels":    map[string]any{"k2-sentinel": "tenant-b-data"},
				},
				"spec": map[string]any{"containers": []any{map[string]any{"name": "sentinel", "image": "example.invalid/k2:latest"}}},
			}}
			podGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
			scanner := newTestScanner(t)
			if tt.name == "NamespacedMutatingPolicy" {
				scanner = newTestScannerWithTypeConverter(t)
			}
			results := scanner.ScanResource(t.Context(), namespaced, podGVR, "", nil, nil, nil, nil, tt.policy)
			if len(results) != 0 {
				t.Fatalf("tenant-a policy was evaluated against tenant-b object: results=%+v", results)
			}
		})
	}
}

func TestScanResource_NamespacedValidatingPolicyStillEvaluatesInItsNamespace(t *testing.T) {
	policy := &policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-vpol", Namespace: "tenant-a", ResourceVersion: "1"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
				},
			}}},
			Validations: []admissionregistrationv1.Validation{{Expression: "false", Message: "same-namespace policy evaluated"}},
		},
	}
	resource := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "tenant-a-config", "namespace": "tenant-a"},
	}}
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	policyRef := engineapi.NewNamespacedValidatingPolicy(policy)
	results := newTestScanner(t).ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, nil, policyRef)
	require.Len(t, results, 1, "same-namespace namespaced policy must still reach the evaluator")
	var result ScanResult
	for _, candidate := range results {
		result = candidate
	}
	require.NoError(t, result.Error)
	require.NotNil(t, result.EngineResponse)
	require.NotEmpty(t, result.EngineResponse.PolicyResponse.Rules)
	assert.Equal(t, engineapi.RuleStatusFail, result.EngineResponse.PolicyResponse.Rules[0].Status())
	assert.Equal(t, "same-namespace policy evaluated", result.EngineResponse.PolicyResponse.Rules[0].Message())
}

func TestScanResource_NamespacedMutatingPolicyStillEvaluatesInItsNamespace(t *testing.T) {
	resource, gvr := newPodResource()
	resource.SetNamespace("tenant-a")
	enabled := true
	policy := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-mpol", Namespace: "tenant-a", ResourceVersion: "1"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
				},
			}}},
			EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
				MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &enabled},
			},
			Mutations: []admissionregistrationv1alpha1.Mutation{{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels/scanned", value: "true"}]`},
			}},
		},
	}
	policyRef := engineapi.NewNamespacedMutatingPolicy(policy)
	results := newTestScannerWithTypeConverter(t).ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, nil, policyRef)
	require.Len(t, results, 1, "same-namespace NamespacedMutatingPolicy must reach the scanner")
	for _, result := range results {
		require.NoError(t, result.Error)
		require.NotNil(t, result.EngineResponse)
		require.NotEmpty(t, result.EngineResponse.PolicyResponse.Rules, "same-namespace NamespacedMutatingPolicy must be evaluated")
	}
}

func TestScanResource_NamespacedImageValidatingPolicyStillEvaluatesInItsNamespace(t *testing.T) {
	resource, gvr := newPodResource()
	resource.SetNamespace("tenant-a")
	resource.Object["spec"] = map[string]any{
		"containers": []any{map[string]any{"name": "app", "image": "example.invalid/k2:latest"}},
	}
	policy := &policiesv1beta1.NamespacedImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-nivpol", Namespace: "tenant-a", ResourceVersion: "1"},
		Spec:       podMatchSpec,
	}
	policyRef := engineapi.NewNamespacedImageValidatingPolicy(policy)
	results := newTestScanner(t).ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, nil, policyRef)
	require.Len(t, results, 1, "same-namespace NamespacedImageValidatingPolicy must reach the evaluator")
	var result ScanResult
	for _, candidate := range results {
		result = candidate
	}
	require.NoError(t, result.Error)
	require.NotNil(t, result.EngineResponse)
	require.NotEmpty(t, result.EngineResponse.PolicyResponse.Rules)
	assert.Equal(t, engineapi.RuleStatusFail, result.EngineResponse.PolicyResponse.Rules[0].Status())
	assert.Equal(t, "image example.invalid/k2:latest does not have a digest", result.EngineResponse.PolicyResponse.Rules[0].Message())
}

func TestScanResource_ClusterScopedValidatingPolicyStillEvaluatesClusterResource(t *testing.T) {
	policy := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-vpol", ResourceVersion: "1"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"nodes"}},
				},
			}}},
			Validations: []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster policy evaluated cluster-node-k2"}},
		},
	}
	resource := unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Node", "metadata": map[string]any{"name": "cluster-node-k2"}}}
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	policyRef := engineapi.NewValidatingPolicy(policy)
	results := newTestScanner(t).ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, nil, policyRef)
	require.Len(t, results, 1, "cluster-scoped policy must still reach the evaluator")
	var result ScanResult
	for _, candidate := range results {
		result = candidate
	}
	require.NoError(t, result.Error)
	require.NotNil(t, result.EngineResponse)
	require.NotEmpty(t, result.EngineResponse.PolicyResponse.Rules)
	assert.Equal(t, engineapi.RuleStatusFail, result.EngineResponse.PolicyResponse.Rules[0].Status())
	assert.Equal(t, "cluster policy evaluated cluster-node-k2", result.EngineResponse.PolicyResponse.Rules[0].Message())
}

func TestScanResource_ImageValidatingPolicy(t *testing.T) {
	ivp := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ivp", ResourceVersion: "1"},
		Spec:       podMatchSpec,
	}
	policy := engineapi.NewImageValidatingPolicy(ivp)

	resource, gvr := newDeploymentResource()
	results := newTestScanner(t).ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, nil, policy)

	assert.Len(t, results, 1, "ImageValidatingPolicy must not be silently skipped by the scanner")
}

func newPodResource() (unstructured.Unstructured, schema.GroupVersionResource) {
	resource := unstructured.Unstructured{}
	resource.SetGroupVersionKind(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"})
	resource.SetName("test-pod")
	resource.SetNamespace("test-ns")
	resource.SetLabels(map[string]string{"app": "demo"})
	return resource, schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
}

// TestScanResource_MutatingPolicy_MutateExisting reproduces the background-scan
// gap where a MutatingPolicy with mutateExisting enabled was silently skipped by
// the scanner: the scanner builds a single-policy provider and calls
// Fetch(ctx, false), which (before the fix) filtered mutate-existing policies
// out, so the engine evaluated nothing and the scan produced no rules.
func TestScanResource_MutatingPolicy_MutateExisting(t *testing.T) {
	enabled := true
	mp := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mp", ResourceVersion: "1"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{"CREATE"},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
						},
					},
				}},
			},
			EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
				MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
					Enabled: &enabled,
				},
			},
			Mutations: []admissionregistrationv1alpha1.Mutation{{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
					Expression: `[JSONPatch{op: "add", path: "/metadata/labels/scanned", value: "true"}]`,
				},
			}},
		},
	}
	policy := engineapi.NewMutatingPolicy(mp)

	resource, gvr := newPodResource()
	results := newTestScannerWithTypeConverter(t).ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, nil, policy)

	assert.Len(t, results, 1, "mutateExisting MutatingPolicy must produce a scan result")
	for _, sr := range results {
		if assert.NotNil(t, sr.EngineResponse) {
			assert.NotEmpty(t, sr.EngineResponse.PolicyResponse.Rules, "mutateExisting MutatingPolicy must be evaluated by the scanner, not silently skipped")
		}
	}
}

// TestScanResource_ExceptionScopeGatesExceptions pins that ScanResource's vpol path forwards the
// scanner's own configured exceptionScope to NewProvider, rather than a hardcoded scope: under
// ExceptionScopeAll a matching exception must reach the policy, and under ExceptionScopeNone (an
// unset --exceptionNamespace) the same exception must be silently ignored.
func TestScanResource_ExceptionScopeGatesExceptions(t *testing.T) {
	vp := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "deny-all", ResourceVersion: "1"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{"CREATE"},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{Expression: "false", Message: "denied"}},
		},
	}
	exception := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "exempt"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "deny-all", Kind: "ValidatingPolicy"}},
		},
	}
	policy := engineapi.NewValidatingPolicy(vp)
	resource, gvr := newPodResource()

	t.Run("ExceptionScopeAll applies the exception", func(t *testing.T) {
		scanner := newTestScannerWithScope(t, celengine.ExceptionScopeAll)
		results := scanner.ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, []*policiesv1beta1.PolicyException{exception}, policy)
		require.Len(t, results, 1)
		for _, sr := range results {
			require.NotNil(t, sr.EngineResponse)
			require.NotEmpty(t, sr.EngineResponse.PolicyResponse.Rules)
			assert.NotEmpty(t, sr.EngineResponse.PolicyResponse.Rules[0].Exceptions(), "ExceptionScopeAll must let the matching exception reach the policy")
		}
	})

	t.Run("ExceptionScopeNone ignores the exception", func(t *testing.T) {
		scanner := newTestScannerWithScope(t, celengine.ExceptionScopeNone)
		results := scanner.ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, []*policiesv1beta1.PolicyException{exception}, policy)
		require.Len(t, results, 1)
		for _, sr := range results {
			require.NotNil(t, sr.EngineResponse)
			require.NotEmpty(t, sr.EngineResponse.PolicyResponse.Rules)
			assert.Empty(t, sr.EngineResponse.PolicyResponse.Rules[0].Exceptions(), "an unset --exceptionNamespace must silently ignore the exception, not apply it")
		}
	})
}

func TestFilterMatchConditionSkips(t *testing.T) {
	tests := []struct {
		name          string
		rules         []engineapi.RuleResponse
		expectedCount int
	}{
		{
			name:          "empty input",
			rules:         []engineapi.RuleResponse{},
			expectedCount: 0,
		},
		{
			name: "skip with SkipReasonMatchConditions is filtered out",
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("rule-1", engineapi.Validation, "skip", nil).WithSkipReason(engineapi.SkipReasonMatchConditions),
			},
			expectedCount: 0,
		},
		{
			name: "skip without SkipReason is kept",
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("rule-1", engineapi.Validation, "skip", nil),
			},
			expectedCount: 1,
		},
		{
			name: "skip from PolicyException is kept",
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("exception", engineapi.Validation, "rule is skipped due to policy exception", nil),
			},
			expectedCount: 1,
		},
		{
			name: "pass and fail rules are never filtered",
			rules: []engineapi.RuleResponse{
				*engineapi.RulePass("rule-1", engineapi.Validation, "pass", nil),
				*engineapi.RuleFail("rule-2", engineapi.Validation, "fail", nil),
			},
			expectedCount: 2,
		},
		{
			name: "mixed -- only matchConditions skips are removed",
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("rule-1", engineapi.Validation, "skip", nil).WithSkipReason(engineapi.SkipReasonMatchConditions),
				*engineapi.RulePass("rule-2", engineapi.Validation, "pass", nil),
				*engineapi.RuleSkip("exception", engineapi.Validation, "policy exception", nil),
			},
			expectedCount: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := filterMatchConditionSkips(tt.rules)
			assert.Equal(t, tt.expectedCount, len(got))
		})
	}
}
