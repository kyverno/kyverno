package admissionpolicygenerator

import (
	"context"
	"strings"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	admissionregistrationv1alpha1listers "k8s.io/client-go/listers/admissionregistration/v1alpha1"
	admissionregistrationv1beta1listers "k8s.io/client-go/listers/admissionregistration/v1beta1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

// TestPreferredMAPVersion tests that the controller selects the right API version
// based on which listers are initialised, with v1beta1 taking precedence.
func TestPreferredMAPVersion(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*controller)
		wantVer admissionpolicy.MutatingAdmissionPolicyVersion
		wantOk  bool
	}{
		{
			name: "v1beta1 when both beta listers are set",
			setup: func(c *controller) {
				c.mapBetaLister = &mockMAPBetaLister{}
				c.mapbindingBetaLister = &mockMAPBindingBetaLister{}
			},
			wantVer: admissionpolicy.MutatingAdmissionPolicyVersionV1beta1,
			wantOk:  true,
		},
		{
			name: "v1alpha1 when both alpha listers are set",
			setup: func(c *controller) {
				c.mapAlphaLister = &mockMAPAlphaLister{}
				c.mapbindingAlphaLister = &mockMAPBindingAlphaLister{}
			},
			wantVer: admissionpolicy.MutatingAdmissionPolicyVersionV1alpha1,
			wantOk:  true,
		},
		{
			name: "v1beta1 preferred when all four listers are set",
			setup: func(c *controller) {
				c.mapBetaLister = &mockMAPBetaLister{}
				c.mapbindingBetaLister = &mockMAPBindingBetaLister{}
				c.mapAlphaLister = &mockMAPAlphaLister{}
				c.mapbindingAlphaLister = &mockMAPBindingAlphaLister{}
			},
			wantVer: admissionpolicy.MutatingAdmissionPolicyVersionV1beta1,
			wantOk:  true,
		},
		{
			name:    "not ok when only policy lister is set (binding missing)",
			setup:   func(c *controller) { c.mapBetaLister = &mockMAPBetaLister{} },
			wantVer: "",
			wantOk:  false,
		},
		{
			name:    "not ok when neither lister is set",
			setup:   func(c *controller) {},
			wantVer: "",
			wantOk:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &controller{}
			tt.setup(c)
			got, ok := c.preferredMAPVersion()
			assert.Equal(t, tt.wantOk, ok)
			assert.Equal(t, tt.wantVer, got)
		})
	}
}

// TestHandleMAPGeneration_NoLister verifies that handleMAPGeneration is a no-op
// when no MAP listers are configured (e.g. the MAP API is not available on the cluster).
func TestHandleMAPGeneration_NoLister(t *testing.T) {
	c := &controller{}
	err := c.handleMAPGeneration(context.Background(), &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
	})
	assert.NoError(t, err)
}

func mapGenEnabled() *policiesv1beta1.MutatingPolicyAutogenConfiguration {
	return &policiesv1beta1.MutatingPolicyAutogenConfiguration{
		MutatingAdmissionPolicy: &policiesv1beta1.MAPGenerationConfiguration{Enabled: ptr.To(true)},
	}
}

// podsMatchConstraints is a pods-only CREATE match, which makes pod-controller autogen eligible.
func podsMatchConstraints() *admissionregistrationv1.MatchResources {
	return &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"pods"},
					},
				},
			},
		},
	}
}

func mapGenEnabledWithPodControllerAutogen() *policiesv1beta1.MutatingPolicyAutogenConfiguration {
	cfg := mapGenEnabled()
	cfg.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{
		Controllers: []string{"deployments"},
	}
	return cfg
}

// TestMapGenerationSkipReason covers the decision of whether a MutatingAdmissionPolicy may be
// generated for a MutatingPolicy. A policy using useServerSideApply mutates atomic fields that a
// native MutatingAdmissionPolicy rejects, so generation must be skipped, otherwise the generated MAP
// becomes the sole admission path and the mutation breaks.
func TestMapGenerationSkipReason(t *testing.T) {
	tests := []struct {
		name       string
		policy     *policiesv1beta1.MutatingPolicy
		wantSkip   bool
		wantReason string
	}{
		{
			name: "generation not enabled",
			policy: &policiesv1beta1.MutatingPolicy{
				Spec: policiesv1beta1.MutatingPolicySpec{},
			},
			wantSkip:   true,
			wantReason: "skip generating MutatingAdmissionPolicy: not enabled.",
		},
		{
			name: "generation enabled, plain mutation",
			policy: &policiesv1beta1.MutatingPolicy{
				Spec: policiesv1beta1.MutatingPolicySpec{
					AutogenConfiguration: mapGenEnabled(),
				},
			},
			wantSkip: false,
		},
		{
			name: "generation enabled with useServerSideApply",
			policy: &policiesv1beta1.MutatingPolicy{
				Spec: policiesv1beta1.MutatingPolicySpec{
					AutogenConfiguration: mapGenEnabled(),
					EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
						UseServerSideApply: true,
					},
				},
			},
			wantSkip:   true,
			wantReason: "skip generating MutatingAdmissionPolicy: useServerSideApply is enabled, which mutates atomic fields that a native MutatingAdmissionPolicy rejects.",
		},
		{
			// autogen and MAP generation enabled, status.autogen already populated
			name: "generation enabled with pod controllers autogen, status already populated",
			policy: &policiesv1beta1.MutatingPolicy{
				Spec: policiesv1beta1.MutatingPolicySpec{
					AutogenConfiguration: mapGenEnabledWithPodControllerAutogen(),
					MatchConstraints:     podsMatchConstraints(),
				},
				Status: policiesv1beta1.MutatingPolicyStatus{
					Autogen: policiesv1beta1.MutatingPolicyAutogenStatus{
						Configs: map[string]policiesv1beta1.MutatingPolicyAutogen{"deployments": {}},
					},
				},
			},
			wantSkip:   true,
			wantReason: "skip generating MutatingAdmissionPolicy: pod controllers autogen is enabled.",
		},
		{
			// same spec, but status.autogen is still empty (policystatus has not reconciled yet)
			name: "generation enabled with pod controllers autogen, status NOT yet populated (race window)",
			policy: &policiesv1beta1.MutatingPolicy{
				Spec: policiesv1beta1.MutatingPolicySpec{
					AutogenConfiguration: mapGenEnabledWithPodControllerAutogen(),
					MatchConstraints:     podsMatchConstraints(),
				},
			},
			wantSkip:   true,
			wantReason: "skip generating MutatingAdmissionPolicy: pod controllers autogen is enabled.",
		},
		{
			name: "generation enabled with admission evaluation disabled",
			policy: &policiesv1beta1.MutatingPolicy{
				Spec: policiesv1beta1.MutatingPolicySpec{
					AutogenConfiguration: mapGenEnabled(),
					EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
						Admission: &policiesv1beta1.AdmissionConfiguration{
							Enabled: ptr.To(false),
						},
					},
				},
			},
			wantSkip:   true,
			wantReason: "skip generating MutatingAdmissionPolicy: admission evaluation is disabled.",
		},
		{
			name: "generation enabled with targetMatchConstraints resourceRules",
			policy: &policiesv1beta1.MutatingPolicy{
				Spec: policiesv1beta1.MutatingPolicySpec{
					AutogenConfiguration: mapGenEnabled(),
					TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
						MatchResources: *podsMatchConstraints(),
					},
				},
			},
			wantSkip:   true,
			wantReason: "skip generating MutatingAdmissionPolicy: targetMatchConstraints is configured for mutateExisting.",
		},
		{
			name: "generation enabled with targetMatchConstraints expression",
			policy: &policiesv1beta1.MutatingPolicy{
				Spec: policiesv1beta1.MutatingPolicySpec{
					AutogenConfiguration: mapGenEnabled(),
					TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
						Expression: `object.metadata.namespace == "default"`,
					},
				},
			},
			wantSkip:   true,
			wantReason: "skip generating MutatingAdmissionPolicy: targetMatchConstraints is configured for mutateExisting.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, err := mapGenerationSkipReason(tt.policy)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantSkip, reason != "")
			if tt.wantReason != "" {
				assert.Equal(t, tt.wantReason, reason)
			}
		})
	}
}

// Mock implementations for listers

type mockMAPBetaLister struct{}

func (m *mockMAPBetaLister) List(selector labels.Selector) ([]*admissionregistrationv1beta1.MutatingAdmissionPolicy, error) {
	return nil, nil
}

func (m *mockMAPBetaLister) Get(name string) (*admissionregistrationv1beta1.MutatingAdmissionPolicy, error) {
	return nil, nil
}

type mockMAPBindingBetaLister struct{}

func (m *mockMAPBindingBetaLister) List(selector labels.Selector) ([]*admissionregistrationv1beta1.MutatingAdmissionPolicyBinding, error) {
	return nil, nil
}

func (m *mockMAPBindingBetaLister) Get(name string) (*admissionregistrationv1beta1.MutatingAdmissionPolicyBinding, error) {
	return nil, nil
}

type mockMAPAlphaLister struct{}

func (m *mockMAPAlphaLister) List(selector labels.Selector) ([]*admissionregistrationv1alpha1.MutatingAdmissionPolicy, error) {
	return nil, nil
}

func (m *mockMAPAlphaLister) Get(name string) (*admissionregistrationv1alpha1.MutatingAdmissionPolicy, error) {
	return nil, nil
}

type mockMAPBindingAlphaLister struct{}

func (m *mockMAPBindingAlphaLister) List(selector labels.Selector) ([]*admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding, error) {
	return nil, nil
}

func (m *mockMAPBindingAlphaLister) Get(name string) (*admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding, error) {
	return nil, nil
}

func newMAPTestController(
	t *testing.T,
	mpol *policiesv1beta1.MutatingPolicy,
	existingMAP *admissionregistrationv1beta1.MutatingAdmissionPolicy,
	existingBinding *admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	polexs ...*policiesv1beta1.PolicyException,
) (*controller, *kubefake.Clientset, *versionedfake.Clientset) {
	t.Helper()
	var kubeObjects []runtime.Object
	if existingMAP != nil {
		kubeObjects = append(kubeObjects, existingMAP)
	}
	if existingBinding != nil {
		kubeObjects = append(kubeObjects, existingBinding)
	}
	kubeClient := kubefake.NewSimpleClientset(kubeObjects...)

	var kyvernoObjects []runtime.Object
	kyvernoObjects = append(kyvernoObjects, mpol)
	for _, p := range polexs {
		kyvernoObjects = append(kyvernoObjects, p)
	}
	kyvernoClient := versionedfake.NewSimpleClientset(kyvernoObjects...)

	celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, p := range polexs {
		require.NoError(t, celpolexIndexer.Add(p))
	}
	mapBetaIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if existingMAP != nil {
		require.NoError(t, mapBetaIndexer.Add(existingMAP))
	}
	mapBindingBetaIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if existingBinding != nil {
		require.NoError(t, mapBindingBetaIndexer.Add(existingBinding))
	}

	c := &controller{
		client:          kubeClient,
		kyvernoClient:   kyvernoClient,
		discoveryClient: dclient.NewEmptyFakeClient().Discovery(),
		eventGen:        event.NewFake(),
		checker:         permissiveAuthChecker{},
		polexEnabled:    true,
		// "*" so the fixture's polex, which carries no namespace scoping intent of its own,
		// is honoured by getCELExceptions; this test is about oversized-exception cleanup,
		// not about exceptionNamespace scoping.
		exceptionNamespace:   "*",
		celpolexLister:       policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer),
		mapBetaLister:        admissionregistrationv1beta1listers.NewMutatingAdmissionPolicyLister(mapBetaIndexer),
		mapbindingBetaLister: admissionregistrationv1beta1listers.NewMutatingAdmissionPolicyBindingLister(mapBindingBetaIndexer),
	}
	return c, kubeClient, kyvernoClient
}

func TestHandleMAPGeneration_ExistingMAPDeletedOnOversizedCELException(t *testing.T) {
	ctx := context.Background()
	cfg := mapGenEnabled()
	cfg.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{
		Controllers: []string{},
	}
	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-mutate-pods",
		},
		Spec: policiesv1beta1.MutatingPolicySpec{
			AutogenConfiguration: cfg,
			MatchConstraints:     podsMatchConstraints(),
		},
		Status: policiesv1beta1.MutatingPolicyStatus{
			Generated: true,
		},
	}

	existingMAP := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mpol-test-mutate-pods",
		},
	}
	existingBinding := &admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mpol-test-mutate-pods-binding",
		},
	}

	hugeCond := `"` + strings.Repeat("a", 55000) + `" != ""`
	polex := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "oversized-polex",
		},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{
				{Name: "test-mutate-pods", Kind: "MutatingPolicy"},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "c1", Expression: hugeCond},
				{Name: "c2", Expression: hugeCond},
			},
		},
	}

	c, kubeClient, kyvernoClient := newMAPTestController(t, mpol, existingMAP, existingBinding, polex)
	require.NoError(t, c.handleMAPGeneration(ctx, mpol))

	// Pre-existing native MAP and binding must be deleted through the cleanup path
	_, mapErr := kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicies().Get(ctx, "mpol-test-mutate-pods", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(mapErr), "existing MutatingAdmissionPolicy must be deleted: got %v", mapErr)

	_, bindingErr := kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicyBindings().Get(ctx, "mpol-test-mutate-pods-binding", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(bindingErr), "existing MutatingAdmissionPolicyBinding must be deleted: got %v", bindingErr)

	// Status.Generated must be transitioned from true to false with the size limit reason
	updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, "test-mutate-pods", metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, updated.Status.Generated)
	condStatus := updated.Status.GetConditionStatus()
	assert.Contains(t, condStatus.Message, "skip generating MutatingAdmissionPolicy:")
	assert.Contains(t, condStatus.Message, "exceeding the Kubernetes CEL code point limit (100000)")
}

func TestHandleMAPGeneration_DeletesExistingMAPWhenAdmissionDisabledOrTargetMatchConfigured(t *testing.T) {
	tests := []struct {
		name           string
		mutateSpec     func(*policiesv1beta1.MutatingPolicySpec)
		wantMsgContain string
	}{
		{
			name: "admission evaluation disabled",
			mutateSpec: func(spec *policiesv1beta1.MutatingPolicySpec) {
				spec.EvaluationConfiguration = &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					Admission: &policiesv1beta1.AdmissionConfiguration{Enabled: ptr.To(false)},
				}
			},
			wantMsgContain: "admission evaluation is disabled.",
		},
		{
			name: "targetMatchConstraints configured",
			mutateSpec: func(spec *policiesv1beta1.MutatingPolicySpec) {
				spec.TargetMatchConstraints = &policiesv1beta1.TargetMatchConstraints{
					MatchResources: *podsMatchConstraints(),
				}
			},
			wantMsgContain: "targetMatchConstraints is configured for mutateExisting.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := mapGenEnabled()
			cfg.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{
				Controllers: []string{},
			}
			mpol := &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "test-mutate-pods"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					AutogenConfiguration: cfg,
					MatchConstraints:     podsMatchConstraints(),
				},
				Status: policiesv1beta1.MutatingPolicyStatus{Generated: true},
			}
			tt.mutateSpec(&mpol.Spec)

			existingMAP := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "mpol-test-mutate-pods"},
			}
			existingBinding := &admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "mpol-test-mutate-pods-binding"},
			}

			c, kubeClient, kyvernoClient := newMAPTestController(t, mpol, existingMAP, existingBinding)
			require.NoError(t, c.handleMAPGeneration(ctx, mpol))

			_, mapErr := kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicies().Get(ctx, "mpol-test-mutate-pods", metav1.GetOptions{})
			assert.True(t, apierrors.IsNotFound(mapErr), "existing MutatingAdmissionPolicy must be deleted: got %v", mapErr)

			_, bindingErr := kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicyBindings().Get(ctx, "mpol-test-mutate-pods-binding", metav1.GetOptions{})
			assert.True(t, apierrors.IsNotFound(bindingErr), "existing MutatingAdmissionPolicyBinding must be deleted: got %v", bindingErr)

			updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, "test-mutate-pods", metav1.GetOptions{})
			require.NoError(t, err)
			assert.False(t, updated.Status.Generated)
			assert.Contains(t, updated.Status.GetConditionStatus().Message, tt.wantMsgContain)
		})
	}
}

func TestHandleMAPGeneration_CompensatingControlsPreserveMAP(t *testing.T) {
	ctx := context.Background()
	cfg := mapGenEnabled()
	cfg.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{
		Controllers: []string{},
	}
	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-mutate-pods",
		},
		Spec: policiesv1beta1.MutatingPolicySpec{
			AutogenConfiguration: cfg,
			MatchConstraints:     podsMatchConstraints(),
		},
	}

	// Exception carries compensating controls (validating-only), but under the size limit.
	// MAP generation performs a size-only check and must NOT reject this exception.
	polex := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "exception-with-controls",
		},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{
				{Name: "test-mutate-pods", Kind: "MutatingPolicy"},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "c1", Expression: "true"},
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.metadata.name != ''"},
			},
		},
	}

	c, kubeClient, kyvernoClient := newMAPTestController(t, mpol, nil, nil, polex)
	require.NoError(t, c.handleMAPGeneration(ctx, mpol))

	// Native MAP and binding SHOULD be created
	_, mapErr := kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicies().Get(ctx, "mpol-test-mutate-pods", metav1.GetOptions{})
	assert.NoError(t, mapErr, "MutatingAdmissionPolicy should be generated")

	_, bindingErr := kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicyBindings().Get(ctx, "mpol-test-mutate-pods-binding", metav1.GetOptions{})
	assert.NoError(t, bindingErr, "MutatingAdmissionPolicyBinding should be generated")

	updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, "test-mutate-pods", metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, updated.Status.Generated)
}

func TestHandleMAPGeneration_PreservesMatchConstraintsScope(t *testing.T) {
	ctx := context.Background()
	cfg := mapGenEnabled()
	cfg.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{
		Controllers: []string{},
	}
	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-scoped-map",
			UID:  "uid-scoped-map",
		},
		Spec: policiesv1beta1.MutatingPolicySpec{
			AutogenConfiguration: cfg,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"env": "staging"},
				},
				ObjectSelector: &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{{
						Key:      "exempt",
						Operator: metav1.LabelSelectorOpDoesNotExist,
					}},
				},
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
				ExcludeResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					ResourceNames: []string{"excluded-pod"},
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
						},
					},
				}},
				MatchPolicy: ptr.To(admissionregistrationv1.Exact),
			},
		},
	}

	t.Run("v1beta1", func(t *testing.T) {
		c, kubeClient, kyvernoClient := newMAPTestController(t, mpol, nil, nil)
		require.NoError(t, c.handleMAPGeneration(ctx, mpol))

		generated, err := kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicies().Get(ctx, "mpol-test-scoped-map", metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, generated.Spec.MatchConstraints)
		assert.Equal(t, mpol.Spec.MatchConstraints.NamespaceSelector, generated.Spec.MatchConstraints.NamespaceSelector)
		assert.Equal(t, mpol.Spec.MatchConstraints.ObjectSelector, generated.Spec.MatchConstraints.ObjectSelector)
		assert.Equal(t, []admissionregistrationv1beta1.NamedRuleWithOperations{{
			ResourceNames:      mpol.Spec.MatchConstraints.ResourceRules[0].ResourceNames,
			RuleWithOperations: mpol.Spec.MatchConstraints.ResourceRules[0].RuleWithOperations,
		}}, generated.Spec.MatchConstraints.ResourceRules)
		assert.Equal(t, []admissionregistrationv1beta1.NamedRuleWithOperations{{
			ResourceNames:      mpol.Spec.MatchConstraints.ExcludeResourceRules[0].ResourceNames,
			RuleWithOperations: mpol.Spec.MatchConstraints.ExcludeResourceRules[0].RuleWithOperations,
		}}, generated.Spec.MatchConstraints.ExcludeResourceRules)
		require.NotNil(t, generated.Spec.MatchConstraints.MatchPolicy)
		assert.Equal(t, admissionregistrationv1beta1.Exact, *generated.Spec.MatchConstraints.MatchPolicy)

		updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, "test-scoped-map", metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, updated.Status.Generated)
	})

	t.Run("v1", func(t *testing.T) {
		c, kubeClient, kyvernoClient := newMAPTestController(t, mpol, nil, nil)
		c.mapBetaLister = nil
		c.mapbindingBetaLister = nil
		c.mapV1Lister = admissionregistrationv1listers.NewMutatingAdmissionPolicyLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
		c.mapbindingV1Lister = admissionregistrationv1listers.NewMutatingAdmissionPolicyBindingLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
		require.NoError(t, c.handleMAPGeneration(ctx, mpol))

		generated, err := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(ctx, "mpol-test-scoped-map", metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, generated.Spec.MatchConstraints)
		assert.Equal(t, mpol.Spec.MatchConstraints.NamespaceSelector, generated.Spec.MatchConstraints.NamespaceSelector)
		assert.Equal(t, mpol.Spec.MatchConstraints.ObjectSelector, generated.Spec.MatchConstraints.ObjectSelector)
		assert.Equal(t, mpol.Spec.MatchConstraints.ResourceRules, generated.Spec.MatchConstraints.ResourceRules)
		assert.Equal(t, mpol.Spec.MatchConstraints.ExcludeResourceRules, generated.Spec.MatchConstraints.ExcludeResourceRules)
		require.NotNil(t, generated.Spec.MatchConstraints.MatchPolicy)
		assert.Equal(t, admissionregistrationv1.Exact, *generated.Spec.MatchConstraints.MatchPolicy)

		updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, "test-scoped-map", metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, updated.Status.Generated)
	})

	t.Run("v1alpha1", func(t *testing.T) {
		c, kubeClient, kyvernoClient := newMAPTestController(t, mpol, nil, nil)
		c.mapBetaLister = nil
		c.mapbindingBetaLister = nil
		c.mapAlphaLister = admissionregistrationv1alpha1listers.NewMutatingAdmissionPolicyLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
		c.mapbindingAlphaLister = admissionregistrationv1alpha1listers.NewMutatingAdmissionPolicyBindingLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
		require.NoError(t, c.handleMAPGeneration(ctx, mpol))

		generated, err := kubeClient.AdmissionregistrationV1alpha1().MutatingAdmissionPolicies().Get(ctx, "mpol-test-scoped-map", metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, generated.Spec.MatchConstraints)
		assert.Equal(t, mpol.Spec.MatchConstraints.NamespaceSelector, generated.Spec.MatchConstraints.NamespaceSelector)
		assert.Equal(t, mpol.Spec.MatchConstraints.ObjectSelector, generated.Spec.MatchConstraints.ObjectSelector)
		assert.Equal(t, []admissionregistrationv1alpha1.NamedRuleWithOperations{{
			ResourceNames:      mpol.Spec.MatchConstraints.ResourceRules[0].ResourceNames,
			RuleWithOperations: mpol.Spec.MatchConstraints.ResourceRules[0].RuleWithOperations,
		}}, generated.Spec.MatchConstraints.ResourceRules)
		assert.Equal(t, []admissionregistrationv1alpha1.NamedRuleWithOperations{{
			ResourceNames:      mpol.Spec.MatchConstraints.ExcludeResourceRules[0].ResourceNames,
			RuleWithOperations: mpol.Spec.MatchConstraints.ExcludeResourceRules[0].RuleWithOperations,
		}}, generated.Spec.MatchConstraints.ExcludeResourceRules)
		require.NotNil(t, generated.Spec.MatchConstraints.MatchPolicy)
		assert.Equal(t, admissionregistrationv1alpha1.Exact, *generated.Spec.MatchConstraints.MatchPolicy)

		updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, "test-scoped-map", metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, updated.Status.Generated)
	})
}
