package utils

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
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
	return NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nil, celengine.ExceptionScopeAll, nil)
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
	return NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nil, scope, nil)
}

func newTestScannerWithTypeConverter(t *testing.T) Scanner {
	t.Helper()
	scheme := runtime.NewScheme()
	assert.NoError(t, kubescheme.AddToScheme(scheme))
	dClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	return NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nilTypeConverterManager{}, celengine.ExceptionScopeAll, nil)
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

type spyImageVerifyCache struct {
	getCalled bool
	imageRef  string
	attestors []policiesv1beta1.Attestor
}

var _ imageverifycache.Client = (*spyImageVerifyCache)(nil)

func (s *spyImageVerifyCache) Get(imageRef string, attestors []policiesv1beta1.Attestor, attestation *policiesv1beta1.Attestation) (bool, map[string][]byte, error) {
	s.getCalled = true
	s.imageRef = imageRef
	s.attestors = attestors
	return true, nil, nil
}

func (s *spyImageVerifyCache) Set(imageRef string, attestors []policiesv1beta1.Attestor, attestation *policiesv1beta1.Attestation, payloads map[string][]byte) (bool, error) {
	return true, nil
}

func (s *spyImageVerifyCache) GetNegative(imageRef string, attestors []policiesv1beta1.Attestor, attestation *policiesv1beta1.Attestation, credentialScope string) (bool, int, []imageverifycache.NegativeDiagnostic, error) {
	return false, 0, nil, nil
}

func (s *spyImageVerifyCache) SetNegative(imageRef string, attestors []policiesv1beta1.Attestor, attestation *policiesv1beta1.Attestation, credentialScope string, count int, diags []imageverifycache.NegativeDiagnostic) (bool, error) {
	return true, nil
}

func TestNewScanner_ImageVerifyCache(t *testing.T) {
	scheme := runtime.NewScheme()
	assert.NoError(t, kubescheme.AddToScheme(scheme))
	dClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	scannerNil := NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nil, celengine.ExceptionScopeAll, nil)
	sImplNil, ok := scannerNil.(*scanner)
	assert.True(t, ok)
	assert.Nil(t, sImplNil.ivCache)

	spy := &spyImageVerifyCache{}
	scannerWithCache := NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nil, celengine.ExceptionScopeAll, spy)
	sImplCache, ok := scannerWithCache.(*scanner)
	assert.True(t, ok)
	assert.Equal(t, spy, sImplCache.ivCache)

	providerCache := NewProviderCache()
	scannerWithProviderCache := NewScannerWithCache(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nil, celengine.ExceptionScopeAll, providerCache, spy)
	sImplProviderCache, ok := scannerWithProviderCache.(*scanner)
	assert.True(t, ok)
	assert.Equal(t, spy, sImplProviderCache.ivCache)
	assert.Equal(t, providerCache, sImplProviderCache.providerCache)
}

// TestScanResource_ImageValidatingPolicy_UsesImageVerifyCache verifies that the
// image verification cache passed to NewScanner is plumbed into the IVPOL engine
// and queried with container image references during background scans.
// Testing the cache-hit path ensures hermetic execution without external registry network calls.
func TestScanResource_ImageValidatingPolicy_UsesImageVerifyCache(t *testing.T) {
	scheme := runtime.NewScheme()
	assert.NoError(t, kubescheme.AddToScheme(scheme))
	dClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	spy := &spyImageVerifyCache{}
	scannerWithCache := NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), dClient, nil, nil, nil, nil, celengine.ExceptionScopeAll, spy)

	testImage := "ghcr.io/kyverno/test-image@sha256:bb065582c0762a5b6f38fe1cb340156cc5e2eec024c0d0c3eb1bc4fc9f67a6d8"
	podResource := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"name":      "test-pod",
				"namespace": "test-ns",
			},
			"spec": map[string]interface{}{
				"containers": []interface{}{
					map[string]interface{}{
						"name":  "app",
						"image": testImage,
					},
				},
			},
		},
	}
	podGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}

	ivp := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ivp-cache", ResourceVersion: "1"},
		Spec: policiesv1beta1.ImageValidatingPolicySpec{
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
			MatchImageReferences: []policiesv1beta1.MatchImageReference{
				{
					Glob: "ghcr.io/*",
				},
			},
			Attestors: []policiesv1beta1.Attestor{
				{
					Name: "notary",
					Notary: &policiesv1beta1.Notary{
						Certs: &policiesv1beta1.StringOrExpression{
							Value: "test-cert",
						},
					},
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{
					Expression: "images.containers.map(image, verifyImageSignatures(image, [attestors.notary])).all(e, e > 0)",
				},
			},
		},
	}
	policy := engineapi.NewImageValidatingPolicy(ivp)

	results := scannerWithCache.ScanResource(t.Context(), podResource, podGVR, "", nil, nil, nil, nil, policy)
	assert.Len(t, results, 1)
	var result ScanResult
	for _, res := range results {
		result = res
	}
	assert.NoError(t, result.Error)
	if assert.NotNil(t, result.EngineResponse) && assert.Len(t, result.EngineResponse.PolicyResponse.Rules, 1) {
		assert.Equal(t, engineapi.RuleStatusPass, result.EngineResponse.PolicyResponse.Rules[0].Status())
	}
	assert.True(t, spy.getCalled, "expected image verification cache Get to be called during scan")
	assert.Equal(t, testImage, spy.imageRef)
	if assert.Len(t, spy.attestors, 1) {
		assert.Equal(t, "notary", spy.attestors[0].Name)
	}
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
