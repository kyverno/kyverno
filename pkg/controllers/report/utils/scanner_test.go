package utils

import (
	"context"
	"testing"

	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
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

	return NewScanner(
		logging.GlobalLogger(),
		config.NewDefaultConfiguration(false),
		dClient,
		nil,
		nil,
		nil,
		nil,
		celengine.ExceptionScopeAll,
	)
}

// nilTypeConverterManager is a no-op TypeConverterManager for tests that exercise
// JSONPatch mutations, which do not need a type converter.
type nilTypeConverterManager struct{}

func (nilTypeConverterManager) GetTypeConverter(schema.GroupVersionKind) managedfields.TypeConverter {
	return nil
}

func (nilTypeConverterManager) Run(context.Context) {}

// newTestScannerWithScope creates a scanner configured with the requested exception scope.
func newTestScannerWithScope(t *testing.T, scope celengine.ExceptionScope) Scanner {
	t.Helper()

	scheme := runtime.NewScheme()
	assert.NoError(t, kubescheme.AddToScheme(scheme))

	dClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)

	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	return NewScanner(
		logging.GlobalLogger(),
		config.NewDefaultConfiguration(false),
		dClient,
		nil,
		nil,
		nil,
		nil,
		scope,
	)
}

func newTestScannerWithTypeConverter(t *testing.T) Scanner {
	t.Helper()

	scheme := runtime.NewScheme()
	assert.NoError(t, kubescheme.AddToScheme(scheme))

	dClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)

	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	return NewScanner(
		logging.GlobalLogger(),
		config.NewDefaultConfiguration(false),
		dClient,
		nil,
		nil,
		nil,
		nilTypeConverterManager{},
		celengine.ExceptionScopeAll,
	)
}

// newPodResource creates a Pod containing a container and image.
// ImageValidatingPolicy needs the Pod spec to extract container images.
func newPodResource() (unstructured.Unstructured, schema.GroupVersionResource) {
	resource := unstructured.Unstructured{}

	resource.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "",
		Version: "v1",
		Kind:    "Pod",
	})

	resource.SetName("test-pod")
	resource.SetNamespace("test-ns")
	resource.SetLabels(map[string]string{
		"app": "demo",
	})

	resource.Object["spec"] = map[string]interface{}{
		"containers": []interface{}{
			map[string]interface{}{
				"name":  "test-container",
				"image": "ghcr.io/kyverno/test-image:v1",
			},
		},
	}

	return resource, schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "pods",
	}
}

func TestScanResource_NamespacedImageValidatingPolicy(t *testing.T) {
	nivp := &policiesv1beta1.NamespacedImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-nivp",
			Namespace:       "test-ns",
			ResourceVersion: "1",
		},
		Spec: podMatchSpec,
	}

	policy := engineapi.NewNamespacedImageValidatingPolicy(nivp)

	resource, gvr := newPodResource()

	results := newTestScanner(t).ScanResource(
		t.Context(),
		resource,
		gvr,
		"",
		nil,
		nil,
		nil,
		nil,
		policy,
	)

	assert.Len(
		t,
		results,
		1,
		"NamespacedImageValidatingPolicy must not be silently skipped by the scanner",
	)
}

func TestScanResource_ImageValidatingPolicy(t *testing.T) {
	ivp := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-ivp",
			ResourceVersion: "1",
		},
		Spec: podMatchSpec,
	}

	policy := engineapi.NewImageValidatingPolicy(ivp)

	resource, gvr := newPodResource()

	results := newTestScanner(t).ScanResource(
		t.Context(),
		resource,
		gvr,
		"",
		nil,
		nil,
		nil,
		nil,
		policy,
	)

	assert.Len(
		t,
		results,
		1,
		"ImageValidatingPolicy must not be silently skipped by the scanner",
	)
}

// TestScanResource_ImageValidatingPolicy_DefaultsBackgroundUserInfo verifies
// that ImageValidatingPolicy CEL validations can read the default username,
// UID, and groups during a background scan.
// TestScanResource_ImageValidatingPolicy_DefaultsBackgroundUserInfo mirrors the VP test for
// ImageValidatingPolicy: a matching identity passes, a non-matching identity fails the validation.
func TestScanResource_ImageValidatingPolicy_DefaultsBackgroundUserInfo(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		wantStatus engineapi.RuleStatus
	}{
		{
			name: "matching background identity passes",
			expression: `
			request.userInfo.username == "system:kyverno:background-scan" &&
			request.userInfo.uid == "system:kyverno:background-scan" &&
			request.userInfo.groups == ["system:kyverno:background-scan"]
		`,
			wantStatus: engineapi.RuleStatusPass,
		},
		{
			name:       "non-matching identity fails the validation",
			expression: `request.userInfo.username == "system:serviceaccount:other:user"`,
			wantStatus: engineapi.RuleStatusFail,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifyDigest := false
			required := false
			mutateDigest := false

			ivp := &policiesv1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "check-background-user",
					ResourceVersion: "1",
				},
				Spec: podMatchSpec,
			}
			ivp.Spec.MatchImageReferences = []policiesv1beta1.MatchImageReference{
				{Glob: "ghcr.io/kyverno/*"},
			}
			// This test exercises request.userInfo, not signature verification.
			// Disable image digest and verification requirements.
			ivp.Spec.ValidationConfigurations = policiesv1alpha1.ValidationConfiguration{
				MutateDigest: &mutateDigest,
				VerifyDigest: &verifyDigest,
				Required:     &required,
			}
			ivp.Spec.Validations = []admissionregistrationv1.Validation{{
				Expression: tt.expression,
				Message:    "background user information does not match",
			}}

			policy := engineapi.NewImageValidatingPolicy(ivp)
			resource, gvr := newPodResource()

			results := newTestScanner(t).ScanResource(
				t.Context(), resource, gvr, "", nil, nil, nil, nil, policy,
			)

			require.Len(t, results, 1)
			for _, sr := range results {
				require.NoError(t, sr.Error)
				require.NotNil(t, sr.EngineResponse)
				require.NotEmpty(t, sr.EngineResponse.PolicyResponse.Rules)

				rule := sr.EngineResponse.PolicyResponse.Rules[0]
				assert.Equal(t, tt.wantStatus, rule.Status())
			}
		})
	}
}

// TestScanResource_MutatingPolicy_MutateExisting reproduces the background-scan
// gap where a MutatingPolicy with mutateExisting enabled was silently skipped.

func TestScanResource_MutatingPolicy_MutateExisting(t *testing.T) {
	enabled := true

	mp := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-mp",
			ResourceVersion: "1",
		},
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

	results := newTestScannerWithTypeConverter(t).ScanResource(
		t.Context(),
		resource,
		gvr,
		"",
		nil,
		nil,
		nil,
		nil,
		policy,
	)

	require.Len(t, results, 1, "mutateExisting MutatingPolicy must produce a scan result")

	for _, sr := range results {
		require.NoError(t, sr.Error)
		require.NotNil(t, sr.EngineResponse)
		require.NotEmpty(
			t,
			sr.EngineResponse.PolicyResponse.Rules,
			"mutateExisting MutatingPolicy must be evaluated by the scanner, not silently skipped",
		)
	}
}

// TestScanResource_MutatingPolicy_DefaultsBackgroundUserInfo verifies that
// CEL match conditions can access the default user identity during a background scan.
func TestScanResource_MutatingPolicy_DefaultsBackgroundUserInfo(t *testing.T) {
	enabled := true
	failurePolicy := admissionregistrationv1.Ignore

	tests := []struct {
		name           string
		matchCondition string
		wantStatus     engineapi.RuleStatus
		wantSkipReason engineapi.SkipReason
		wantMessage    string
	}{
		{
			name: "matching background identity reaches the mutation",
			matchCondition: `request.userInfo.username == "system:kyverno:background-scan" &&
        request.userInfo.uid == "system:kyverno:background-scan" &&
        request.userInfo.groups == ["system:kyverno:background-scan"]`,
			wantStatus:  engineapi.RuleStatusFail,
			wantMessage: "mutation is not applied",
		},
		{
			name:           "non-matching identity is skipped on match conditions",
			matchCondition: `request.userInfo.username == "system:serviceaccount:other:user"`,
			wantStatus:     engineapi.RuleStatusSkip,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mp := &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "check-background-user",
					ResourceVersion: "1",
				},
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
					FailurePolicy: &failurePolicy,
					MatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "background-user-info",
						Expression: tt.matchCondition,
					}},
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

			results := newTestScannerWithTypeConverter(t).ScanResource(
				t.Context(), resource, gvr, "", nil, nil, nil, nil, policy,
			)

			require.Len(t, results, 1)
			for _, sr := range results {
				require.NoError(t, sr.Error)
				require.NotNil(t, sr.EngineResponse)
				require.NotEmpty(t, sr.EngineResponse.PolicyResponse.Rules)

				rule := sr.EngineResponse.PolicyResponse.Rules[0]
				assert.Equal(t, tt.wantStatus, rule.Status())
				if tt.wantSkipReason != "" {
					assert.Equal(t, tt.wantSkipReason, rule.SkipReason())
				}
				if tt.wantMessage != "" {
					assert.Equal(t, tt.wantMessage, rule.Message())
				}
			}
		})
	}
}

// TestScanResource_ValidatingPolicy_DefaultsBackgroundUserInfo verifies that a CEL validation can read
// the default background username, UID and groups, and that an identity-dependent validation can still
// reject the resource (so a policy that always passes cannot satisfy the test).
func TestScanResource_ValidatingPolicy_DefaultsBackgroundUserInfo(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		wantStatus engineapi.RuleStatus
	}{
		{
			name: "matching background identity passes",
			expression: `
					request.userInfo.username == "system:kyverno:background-scan" &&
					request.userInfo.uid == "system:kyverno:background-scan" &&
					request.userInfo.groups == ["system:kyverno:background-scan"]
				`,
			wantStatus: engineapi.RuleStatusPass,
		},
		{
			name:       "non-matching identity fails the validation",
			expression: `request.userInfo.username == "system:serviceaccount:other:user"`,
			wantStatus: engineapi.RuleStatusFail,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vp := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "check-background-user",
					ResourceVersion: "1",
				},
				Spec: policiesv1beta1.ValidatingPolicySpec{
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
					Validations: []admissionregistrationv1.Validation{{
						Expression: tt.expression,
						Message:    "background user information does not match",
					}},
				},
			}

			policy := engineapi.NewValidatingPolicy(vp)
			resource, gvr := newPodResource()

			results := newTestScanner(t).ScanResource(
				t.Context(), resource, gvr, "", nil, nil, nil, nil, policy,
			)

			require.Len(t, results, 1)
			for _, sr := range results {
				require.NoError(t, sr.Error)
				require.NotNil(t, sr.EngineResponse)
				require.NotEmpty(t, sr.EngineResponse.PolicyResponse.Rules)

				rule := sr.EngineResponse.PolicyResponse.Rules[0]
				assert.Equal(t, tt.wantStatus, rule.Status())
			}
		})
	}
}

// TestScanResource_ExceptionScopeGatesExceptions verifies that ScanResource's
// ValidatingPolicy path forwards the scanner's configured exception scope.
func TestScanResource_ExceptionScopeGatesExceptions(t *testing.T) {
	vp := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "deny-all",
			ResourceVersion: "1",
		},
		Spec: policiesv1beta1.ValidatingPolicySpec{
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
			Validations: []admissionregistrationv1.Validation{{
				Expression: "false",
				Message:    "denied",
			}},
		},
	}

	exception := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{
			Name: "exempt",
		},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{
				Name: "deny-all",
				Kind: "ValidatingPolicy",
			}},
		},
	}

	policy := engineapi.NewValidatingPolicy(vp)

	resource, gvr := newPodResource()

	t.Run("ExceptionScopeAll applies the exception", func(t *testing.T) {
		scanner := newTestScannerWithScope(t, celengine.ExceptionScopeAll)

		results := scanner.ScanResource(
			t.Context(),
			resource,
			gvr,
			"",
			nil,
			nil,
			nil,
			[]*policiesv1beta1.PolicyException{exception},
			policy,
		)

		require.Len(t, results, 1)

		for _, sr := range results {
			require.NotNil(t, sr.EngineResponse)
			require.NotEmpty(t, sr.EngineResponse.PolicyResponse.Rules)

			assert.NotEmpty(
				t,
				sr.EngineResponse.PolicyResponse.Rules[0].Exceptions(),
				"ExceptionScopeAll must let the matching exception reach the policy",
			)
		}
	})

	t.Run("ExceptionScopeNone ignores the exception", func(t *testing.T) {
		scanner := newTestScannerWithScope(t, celengine.ExceptionScopeNone)

		results := scanner.ScanResource(
			t.Context(),
			resource,
			gvr,
			"",
			nil,
			nil,
			nil,
			[]*policiesv1beta1.PolicyException{exception},
			policy,
		)

		require.Len(t, results, 1)

		for _, sr := range results {
			require.NotNil(t, sr.EngineResponse)
			require.NotEmpty(t, sr.EngineResponse.PolicyResponse.Rules)

			assert.Empty(
				t,
				sr.EngineResponse.PolicyResponse.Rules[0].Exceptions(),
				"ExceptionScopeNone must ignore the matching exception",
			)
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
				*engineapi.RuleSkip(
					"rule-1",
					engineapi.Validation,
					"skip",
					nil,
				).WithSkipReason(engineapi.SkipReasonMatchConditions),
			},
			expectedCount: 0,
		},
		{
			name: "skip without SkipReason is kept",
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip(
					"rule-1",
					engineapi.Validation,
					"skip",
					nil,
				),
			},
			expectedCount: 1,
		},
		{
			name: "skip from PolicyException is kept",
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip(
					"exception",
					engineapi.Validation,
					"rule is skipped due to policy exception",
					nil,
				),
			},
			expectedCount: 1,
		},
		{
			name: "pass and fail rules are never filtered",
			rules: []engineapi.RuleResponse{
				*engineapi.RulePass(
					"rule-1",
					engineapi.Validation,
					"pass",
					nil,
				),
				*engineapi.RuleFail(
					"rule-2",
					engineapi.Validation,
					"fail",
					nil,
				),
			},
			expectedCount: 2,
		},
		{
			name: "mixed: only matchConditions skips are removed",
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip(
					"rule-1",
					engineapi.Validation,
					"skip",
					nil,
				).WithSkipReason(engineapi.SkipReasonMatchConditions),
				*engineapi.RulePass(
					"rule-2",
					engineapi.Validation,
					"pass",
					nil,
				),
				*engineapi.RuleSkip(
					"exception",
					engineapi.Validation,
					"policy exception",
					nil,
				),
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
