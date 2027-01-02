package admissionpolicygenerator

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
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
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	admissionregistrationv1alpha1listers "k8s.io/client-go/listers/admissionregistration/v1alpha1"
	admissionregistrationv1beta1listers "k8s.io/client-go/listers/admissionregistration/v1beta1"
	clienttesting "k8s.io/client-go/testing"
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
			UID:  types.UID("test-mutate-pods-uid"),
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
			Name:            "mpol-test-mutate-pods",
			UID:             types.UID("existing-map-uid"),
			OwnerReferences: []metav1.OwnerReference{{Name: mpol.Name, UID: mpol.UID}},
		},
	}
	existingBinding := &admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "mpol-test-mutate-pods-binding",
			UID:             types.UID("existing-binding-uid"),
			OwnerReferences: []metav1.OwnerReference{{Name: mpol.Name, UID: mpol.UID}},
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

func newMAPControllerForVersion(
	t *testing.T,
	version admissionpolicy.MutatingAdmissionPolicyVersion,
	mpol *policiesv1beta1.MutatingPolicy,
	kubeClient *kubefake.Clientset,
	cachedObjects ...runtime.Object,
) (*controller, *versionedfake.Clientset) {
	t.Helper()
	kyvernoClient := versionedfake.NewSimpleClientset(mpol)
	celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	c := &controller{
		client:          kubeClient,
		kyvernoClient:   kyvernoClient,
		discoveryClient: dclient.NewEmptyFakeClient().Discovery(),
		eventGen:        event.NewFake(),
		checker:         permissiveAuthChecker{},
		celpolexLister:  policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer),
	}

	switch version {
	case admissionpolicy.MutatingAdmissionPolicyVersionV1:
		mapIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		bindIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, obj := range cachedObjects {
			switch o := obj.(type) {
			case *admissionregistrationv1.MutatingAdmissionPolicy:
				require.NoError(t, mapIdx.Add(o.DeepCopy()))
			case *admissionregistrationv1.MutatingAdmissionPolicyBinding:
				require.NoError(t, bindIdx.Add(o.DeepCopy()))
			}
		}
		c.mapV1Lister = admissionregistrationv1listers.NewMutatingAdmissionPolicyLister(mapIdx)
		c.mapbindingV1Lister = admissionregistrationv1listers.NewMutatingAdmissionPolicyBindingLister(bindIdx)
	case admissionpolicy.MutatingAdmissionPolicyVersionV1beta1:
		mapIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		bindIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, obj := range cachedObjects {
			switch o := obj.(type) {
			case *admissionregistrationv1beta1.MutatingAdmissionPolicy:
				require.NoError(t, mapIdx.Add(o.DeepCopy()))
			case *admissionregistrationv1beta1.MutatingAdmissionPolicyBinding:
				require.NoError(t, bindIdx.Add(o.DeepCopy()))
			}
		}
		c.mapBetaLister = admissionregistrationv1beta1listers.NewMutatingAdmissionPolicyLister(mapIdx)
		c.mapbindingBetaLister = admissionregistrationv1beta1listers.NewMutatingAdmissionPolicyBindingLister(bindIdx)
	case admissionpolicy.MutatingAdmissionPolicyVersionV1alpha1:
		mapIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		bindIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, obj := range cachedObjects {
			switch o := obj.(type) {
			case *admissionregistrationv1alpha1.MutatingAdmissionPolicy:
				require.NoError(t, mapIdx.Add(o.DeepCopy()))
			case *admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding:
				require.NoError(t, bindIdx.Add(o.DeepCopy()))
			}
		}
		c.mapAlphaLister = admissionregistrationv1alpha1listers.NewMutatingAdmissionPolicyLister(mapIdx)
		c.mapbindingAlphaLister = admissionregistrationv1alpha1listers.NewMutatingAdmissionPolicyBindingLister(bindIdx)
	}

	return c, kyvernoClient
}

func makeVersionedMAPObjects(
	version admissionpolicy.MutatingAdmissionPolicyVersion,
	mapName, bindingName string,
	mapUID, bindingUID types.UID,
	mapOwners, bindingOwners []metav1.OwnerReference,
) (runtime.Object, runtime.Object) {
	switch version {
	case admissionpolicy.MutatingAdmissionPolicyVersionV1:
		return &admissionregistrationv1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            mapName,
				UID:             mapUID,
				ResourceVersion: "1",
				OwnerReferences: mapOwners,
				Annotations:     map[string]string{"foreign": "keep"},
			},
		}, &admissionregistrationv1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            bindingName,
				UID:             bindingUID,
				ResourceVersion: "1",
				OwnerReferences: bindingOwners,
				Annotations:     map[string]string{"foreign": "keep"},
			},
		}
	case admissionpolicy.MutatingAdmissionPolicyVersionV1beta1:
		return &admissionregistrationv1beta1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            mapName,
				UID:             mapUID,
				ResourceVersion: "1",
				OwnerReferences: mapOwners,
				Annotations:     map[string]string{"foreign": "keep"},
			},
		}, &admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            bindingName,
				UID:             bindingUID,
				ResourceVersion: "1",
				OwnerReferences: bindingOwners,
				Annotations:     map[string]string{"foreign": "keep"},
			},
		}
	default:
		return &admissionregistrationv1alpha1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            mapName,
				UID:             mapUID,
				ResourceVersion: "1",
				OwnerReferences: mapOwners,
				Annotations:     map[string]string{"foreign": "keep"},
			},
		}, &admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            bindingName,
				UID:             bindingUID,
				ResourceVersion: "1",
				OwnerReferences: bindingOwners,
				Annotations:     map[string]string{"foreign": "keep"},
			},
		}
	}
}

func TestHandleMAPGeneration_ForeignOwnershipAndRecreate(t *testing.T) {
	versions := []admissionpolicy.MutatingAdmissionPolicyVersion{
		admissionpolicy.MutatingAdmissionPolicyVersionV1,
		admissionpolicy.MutatingAdmissionPolicyVersionV1beta1,
		admissionpolicy.MutatingAdmissionPolicyVersionV1alpha1,
	}

	const (
		polName     = "recreated-mpol"
		mapName     = "mpol-recreated-mpol"
		bindingName = "mpol-recreated-mpol-binding"
		uidOld      = types.UID("uid-old-owner")
		uidNew      = types.UID("uid-new-owner")
		mapUID      = types.UID("k8s-map-uid")
		bindingUID  = types.UID("k8s-binding-uid")
	)

	newMPol := func(enabled bool) *policiesv1beta1.MutatingPolicy {
		cfg := mapGenEnabled()
		cfg.MutatingAdmissionPolicy.Enabled = ptr.To(enabled)
		cfg.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{Controllers: []string{}}
		return &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: polName, UID: uidNew},
			Spec: policiesv1beta1.MutatingPolicySpec{
				AutogenConfiguration: cfg,
				MatchConstraints:     podsMatchConstraints(),
			},
			Status: policiesv1beta1.MutatingPolicyStatus{Generated: !enabled},
		}
	}

	for _, version := range versions {
		t.Run(string(version)+"/skips_updating_foreign_MAP_and_deletes_owned_binding", func(t *testing.T) {
			ctx := context.Background()
			mpol := newMPol(true)
			mapObj, bindObj := makeVersionedMAPObjects(
				version, mapName, bindingName, mapUID, bindingUID,
				[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidOld}},
				[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
			)
			kubeClient := kubefake.NewSimpleClientset(mapObj, bindObj)
			c, kyvernoClient := newMAPControllerForVersion(t, version, mpol, kubeClient, mapObj, bindObj)

			require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, version))

			// Owned binding must be deleted with UID precondition; foreign MAP must be untouched.
			assert.Equal(t, map[string]types.UID{"mutatingadmissionpolicybindings": bindingUID}, deletePreconditions(t, kubeClient.Actions()))
			for _, a := range kubeClient.Actions() {
				if a.GetVerb() == "update" {
					t.Fatalf("unexpected update on foreign resource: %+v", a)
				}
			}
			updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, polName, metav1.GetOptions{})
			require.NoError(t, err)
			assert.False(t, updated.Status.Generated)
			assert.Contains(t, updated.Status.GetConditionStatus().Message, "is not owned by this policy")
		})

		t.Run(string(version)+"/skips_updating_foreign_binding_and_deletes_owned_MAP", func(t *testing.T) {
			ctx := context.Background()
			mpol := newMPol(true)
			mapObj, bindObj := makeVersionedMAPObjects(
				version, mapName, bindingName, mapUID, bindingUID,
				[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
				nil,
			)
			kubeClient := kubefake.NewSimpleClientset(mapObj, bindObj)
			c, kyvernoClient := newMAPControllerForVersion(t, version, mpol, kubeClient, mapObj, bindObj)

			require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, version))

			assert.Equal(t, map[string]types.UID{"mutatingadmissionpolicies": mapUID}, deletePreconditions(t, kubeClient.Actions()))
			updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, polName, metav1.GetOptions{})
			require.NoError(t, err)
			assert.False(t, updated.Status.Generated)
			assert.Contains(t, updated.Status.GetConditionStatus().Message, "is not owned by this policy")
		})

		t.Run(string(version)+"/shouldDelete_keeps_foreign_resources_from_previous_policy_UID", func(t *testing.T) {
			ctx := context.Background()
			mpol := newMPol(false)
			mapObj, bindObj := makeVersionedMAPObjects(
				version, mapName, bindingName, mapUID, bindingUID,
				[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidOld}},
				[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidOld}},
			)
			kubeClient := kubefake.NewSimpleClientset(mapObj, bindObj)
			c, kyvernoClient := newMAPControllerForVersion(t, version, mpol, kubeClient, mapObj, bindObj)

			require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, version))

			assert.Empty(t, deletePreconditions(t, kubeClient.Actions()))
			for _, a := range kubeClient.Actions() {
				if a.GetVerb() == "delete" {
					t.Fatalf("unexpected delete on foreign resource: %+v", a)
				}
			}
			updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, polName, metav1.GetOptions{})
			require.NoError(t, err)
			assert.False(t, updated.Status.Generated)
		})

		t.Run(string(version)+"/shouldDelete_deletes_owned_resources_with_UID_precondition", func(t *testing.T) {
			ctx := context.Background()
			mpol := newMPol(false)
			mapObj, bindObj := makeVersionedMAPObjects(
				version, mapName, bindingName, mapUID, bindingUID,
				[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
				[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
			)
			kubeClient := kubefake.NewSimpleClientset(mapObj, bindObj)
			c, _ := newMAPControllerForVersion(t, version, mpol, kubeClient, mapObj, bindObj)

			require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, version))

			assert.Equal(t, map[string]types.UID{
				"mutatingadmissionpolicies":       mapUID,
				"mutatingadmissionpolicybindings": bindingUID,
			}, deletePreconditions(t, kubeClient.Actions()))
		})

		t.Run(string(version)+"/shouldDelete_preserves_live_resources_when_owner_removed_despite_stale_cache", func(t *testing.T) {
			ctx := context.Background()
			mpol := newMPol(false)
			cachedMAP, cachedBind := makeVersionedMAPObjects(
				version, mapName, bindingName, mapUID, bindingUID,
				[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
				[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
			)
			liveMAP, liveBind := makeVersionedMAPObjects(
				version, mapName, bindingName, mapUID, bindingUID,
				nil,
				nil,
			)
			kubeClient := kubefake.NewSimpleClientset(liveMAP, liveBind)
			c, _ := newMAPControllerForVersion(t, version, mpol, kubeClient, cachedMAP, cachedBind)

			require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, version))

			for _, a := range kubeClient.Actions() {
				if a.GetVerb() == "delete" {
					t.Fatalf("unexpected delete on live resource without matching ownerReference: %+v", a)
				}
			}
		})

		t.Run(string(version)+"/shouldDelete_returns_conflict_and_retries_against_fresh_live_ownership", func(t *testing.T) {
			cases := []struct {
				name           string
				conflictTarget string
				dropMapOwner   bool
				dropBindOwner  bool
			}{
				{
					name:           "map_delete_conflict",
					conflictTarget: "mutatingadmissionpolicies",
					dropMapOwner:   true,
				},
				{
					name:           "binding_delete_conflict",
					conflictTarget: "mutatingadmissionpolicybindings",
					dropBindOwner:  true,
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ctx := context.Background()
					mpol := newMPol(false)
					mapObj, bindObj := makeVersionedMAPObjects(
						version, mapName, bindingName, mapUID, bindingUID,
						[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
						[]metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
					)
					kubeClient := kubefake.NewSimpleClientset(mapObj, bindObj)
					c, _ := newMAPControllerForVersion(t, version, mpol, kubeClient, mapObj, bindObj)

					var injectConflict atomic.Bool
					injectConflict.Store(true)
					var sawRVPrecondition atomic.Bool
					kubeClient.PrependReactor("delete", tc.conflictTarget, func(action clienttesting.Action) (bool, runtime.Object, error) {
						delAction, ok := action.(clienttesting.DeleteAction)
						if ok && delAction.GetDeleteOptions().Preconditions != nil &&
							delAction.GetDeleteOptions().Preconditions.ResourceVersion != nil &&
							*delAction.GetDeleteOptions().Preconditions.ResourceVersion == "1" {
							sawRVPrecondition.Store(true)
						}
						if injectConflict.Swap(false) {
							return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: tc.conflictTarget}, delAction.GetName(), errors.New("resourceVersion mismatch"))
						}
						return false, nil, nil
					})

					err := c.handleMAPGenerationWithVersion(ctx, mpol, version)
					require.Error(t, err)
					assert.True(t, apierrors.IsConflict(err))
					assert.True(t, sawRVPrecondition.Load(), "expected delete preconditions to include ResourceVersion")

					// Simulate the conflicting update having reassigned live ownership before retry.
					var mapOwners, bindOwners []metav1.OwnerReference
					if !tc.dropMapOwner {
						mapOwners = []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}}
					}
					if !tc.dropBindOwner {
						bindOwners = []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}}
					}
					updatedMAP, updatedBind := makeVersionedMAPObjects(version, mapName, bindingName, mapUID, bindingUID, mapOwners, bindOwners)
					updateLiveVersioned(t, ctx, kubeClient, version, tc.dropMapOwner, updatedMAP, updatedBind)

					require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, version))
					assertLiveVersionedExists(t, ctx, kubeClient, version, tc.dropMapOwner, mapName, bindingName)
				})
			}
		})
	}
}

func updateLiveVersioned(
	t *testing.T,
	ctx context.Context,
	kubeClient *kubefake.Clientset,
	version admissionpolicy.MutatingAdmissionPolicyVersion,
	isMap bool,
	mapObj, bindObj runtime.Object,
) {
	t.Helper()
	var err error
	switch version {
	case admissionpolicy.MutatingAdmissionPolicyVersionV1:
		if isMap {
			_, err = kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicies().Update(ctx, mapObj.(*admissionregistrationv1.MutatingAdmissionPolicy), metav1.UpdateOptions{})
		} else {
			_, err = kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicyBindings().Update(ctx, bindObj.(*admissionregistrationv1.MutatingAdmissionPolicyBinding), metav1.UpdateOptions{})
		}
	case admissionpolicy.MutatingAdmissionPolicyVersionV1beta1:
		if isMap {
			_, err = kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicies().Update(ctx, mapObj.(*admissionregistrationv1beta1.MutatingAdmissionPolicy), metav1.UpdateOptions{})
		} else {
			_, err = kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicyBindings().Update(ctx, bindObj.(*admissionregistrationv1beta1.MutatingAdmissionPolicyBinding), metav1.UpdateOptions{})
		}
	default:
		if isMap {
			_, err = kubeClient.AdmissionregistrationV1alpha1().MutatingAdmissionPolicies().Update(ctx, mapObj.(*admissionregistrationv1alpha1.MutatingAdmissionPolicy), metav1.UpdateOptions{})
		} else {
			_, err = kubeClient.AdmissionregistrationV1alpha1().MutatingAdmissionPolicyBindings().Update(ctx, bindObj.(*admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding), metav1.UpdateOptions{})
		}
	}
	require.NoError(t, err)
}

func assertLiveVersionedExists(
	t *testing.T,
	ctx context.Context,
	kubeClient *kubefake.Clientset,
	version admissionpolicy.MutatingAdmissionPolicyVersion,
	isMap bool,
	mapName, bindingName string,
) {
	t.Helper()
	var err error
	switch version {
	case admissionpolicy.MutatingAdmissionPolicyVersionV1:
		if isMap {
			_, err = kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(ctx, mapName, metav1.GetOptions{})
		} else {
			_, err = kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicyBindings().Get(ctx, bindingName, metav1.GetOptions{})
		}
	case admissionpolicy.MutatingAdmissionPolicyVersionV1beta1:
		if isMap {
			_, err = kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicies().Get(ctx, mapName, metav1.GetOptions{})
		} else {
			_, err = kubeClient.AdmissionregistrationV1beta1().MutatingAdmissionPolicyBindings().Get(ctx, bindingName, metav1.GetOptions{})
		}
	default:
		if isMap {
			_, err = kubeClient.AdmissionregistrationV1alpha1().MutatingAdmissionPolicies().Get(ctx, mapName, metav1.GetOptions{})
		} else {
			_, err = kubeClient.AdmissionregistrationV1alpha1().MutatingAdmissionPolicyBindings().Get(ctx, bindingName, metav1.GetOptions{})
		}
	}
	assert.NoError(t, err, "re-owned live resource must be preserved on retry")
}

func TestHandleMAPGeneration_StaleCacheAndAlreadyExistsCollisions(t *testing.T) {
	const (
		polName     = "collision-mpol"
		mapName     = "mpol-collision-mpol"
		bindingName = "mpol-collision-mpol-binding"
		uidOld      = types.UID("uid-old")
		uidNew      = types.UID("uid-new")
		liveMapUID  = types.UID("live-map-uid")
	)

	newMPol := func() *policiesv1beta1.MutatingPolicy {
		cfg := mapGenEnabled()
		cfg.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{Controllers: []string{}}
		return &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: polName, UID: uidNew},
			Spec: policiesv1beta1.MutatingPolicySpec{
				AutogenConfiguration: cfg,
				MatchConstraints:     podsMatchConstraints(),
			},
		}
	}

	t.Run("stale cache claims owned while live server has foreign MAP", func(t *testing.T) {
		ctx := context.Background()
		mpol := newMPol()
		cachedOwnedMAP := &admissionregistrationv1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            mapName,
				UID:             "stale-map-uid",
				OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
			},
		}
		liveForeignMAP := &admissionregistrationv1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            mapName,
				UID:             liveMapUID,
				OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidOld}},
			},
		}
		liveOwnedBinding := &admissionregistrationv1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            bindingName,
				UID:             "live-bind-uid",
				OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
			},
		}
		kubeClient := kubefake.NewSimpleClientset(liveForeignMAP, liveOwnedBinding)
		c, kyvernoClient := newMAPControllerForVersion(t, admissionpolicy.MutatingAdmissionPolicyVersionV1, mpol, kubeClient, cachedOwnedMAP, liveOwnedBinding)

		err := c.handleMAPGenerationWithVersion(ctx, mpol, admissionpolicy.MutatingAdmissionPolicyVersionV1)
		require.Error(t, err)
		assert.ErrorIs(t, err, errForeignMAPOwnership)

		gotMap, getErr := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(ctx, mapName, metav1.GetOptions{})
		require.NoError(t, getErr)
		assert.Equal(t, []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidOld}}, gotMap.OwnerReferences)

		_, bindErr := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicyBindings().Get(ctx, bindingName, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(bindErr), "owned binding should be torn down with UID precondition")
		assert.Equal(t, map[string]types.UID{"mutatingadmissionpolicybindings": "live-bind-uid"}, deletePreconditions(t, kubeClient.Actions()))

		updated, statusErr := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, polName, metav1.GetOptions{})
		require.NoError(t, statusErr)
		assert.False(t, updated.Status.Generated)
	})

	t.Run("Create AlreadyExists on foreign binding tears down newly created owned MAP", func(t *testing.T) {
		ctx := context.Background()
		mpol := newMPol()
		// Cache is empty; live server already has foreign binding and assigns UID when MAP is created.
		foreignBinding := &admissionregistrationv1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            bindingName,
				UID:             "foreign-bind-uid",
				OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidOld}},
			},
		}
		kubeClient := kubefake.NewSimpleClientset(foreignBinding)
		kubeClient.PrependReactor("create", "mutatingadmissionpolicies", func(action clienttesting.Action) (bool, runtime.Object, error) {
			obj := action.(clienttesting.CreateAction).GetObject().(*admissionregistrationv1.MutatingAdmissionPolicy).DeepCopy()
			obj.UID = liveMapUID
			require.NoError(t, kubeClient.Tracker().Add(obj))
			return true, obj, nil
		})
		// Empty cache forces Create path on both MAP and MAPBinding; foreignBinding already exists in tracker.
		c, kyvernoClient := newMAPControllerForVersion(t, admissionpolicy.MutatingAdmissionPolicyVersionV1, mpol, kubeClient)

		err := c.handleMAPGenerationWithVersion(ctx, mpol, admissionpolicy.MutatingAdmissionPolicyVersionV1)
		require.Error(t, err)
		assert.ErrorIs(t, err, errForeignMAPOwnership)

		_, mapErr := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(ctx, mapName, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(mapErr), "newly created owned MAP must be torn down when binding belongs to another owner")
		assert.Equal(t, map[string]types.UID{"mutatingadmissionpolicies": liveMapUID}, deletePreconditions(t, kubeClient.Actions()))

		gotBinding, bindErr := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicyBindings().Get(ctx, bindingName, metav1.GetOptions{})
		require.NoError(t, bindErr)
		assert.Equal(t, []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidOld}}, gotBinding.OwnerReferences)

		updated, statusErr := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, polName, metav1.GetOptions{})
		require.NoError(t, statusErr)
		assert.False(t, updated.Status.Generated)
	})

	t.Run("Create AlreadyExists updates cleanly when existing resources share policy UID", func(t *testing.T) {
		ctx := context.Background()
		mpol := newMPol()
		existingOwnedMAP := &admissionregistrationv1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            mapName,
				UID:             liveMapUID,
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
			},
		}
		existingOwnedBinding := &admissionregistrationv1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            bindingName,
				UID:             "live-bind-uid",
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
			},
		}
		kubeClient := kubefake.NewSimpleClientset(existingOwnedMAP, existingOwnedBinding)
		// Empty cache forces Create -> AlreadyExists -> live ownership check -> Update.
		c, kyvernoClient := newMAPControllerForVersion(t, admissionpolicy.MutatingAdmissionPolicyVersionV1, mpol, kubeClient)

		require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, admissionpolicy.MutatingAdmissionPolicyVersionV1))

		gotMap, err := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(ctx, mapName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotNil(t, gotMap.Spec.MatchConstraints)

		updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, polName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, updated.Status.Generated)
	})
}

func TestHandleMAPGeneration_OwnershipFailureAndRecoveryPaths(t *testing.T) {
	const (
		polName     = "recovery-mpol"
		mapName     = "mpol-recovery-mpol"
		bindingName = "mpol-recovery-mpol-binding"
		uidOld      = types.UID("uid-old")
		uidNew      = types.UID("uid-new")
		bindUID     = types.UID("owned-bind-uid")
	)

	newMPol := func() *policiesv1beta1.MutatingPolicy {
		cfg := mapGenEnabled()
		cfg.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{Controllers: []string{}}
		return &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: polName, UID: uidNew},
			Spec: policiesv1beta1.MutatingPolicySpec{
				AutogenConfiguration: cfg,
				MatchConstraints:     podsMatchConstraints(),
			},
			Status: policiesv1beta1.MutatingPolicyStatus{Generated: true},
		}
	}

	teardownCases := []struct {
		name              string
		failStatusUpdate  bool
		failSiblingDelete bool
	}{
		{
			name:             "status update conflict preserves generated=true and skips deletes",
			failStatusUpdate: true,
		},
		{
			name:              "owned sibling delete failure returns error and retry completes cleanup",
			failSiblingDelete: true,
		},
	}

	for _, tc := range teardownCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mpol := newMPol()
			foreignMAP := &admissionregistrationv1.MutatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            mapName,
					UID:             "foreign-map-uid",
					ResourceVersion: "1",
					OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidOld}},
				},
			}
			ownedBinding := &admissionregistrationv1.MutatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:            bindingName,
					UID:             bindUID,
					ResourceVersion: "7",
					OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
				},
			}
			kubeClient := kubefake.NewSimpleClientset(foreignMAP, ownedBinding)
			c, kyvernoClient := newMAPControllerForVersion(t, admissionpolicy.MutatingAdmissionPolicyVersionV1, mpol, kubeClient, foreignMAP, ownedBinding)

			if tc.failStatusUpdate {
				conflictErr := apierrors.NewConflict(schema.GroupResource{Group: "policies.kyverno.io", Resource: "mutatingpolicies"}, polName, errors.New("conflict"))
				kyvernoClient.PrependReactor("update", "mutatingpolicies", func(action clienttesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() == "status" {
						return true, nil, conflictErr
					}
					return false, nil, nil
				})
				err := c.handleMAPGenerationWithVersion(ctx, mpol, admissionpolicy.MutatingAdmissionPolicyVersionV1)
				require.Error(t, err)
				assert.True(t, apierrors.IsConflict(err))
				assert.Empty(t, deletePreconditions(t, kubeClient.Actions()))
				gotMPol, getErr := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, polName, metav1.GetOptions{})
				require.NoError(t, getErr)
				assert.True(t, gotMPol.Status.Generated)
				return
			}

			var failOnce atomic.Bool
			failOnce.Store(true)
			kubeClient.PrependReactor("delete", "mutatingadmissionpolicybindings", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if failOnce.Swap(false) {
					return true, nil, errors.New("transient delete error")
				}
				return false, nil, nil
			})

			err := c.handleMAPGenerationWithVersion(ctx, mpol, admissionpolicy.MutatingAdmissionPolicyVersionV1)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "transient delete error")

			// Retry succeeds and deletes only the owned binding with UID + ResourceVersion preconditions.
			require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, admissionpolicy.MutatingAdmissionPolicyVersionV1))
			_, bindErr := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicyBindings().Get(ctx, bindingName, metav1.GetOptions{})
			assert.True(t, apierrors.IsNotFound(bindErr))
			gotMap, mapErr := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(ctx, mapName, metav1.GetOptions{})
			require.NoError(t, mapErr)
			assert.Equal(t, types.UID("foreign-map-uid"), gotMap.UID)

			var sawRV bool
			for _, a := range kubeClient.Actions() {
				if da, ok := a.(clienttesting.DeleteActionImpl); ok && da.GetResource().Resource == "mutatingadmissionpolicybindings" {
					opts := da.GetDeleteOptions()
					if opts.Preconditions != nil && opts.Preconditions.ResourceVersion != nil && *opts.Preconditions.ResourceVersion == "7" {
						sawRV = true
					}
				}
			}
			assert.True(t, sawRV, "expected ResourceVersion precondition on deleteLiveIfOwned")
		})
	}

	t.Run("cached ownerless collision schedules retry and deleting collision recovers even with stale cache", func(t *testing.T) {
		ctx := context.Background()
		mpol := newMPol()
		mpol.Status.Generated = false
		foreignMAP := &admissionregistrationv1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            mapName,
				UID:             "user-map-uid",
				ResourceVersion: "1",
			},
		}
		kubeClient := kubefake.NewSimpleClientset(foreignMAP)
		c, kyvernoClient := newMAPControllerForVersion(t, admissionpolicy.MutatingAdmissionPolicyVersionV1, mpol, kubeClient, foreignMAP)
		queue := &delayRecorder{delays: map[any]time.Duration{}, allCalls: map[any][]time.Duration{}}
		c.queue = queue

		require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, admissionpolicy.MutatingAdmissionPolicyVersionV1))
		assert.Equal(t, 10*time.Second, queue.delays["MutatingPolicy/"+polName])

		// Remove the foreign MAP from live apiserver while the informer cache still holds it.
		require.NoError(t, kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicies().Delete(ctx, mapName, metav1.DeleteOptions{}))

		require.NoError(t, c.handleMAPGenerationWithVersion(ctx, mpol, admissionpolicy.MutatingAdmissionPolicyVersionV1))
		gotMap, err := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(ctx, mapName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, isOwnedBy(gotMap, uidNew))
		gotMPol, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, polName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, gotMPol.Status.Generated)
	})

	t.Run("reconcile retries cleanup when delete fails after status.generated becomes false", func(t *testing.T) {
		ctx := context.Background()
		mpol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: polName, UID: uidNew},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints: podsMatchConstraints(),
			},
			Status: policiesv1beta1.MutatingPolicyStatus{Generated: true},
		}
		ownedMAP := &admissionregistrationv1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            mapName,
				UID:             "owned-map-uid",
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
			},
		}
		ownedBinding := &admissionregistrationv1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            bindingName,
				UID:             bindUID,
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Kind: "MutatingPolicy", Name: polName, UID: uidNew}},
			},
		}
		kubeClient := kubefake.NewSimpleClientset(ownedMAP, ownedBinding)
		c, kyvernoClient := newMAPControllerForVersion(t, admissionpolicy.MutatingAdmissionPolicyVersionV1, mpol, kubeClient, ownedMAP, ownedBinding)
		mpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, mpolIndexer.Add(mpol.DeepCopy()))
		c.mpolLister = policiesv1beta1listers.NewMutatingPolicyLister(mpolIndexer)

		var failBindDelete atomic.Bool
		failBindDelete.Store(true)
		kubeClient.PrependReactor("delete", "mutatingadmissionpolicybindings", func(action clienttesting.Action) (bool, runtime.Object, error) {
			if failBindDelete.Swap(false) {
				return true, nil, errors.New("transient binding delete error")
			}
			return false, nil, nil
		})

		// First reconcile clears status.generated=false, deletes MAP, and fails on binding delete.
		err := c.reconcile(ctx, logr.Discard(), "MutatingPolicy/"+polName, "", polName)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "transient binding delete error")

		updated, statusErr := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, polName, metav1.GetOptions{})
		require.NoError(t, statusErr)
		assert.False(t, updated.Status.Generated)

		// Update the cached policy to reflect status.generated=false and remove the deleted MAP from the informer cache.
		require.NoError(t, mpolIndexer.Update(updated.DeepCopy()))
		rebuilt, _ := newMAPControllerForVersion(t, admissionpolicy.MutatingAdmissionPolicyVersionV1, updated.DeepCopy(), kubeClient, ownedBinding.DeepCopy())
		c.mapV1Lister = rebuilt.mapV1Lister
		c.mapbindingV1Lister = rebuilt.mapbindingV1Lister

		// Retry reconcile must still finish deleting the stranded binding even though status.generated is false and the MAP cache is empty.
		require.NoError(t, c.reconcile(ctx, logr.Discard(), "MutatingPolicy/"+polName, "", polName))
		_, bindErr := kubeClient.AdmissionregistrationV1().MutatingAdmissionPolicyBindings().Get(ctx, bindingName, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(bindErr))
	})
}
