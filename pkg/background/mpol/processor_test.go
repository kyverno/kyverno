package mpol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	mpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/toggle"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
)

var (
	kyvernoClient = versioned.Clientset{}
	client        = dclient.NewEmptyFakeClient()
	eng           = mpolengine.NewEngine(nil, nil, nil, nil, nil)
	mapper        = meta.NewDefaultRESTMapper([]schema.GroupVersion{{
		Group:   "kyverno.io",
		Version: "v1",
	}})
	statusControl = common.NewStatusControl(&kyvernoClient, nil)
	reportsConfig = reportutils.NewReportingConfig([]string{})
)

type fakeStatusControl struct {
	failedCalled  bool
	failedMsg     string
	successCalled bool
}

func (f *fakeStatusControl) Failed(name, msg string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	f.failedCalled = true
	f.failedMsg = msg
	return &kyvernov2.UpdateRequest{}, nil
}
func (f *fakeStatusControl) Success(name string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	f.successCalled = true
	return &kyvernov2.UpdateRequest{}, nil
}
func (f *fakeStatusControl) Skip(name string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	f.successCalled = true
	return &kyvernov2.UpdateRequest{}, nil
}

type fakeEngine struct {
	mock.Mock
}

func (f *fakeEngine) Evaluate(ctx context.Context, adm admission.Attributes, amdv1 admissionv1.AdmissionRequest, filter mpolengine.Predicate) (mpolengine.EngineResponse, error) {
	args := f.Called()
	return args.Get(0).(mpolengine.EngineResponse), args.Error(1)
}

func (f *fakeEngine) GetCompiledPolicy(policyName string) (mpolengine.Policy, error) {
	return mpolengine.Policy{CompiledPolicy: &mpolcompiler.Policy{}}, nil
}

func (f *fakeEngine) GetCompiledPolicies(names ...string) map[string]mpolengine.Policy {
	return map[string]mpolengine.Policy{}
}

func (f *fakeEngine) Handle(ctx context.Context, engine engine.EngineRequest, filter mpolengine.Predicate) (mpolengine.EngineResponse, error) {
	args := f.Called()
	return args.Get(0).(mpolengine.EngineResponse), args.Error(1)
}

func (f *fakeEngine) MatchedMutateExistingPolicies(ctx context.Context, engine engine.EngineRequest) []string {
	args := f.Called()
	return args.Get(0).([]string)
}

func TestProcess_NoPolicyFound(t *testing.T) {
	kyvernoClient := fake.NewSimpleClientset()
	_ = reportutils.NewReportingConfig([]string{})

	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		kyvernoClient,
		&fakeEngine{},
		meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "kyverno.io", Version: "v1"}}),
		&libs.FakeContextProvider{},
		&fakeStatusControl{},
		event.NewFake(),
		nil)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ur1",
			Namespace: "default",
		},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "not-exist",
		},
	}

	err := p.Process(ur)

	assert.NoError(t, err)
}

func TestProcess_EngineEvaluateError(t *testing.T) {
	kyvernoClient := fake.NewSimpleClientset(
		&policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "mypol",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
							Rule: admissionregistrationv1alpha1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"ConfigMap"},
							},
						},
					}},
				},
			},
		},
	)

	engine := &fakeEngine{}
	engine.On("Evaluate").Return(mpolengine.EngineResponse{}, errors.New("eval failed"))
	_ = reportutils.NewReportingConfig([]string{})

	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		kyvernoClient,
		engine,
		meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}}),
		&libs.FakeContextProvider{},
		&fakeStatusControl{},
		event.NewFake(),
		nil,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur2", Namespace: "default"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "mypol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{},
			},
		},
	}

	err := p.Process(ur)

	assert.NoError(t, err)
}

func TestProcess_RuleErrorStatusMarksURFailed(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	cm.SetNamespace("default")
	cm.SetName("target-cm")
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}
	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, cm)
	assert.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	policy := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bgpol"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
						Rule: admissionregistrationv1alpha1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps"},
						},
					},
				}},
			},
		},
	}
	kyvernoClient := fake.NewSimpleClientset(policy)

	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	eng := &fakeEngine{}
	eng.On("Evaluate").Return(mpolengine.EngineResponse{
		Policies: []mpolengine.MutatingPolicyResponse{{
			Policy: policy,
			Rules: []engineapi.RuleResponse{
				*engineapi.RuleError("evaluation", engineapi.Mutation, "failed to evaluate policy", errors.New("cel boom"), nil),
			},
		}},
	}, nil)

	sc := &fakeStatusControl{}
	p := NewProcessor(
		fakeClient,
		kyvernoClient,
		eng,
		restMapper,
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-rule-error", Namespace: "default"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "bgpol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{},
			},
		},
	}

	assert.NoError(t, p.Process(ur))
	assert.True(t, sc.failedCalled, "UR should be marked Failed when rule status is Error")
	assert.False(t, sc.successCalled, "UR should not be marked Completed when rule status is Error")
}

func TestProcess_FilteredTargetSkipsEngine(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	cm.SetNamespace("tenant-a")
	cm.SetName("target-cm")
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}
	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, cm)
	assert.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

	kyvernoClient := fake.NewSimpleClientset(
		&policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "bgpol"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
							Rule: admissionregistrationv1alpha1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					}},
				},
			},
		},
	)

	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	cfg := config.NewDefaultConfiguration(false)
	cfg.Load(&corev1.ConfigMap{
		Data: map[string]string{
			"resourceFilters": "[ConfigMap,tenant-a,*]",
		},
	})
	eng := &fakeEngine{}
	sc := &fakeStatusControl{}
	p := NewProcessor(
		fakeClient,
		kyvernoClient,
		eng,
		restMapper,
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		cfg,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-filtered-target", Namespace: "default"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "bgpol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{},
			},
		},
	}

	assert.NoError(t, p.Process(ur))
	eng.AssertNotCalled(t, "Evaluate")
	assert.True(t, sc.successCalled)
	assert.False(t, sc.failedCalled)
}

func TestProcess_PolicyOwnedByAnotherControllerCompletes(t *testing.T) {
	kyvernoClient := fake.NewSimpleClientset(
		&policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "authz-pol"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: "Envoy"},
			},
		},
	)
	eng := &fakeEngine{}
	sc := &fakeStatusControl{}
	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		kyvernoClient,
		eng,
		meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}}),
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-authz", Namespace: "default"},
		Spec:       kyvernov2.UpdateRequestSpec{Policy: "authz-pol"},
	}

	assert.NoError(t, p.Process(ur))
	eng.AssertNotCalled(t, "Evaluate")
	assert.True(t, sc.successCalled)
	assert.False(t, sc.failedCalled)
}

func TestProcess_NilAdmissionRequest_DoesNotPanic(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	cm.SetNamespace("default")
	cm.SetName("target-cm")
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}
	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, cm)
	assert.NoError(t, err)
	// Wire up the discovery client (pre-registers configmaps) so ListResource can resolve the GVR.
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

	kyvernoClient := fake.NewSimpleClientset(
		&policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "bgpol"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
							Rule: admissionregistrationv1alpha1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					}},
				},
			},
		},
	)

	// Register the ConfigMap GVK in the REST mapper so collectGVK can resolve it.
	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	eng := &fakeEngine{}
	eng.On("Evaluate").Return(mpolengine.EngineResponse{}, nil)

	p := NewProcessor(
		fakeClient,
		kyvernoClient,
		eng,
		restMapper,
		&libs.FakeContextProvider{},
		&fakeStatusControl{},
		event.NewFake(),
		nil,
	)

	// UR has no AdmissionRequest — this is the background-scan case.
	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-bg", Namespace: "default"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "bgpol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					AdmissionRequest: nil, // explicitly nil — background scan
				},
			},
		},
	}

	// Must not panic with nil admission request.
	assert.NotPanics(t, func() {
		_ = p.Process(ur)
	})
}

func TestCollectGVK_NoNamespaceSelector(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	m := admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"ConfigMap"},
				},
			},
		}},
	}

	result, err := collectGVK(dclient.NewEmptyFakeClient(), mapper, m, "")

	assert.NoError(t, err)
	assert.Contains(t, result, "*")
	assert.Equal(t, 1, len(result["*"]))
}

func TestCollectGVK_PreservesSubresourceRoute(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)

	constraints := admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods/resize"},
				},
			},
		}},
	}

	result, err := collectGVK(dclient.NewEmptyFakeClient(), mapper, constraints, "")

	assert.NoError(t, err)
	assert.Len(t, result["*"], 1)
	for item := range result["*"] {
		assert.Equal(t, schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}, item.parentResource)
		assert.Equal(t, "resize", item.subresource)
	}
}

// TestCollectGVK_RejectsTraversalSubresource covers GHSA-4pqm-wqq6-h9q2: a
// NamespacedMutatingPolicy author controls targetMatchConstraints'
// resources[], and the subresource remainder used to go straight into
// UpdateResource unvalidated. The entry must be dropped with a surfaced
// error instead of silently reaching the dclient chokepoint.
func TestCollectGVK_RejectsTraversalSubresource(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)

	constraints := admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods/../../../namespaces/kube-system/pods/victim"},
				},
			},
		}},
	}

	result, err := collectGVK(dclient.NewEmptyFakeClient(), mapper, constraints, "")

	assert.Error(t, err)
	assert.Empty(t, result["*"], "a traversing resources[] entry must not resolve to a target route")
}

func TestResolveTargetRoute_Subresource(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	p := &processor{mapper: mapper}
	pod := unstructured.Unstructured{}
	pod.SetAPIVersion("v1")
	pod.SetKind("Pod")
	constraints := admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods/resize"},
				},
			},
		}},
	}

	resource, subresource, scope, err := p.resolveTargetRoute(pod, constraints)

	assert.NoError(t, err)
	assert.Equal(t, meta.RESTScopeNameNamespace, scope)
	assert.Equal(t, schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}, resource)
	assert.Equal(t, "resize", subresource)
}

// TestResolveTargetRoute_RejectsTraversalSubresource covers GHSA-4pqm-wqq6-h9q2
// at the self-mutation route: a traversing resources[] entry must fail
// loudly instead of handing an unvalidated subresource to UpdateResource.
func TestResolveTargetRoute_RejectsTraversalSubresource(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	p := &processor{mapper: mapper}
	pod := unstructured.Unstructured{}
	pod.SetAPIVersion("v1")
	pod.SetKind("Pod")
	constraints := admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods/../../../namespaces/kube-system/pods/victim"},
				},
			},
		}},
	}

	_, _, _, err := p.resolveTargetRoute(pod, constraints)

	assert.Error(t, err)
}

// TestGetPolicy_NamespacedMutatingPolicy verifies that GetPolicy resolves a
// "namespace/name" UR policy key to a NamespacedMutatingPolicy without hitting
// the cluster-scoped MutatingPolicy API (which rejects "/" in resource names).
func TestGetPolicy_NamespacedMutatingPolicy(t *testing.T) {
	nmpol := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-nmpol",
			Namespace: "my-ns",
		},
	}
	kyvernoClient := fake.NewSimpleClientset(nmpol)
	sc := &fakeStatusControl{}

	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		kyvernoClient,
		&fakeEngine{},
		meta.NewDefaultRESTMapper(nil),
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-nmpol", Namespace: "kyverno"},
		Spec:       kyvernov2.UpdateRequestSpec{Policy: "my-ns/my-nmpol"},
	}

	result, err := p.GetPolicy(ur)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "my-nmpol", result.GetName())
	assert.Equal(t, "my-ns", result.GetNamespace())
	// Status control must NOT have been called (no failure).
	assert.False(t, sc.failedCalled)
}

// TestProcess_EmptyPolicyKey verifies that Process fails the UR and returns no error
// when the policy key is empty, rather than silently evaluating with an empty name.
func TestProcess_EmptyPolicyKey(t *testing.T) {
	sc := &fakeStatusControl{}
	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		fake.NewSimpleClientset(),
		&fakeEngine{},
		meta.NewDefaultRESTMapper(nil),
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-empty", Namespace: "kyverno"},
		Spec:       kyvernov2.UpdateRequestSpec{Policy: ""},
	}

	err := p.Process(ur)
	assert.NoError(t, err)
	assert.True(t, sc.failedCalled, "expected UR to be marked failed for empty policy key")
}

// TestGetPolicy_BareNameFallback_NamespacedMutatingPolicy verifies that GetPolicy resolves a
// NamespacedMutatingPolicy when the UR key is a bare name (no namespace/name format).
// Admission-webhook URs store only the bare name because reconciler.MatchesMutateExisting
// returns policy.GetName() instead of namespace/name. The fallback uses AdmissionRequest.Namespace
// to locate the NamespacedMutatingPolicy (valid because NamespacedMutatingPolicies only match
// resources in their own namespace, so the admission namespace equals the policy namespace).
func TestGetPolicy_BareNameFallback_NamespacedMutatingPolicy(t *testing.T) {
	nmpol := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mypol",
			Namespace: "test-ns",
		},
	}
	kyvernoClient := fake.NewSimpleClientset(nmpol)
	sc := &fakeStatusControl{}

	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		kyvernoClient,
		&fakeEngine{},
		meta.NewDefaultRESTMapper(nil),
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)

	// UR uses bare name (as created by webhook handler), with AdmissionRequest carrying the namespace.
	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-bare", Namespace: "kyverno"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "mypol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Namespace: "test-ns",
					},
				},
			},
		},
	}

	result, err := p.GetPolicy(ur)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "mypol", result.GetName())
	assert.Equal(t, "test-ns", result.GetNamespace())
	assert.False(t, sc.failedCalled, "UR should not be marked failed when policy is found via fallback")
}

func TestGetTargetsFromExpression_DeleteUsesOldObject(t *testing.T) {
	oldLibCtx := libs.LibraryContext
	libCtx := libs.NewFakeContextProvider()
	libs.LibraryContext = libCtx
	defer func() {
		libs.LibraryContext = oldLibCtx
	}()

	target := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "trigger-cm",
			"namespace": "default",
		},
	}}
	assert.NoError(t, libCtx.AddResource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}, target))

	eng := &fakeEngine{}
	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		fake.NewSimpleClientset(),
		eng,
		meta.NewDefaultRESTMapper(nil),
		&libs.FakeContextProvider{},
		&fakeStatusControl{},
		event.NewFake(),
		nil,
	)

	trigger := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "trigger-cm",
			"namespace": "default",
		},
	}
	raw, err := json.Marshal(trigger)
	assert.NoError(t, err)

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "mypol"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				Expression: "resource.Get(object.apiVersion, object.kind.lowerAscii() + 's', object.metadata.namespace, object.metadata.name)",
			},
		},
	}

	ur := &kyvernov2.UpdateRequest{
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "mypol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: admissionv1.Delete,
						OldObject: runtime.RawExtension{Raw: raw},
					},
					Operation: admissionv1.Delete,
				},
			},
		},
	}

	targets, err := p.getTargetsFromExpression(context.Background(), ur, mpol)
	assert.NoError(t, err)
	if assert.NotNil(t, targets) {
		if assert.Len(t, targets.Items, 1) {
			assert.Equal(t, "ConfigMap", targets.Items[0].GetKind())
		}
	}
}

func TestProcess_TargetExpressionInvalidURMarksFailed(t *testing.T) {
	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "mypol"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				Expression: "{'kind': object.kind}",
			},
		},
	}

	sc := &fakeStatusControl{}
	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		fake.NewSimpleClientset(mpol),
		&fakeEngine{},
		meta.NewDefaultRESTMapper(nil),
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-invalid", Namespace: "kyverno"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "mypol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: admissionv1.Delete,
					},
					Operation: admissionv1.Delete,
				},
			},
		},
	}

	err := p.Process(ur)
	assert.NoError(t, err)
	assert.True(t, sc.failedCalled, "expected UR to be marked failed for invalid expression input")
}

// removeKeyEngine mutates whatever object it is given, the way a real policy
// does: it drops data["a"]. onFirstEvaluate lets a test land a write from
// someone else while the policy is being evaluated, and second, when set,
// replaces the result of the second evaluation.
type removeKeyEngine struct {
	fakeEngine
	onFirstEvaluate func()
	second          func(live *unstructured.Unstructured) (mpolengine.EngineResponse, error)
	calls           int
}

func (e *removeKeyEngine) Evaluate(_ context.Context, attr admission.Attributes, _ admissionv1.AdmissionRequest, _ mpolengine.Predicate) (mpolengine.EngineResponse, error) {
	e.calls++
	if e.calls == 1 && e.onFirstEvaluate != nil {
		e.onFirstEvaluate()
	}
	obj := attr.GetObject().(*unstructured.Unstructured)
	if e.calls == 2 && e.second != nil {
		return e.second(obj)
	}
	patched := obj.DeepCopy()
	unstructured.RemoveNestedField(patched.Object, "data", "a")
	return mpolengine.EngineResponse{Resource: obj, PatchedResource: patched}, nil
}

// newRemoveAFixture returns a fake cluster holding the shared/shared-cm ConfigMap (data {"a": "1"})
// and a "remove-a" MutatingPolicy that targets it.
func newRemoveAFixture(t *testing.T) (dclient.Interface, versioned.Interface, meta.RESTMapper) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	cm.SetNamespace("shared")
	cm.SetName("shared-cm")
	cm.SetResourceVersion("1")
	assert.NoError(t, unstructured.SetNestedStringMap(cm.Object, map[string]string{"a": "1"}, "data"))
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}
	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, cm)
	assert.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

	kyvernoClient := fake.NewSimpleClientset(
		&policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "remove-a"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
							Rule: admissionregistrationv1alpha1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					}},
				},
			},
		},
	)
	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	return fakeClient, kyvernoClient, restMapper
}

func runRemoveA(t *testing.T, client dclient.Interface, kyvernoClient versioned.Interface, restMapper meta.RESTMapper, eng mpolengine.Engine) (map[string]string, *fakeStatusControl) {
	sc := &fakeStatusControl{}
	p := NewProcessor(client, kyvernoClient, eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), config.NewDefaultConfiguration(false))
	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-remove-a", Namespace: "kyverno"},
		Spec:       kyvernov2.UpdateRequestSpec{Policy: "remove-a"},
	}
	assert.NoError(t, p.Process(ur))
	final, err := client.GetResource(context.Background(), "v1", "ConfigMap", "shared", "shared-cm")
	assert.NoError(t, err)
	data, _, err := unstructured.NestedStringMap(final.Object, "data")
	assert.NoError(t, err)
	return data, sc
}

// addDataB is a write from someone else: it adds data["b"] to the shared ConfigMap.
func addDataB(t *testing.T, client dclient.Interface) {
	ctx := context.Background()
	live, err := client.GetResource(ctx, "v1", "ConfigMap", "shared", "shared-cm")
	assert.NoError(t, err)
	assert.NoError(t, unstructured.SetNestedField(live.Object, "2", "data", "b"))
	// the API server gives every write a new resourceVersion; the fake client does not
	live.SetResourceVersion("2")
	_, err = client.UpdateResource(ctx, "v1", "ConfigMap", "shared", live.Object, false)
	assert.NoError(t, err)
}

func TestProcess_TargetChangedDuringEvaluation_KeepsTheOtherWrite(t *testing.T) {
	fakeClient, kyvernoClient, restMapper := newRemoveAFixture(t)
	// Another writer adds data["b"] after the target was listed but before
	// the policy's change is written back.
	eng := &removeKeyEngine{onFirstEvaluate: func() { addDataB(t, fakeClient) }}
	data, sc := runRemoveA(t, fakeClient, kyvernoClient, restMapper, eng)
	assert.Equal(t, map[string]string{"b": "2"}, data)
	assert.False(t, sc.failedCalled)
}

// When the target changed since it was listed and re-evaluating it does not give a new
// patch, the patch computed from the listed copy must not be written over the live object.
func TestProcess_TargetChangedDuringEvaluation_ReevaluationWithoutPatch(t *testing.T) {
	tests := []struct {
		name       string
		second     func(live *unstructured.Unstructured) (mpolengine.EngineResponse, error)
		wantFailed bool
	}{{
		name: "the re-evaluation errors",
		second: func(*unstructured.Unstructured) (mpolengine.EngineResponse, error) {
			return mpolengine.EngineResponse{}, errors.New("cel evaluation failed")
		},
		wantFailed: true,
	}, {
		name: "the re-evaluation no longer matches",
		second: func(live *unstructured.Unstructured) (mpolengine.EngineResponse, error) {
			return mpolengine.EngineResponse{Resource: live}, nil
		},
	}, {
		name: "the re-evaluation changes nothing",
		second: func(live *unstructured.Unstructured) (mpolengine.EngineResponse, error) {
			return mpolengine.EngineResponse{Resource: live, PatchedResource: live.DeepCopy()}, nil
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient, kyvernoClient, restMapper := newRemoveAFixture(t)
			eng := &removeKeyEngine{onFirstEvaluate: func() { addDataB(t, fakeClient) }, second: tt.second}
			data, sc := runRemoveA(t, fakeClient, kyvernoClient, restMapper, eng)
			// writing the stale patch would drop both "a" and the other writer's "b"
			assert.Equal(t, map[string]string{"a": "1", "b": "2"}, data)
			assert.Equal(t, 2, eng.calls)
			assert.Equal(t, tt.wantFailed, sc.failedCalled)
		})
	}
}

func TestProcess_TargetUnchangedSinceList_EvaluatesOnce(t *testing.T) {
	fakeClient, kyvernoClient, restMapper := newRemoveAFixture(t)
	eng := &removeKeyEngine{}
	data, _ := runRemoveA(t, fakeClient, kyvernoClient, restMapper, eng)
	assert.Equal(t, map[string]string{}, data)
	// a second evaluation would record the policy result twice and repeat any http calls
	assert.Equal(t, 1, eng.calls)
}

// notCompiledEngine models the mpol engine before its reconciler has loaded a
// newly created policy: it doesn't know the policy and evaluates nothing.
type notCompiledEngine struct {
	fakeEngine
	compiled  policiesv1beta1.MutatingPolicyLike
	evaluated bool
}

func (e *notCompiledEngine) GetCompiledPolicy(policyName string) (mpolengine.Policy, error) {
	if e.compiled != nil {
		return mpolengine.Policy{Policy: e.compiled}, nil
	}
	return mpolengine.Policy{}, errors.New("policy with name " + policyName + " wasn't found")
}

func (e *notCompiledEngine) Evaluate(_ context.Context, attr admission.Attributes, _ admissionv1.AdmissionRequest, _ mpolengine.Predicate) (mpolengine.EngineResponse, error) {
	e.evaluated = true
	obj, _ := attr.GetObject().(*unstructured.Unstructured)
	return mpolengine.EngineResponse{Resource: obj}, nil
}

// newBackgroundScanFixture mirrors the namespaced-mutating-policies existing/background-scan
// conformance test: an admission-disabled mutate-existing policy and its target ConfigMap.
func newBackgroundScanFixture(t *testing.T, policies ...runtime.Object) (dclient.Interface, versioned.Interface, meta.RESTMapper) {
	scheme := runtime.NewScheme()
	for _, kind := range []string{"ConfigMap", "Namespace"} {
		scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: kind}, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: kind + "List"}, &unstructured.UnstructuredList{})
	}
	ns := &unstructured.Unstructured{}
	ns.SetAPIVersion("v1")
	ns.SetKind("Namespace")
	ns.SetName("test-nmpol-background-scan-ns")
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	cm.SetNamespace("test-nmpol-background-scan-ns")
	cm.SetName("test-nmpol-background-scan-cm")
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		{Group: "", Version: "v1", Resource: "namespaces"}: "NamespaceList",
	}
	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, ns, cm)
	assert.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))
	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	return fakeClient, fake.NewSimpleClientset(policies...), restMapper
}

func backgroundScanSpec() policiesv1beta1.MutatingPolicySpec {
	admissionEnabled, mutateExisting := false, true
	return policiesv1beta1.MutatingPolicySpec{
		EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
			Admission:                   &policiesv1beta1.AdmissionConfiguration{Enabled: &admissionEnabled},
			MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &mutateExisting},
		},
		MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				ResourceNames: []string{"test-nmpol-background-scan-cm"},
				RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1alpha1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"configmaps"},
					},
				},
			}},
		},
	}
}

func TestProcess_PolicyNotYetCompiled_RetriesWithoutEvaluating(t *testing.T) {
	setNamespacedPoliciesEnabled(t, true)
	nmpol := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-nmpol-background-scan", Namespace: "test-nmpol-background-scan-ns"},
		Spec:       backgroundScanSpec(),
	}
	fakeClient, kyvernoClient, restMapper := newBackgroundScanFixture(t, nmpol)
	eng := &notCompiledEngine{}
	sc := &fakeStatusControl{}
	p := NewProcessor(fakeClient, kyvernoClient, eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), config.NewDefaultConfiguration(false))

	// the update request the policy controller creates when the policy is created
	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-policy-event", Namespace: "kyverno"},
		Spec: kyvernov2.UpdateRequestSpec{
			Type:   kyvernov2.CELMutate,
			Policy: "test-nmpol-background-scan-ns/test-nmpol-background-scan",
		},
	}
	// an error (rather than a status update) lets the controller retry with backoff
	assert.Error(t, p.Process(ur))
	assert.False(t, sc.successCalled, "a scan that evaluated nothing must not be marked completed")
	assert.False(t, sc.failedCalled, "a failed status is retried at once and deleted after a few tries")
	assert.False(t, eng.evaluated)
}

func TestProcess_SameNamedPolicyFromAnotherScope_DoesNotCountAsCompiled(t *testing.T) {
	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-nmpol-background-scan"},
		Spec:       backgroundScanSpec(),
	}
	fakeClient, kyvernoClient, restMapper := newBackgroundScanFixture(t, mpol)
	// only the namespaced policy with the same name has been compiled so far
	eng := &notCompiledEngine{compiled: &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-nmpol-background-scan", Namespace: "test-nmpol-background-scan-ns"},
		Spec:       backgroundScanSpec(),
	}}
	sc := &fakeStatusControl{}
	p := NewProcessor(fakeClient, kyvernoClient, eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), config.NewDefaultConfiguration(false))

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-policy-event", Namespace: "kyverno"},
		Spec:       kyvernov2.UpdateRequestSpec{Type: kyvernov2.CELMutate, Policy: "test-nmpol-background-scan"},
	}
	assert.Error(t, p.Process(ur))
	assert.False(t, sc.successCalled)
	assert.False(t, eng.evaluated)
}

// targetTrackingClient records the namespace every target list and write was issued against,
// so a test can assert on what the processor actually asked the API server for.
type targetTrackingClient struct {
	dclient.Interface
	lists  []string
	writes []string
}

func (c *targetTrackingClient) ListResource(ctx context.Context, apiVersion, kind, namespace string, sel *metav1.LabelSelector) (*unstructured.UnstructuredList, error) {
	c.lists = append(c.lists, kind+"|"+namespace)
	return c.Interface.ListResource(ctx, apiVersion, kind, namespace, sel)
}

func (c *targetTrackingClient) UpdateResource(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool, subresources ...string) (*unstructured.Unstructured, error) {
	u := unstructured.Unstructured{Object: obj.(map[string]interface{})}
	c.writes = append(c.writes, kind+"|"+namespace+"/"+u.GetName())
	return &u, nil
}

// labellingEngine returns every target with a label added, so Process always has a real patch
// to carry through to UpdateResource.
type labellingEngine struct{ mpolengine.Engine }

func (labellingEngine) Evaluate(ctx context.Context, adm admission.Attributes, _ admissionv1.AdmissionRequest, _ mpolengine.Predicate) (mpolengine.EngineResponse, error) {
	in := adm.GetObject().(*unstructured.Unstructured)
	patched := in.DeepCopy()
	patched.SetLabels(map[string]string{"mutated": "true"})
	return mpolengine.EngineResponse{Resource: in, PatchedResource: patched}, nil
}

func (labellingEngine) GetCompiledPolicy(string) (mpolengine.Policy, error) {
	return mpolengine.Policy{}, nil
}

func unstructuredObj(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	if namespace != "" {
		u.SetNamespace(namespace)
	}
	u.SetName(name)
	return u
}

func namespacedTargetPolicy(name, namespace string, groups, resources []string) *policiesv1beta1.NamespacedMutatingPolicy {
	return &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				MatchResources: admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
							Rule: admissionregistrationv1alpha1.Rule{
								APIGroups:   groups,
								APIVersions: []string{"v1"},
								Resources:   resources,
							},
						},
					}},
				},
			},
		},
	}
}

// TestProcess_ResourceRulesConfinesNamespacedPolicyToItsOwnNamespace drives the resource-rules
// target arm end to end for a namespaced policy. The policy's rules name a namespace-scoped CRD
// whose Kind is "Namespace" in a non-core group, alongside a second ordinary kind.
//
// Deciding whether to list cluster-wide by kind *name* rather than by REST *scope* let this CRD
// clear the policy's namespace confinement, and because the namespace was held in the loop's own
// range variable the cleared value then applied to every later kind in the same rule set - so the
// ConfigMap rule listed and patched ConfigMaps in every namespace. Scope is the only oracle that
// answers this question correctly, so both the filter and the list call must use it.
//
// Set iteration order decides which kind is visited first, so this runs several times.

// TestProcess_ResourceRulesConfinesNamespacedPolicyToItsOwnNamespace drives the resource-rules
// target arm end to end for a namespaced policy. The policy's rules name a namespace-scoped CRD
// whose Kind is "Namespace" in a non-core group, alongside a second ordinary kind.
//
// Deciding whether to list cluster-wide by kind *name* rather than by REST *scope* let this CRD
// clear the policy's namespace confinement, and because the namespace was held in the loop's own
// range variable the cleared value then applied to every later kind in the same rule set - so the
// ConfigMap rule listed and patched ConfigMaps in every namespace. Scope is the only oracle that
// answers this question correctly, so both the filter and the list call must use it.
//
// Set iteration order decides which kind is visited first, so this runs several times.
func TestProcess_ResourceRulesConfinesNamespacedPolicyToItsOwnNamespace(t *testing.T) {
	setNamespacedPoliciesEnabled(t, true)
	crdGV := schema.GroupVersion{Group: "foo.example.com", Version: "v1"}
	rbacGV := schema.GroupVersion{Group: "rbac.authorization.k8s.io", Version: "v1"}
	scheme := runtime.NewScheme()
	for _, gvk := range []schema.GroupVersionKind{
		{Version: "v1", Kind: "ConfigMap"}, {Version: "v1", Kind: "Namespace"},
		crdGV.WithKind("Namespace"), rbacGV.WithKind("ClusterRole"),
	} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}

	for i := 0; i < 20; i++ {
		fakeClient, err := dclient.NewFakeClient(scheme,
			map[schema.GroupVersionResource]string{
				{Version: "v1", Resource: "configmaps"}:                                       "ConfigMapList",
				{Version: "v1", Resource: "namespaces"}:                                       "NamespaceList",
				{Group: "foo.example.com", Version: "v1", Resource: "namespaces"}:             "NamespaceList",
				{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}: "ClusterRoleList",
			},
			// collectGVK confirms the policy's namespace exists before resolving any target.
			unstructuredObj("v1", "Namespace", "", "ns1"),
			unstructuredObj("v1", "ConfigMap", "ns1", "mine"),
			unstructuredObj("v1", "ConfigMap", "victim-ns", "victim-cm"),
			unstructuredObj("foo.example.com/v1", "Namespace", "ns1", "crd-instance"),
			unstructuredObj("rbac.authorization.k8s.io/v1", "ClusterRole", "", "cluster-admin"),
		)
		assert.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))
		tc := &targetTrackingClient{Interface: fakeClient}

		m := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}, crdGV, rbacGV})
		m.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
		// core v1 Namespace is deliberately absent from the mapper: with it, KindFor for
		// "/v1 namespaces" is ambiguous against the CRD below and resolves to neither.
		// genuinely namespace-scoped, so a REST-scope filter keeps it despite the name
		m.Add(crdGV.WithKind("Namespace"), meta.RESTScopeNamespace)
		// genuinely cluster-scoped, so it must be dropped for a namespaced policy
		m.Add(rbacGV.WithKind("ClusterRole"), meta.RESTScopeRoot)

		nmpol := namespacedTargetPolicy("confined", "ns1",
			[]string{"foo.example.com", "", "rbac.authorization.k8s.io"},
			[]string{"namespaces", "configmaps", "clusterroles"})

		p := NewProcessor(tc, fake.NewSimpleClientset(nmpol), labellingEngine{}, m,
			&libs.FakeContextProvider{}, &fakeStatusControl{}, event.NewFake(), nil)

		assert.NoError(t, p.Process(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-confined", Namespace: "kyverno"},
			Spec:       kyvernov2.UpdateRequestSpec{Policy: "ns1/confined"},
		}))

		// Without these the assertions below hold vacuously: an empty client or a failed
		// namespace lookup resolves nothing, and every "all writes are in ns1" check passes.
		assert.NotEmpty(t, tc.lists, "test resolved no targets at all, so it proves nothing")
		assert.NotEmpty(t, tc.writes, "test wrote nothing at all, so it proves nothing")
		for _, l := range tc.lists {
			assert.True(t, strings.HasSuffix(l, "|ns1"),
				"every target list must be confined to the policy namespace, got %q (all: %v)", l, tc.lists)
		}
		for _, w := range tc.writes {
			assert.True(t, strings.HasPrefix(w, "ConfigMap|ns1/"),
				"namespaced policy wrote outside its namespace: %q (all: %v)", w, tc.writes)
		}
	}
}

// TestProcess_ResourceRulesRecordsFailureForDroppedClusterScopedKind: dropping a cluster-scoped
// kind from a namespaced policy's rules must be reported, not silent. Otherwise a policy whose
// only rule is cluster-scoped resolves no targets and the UpdateRequest is marked Succeeded
// having done nothing, leaving the operator no signal. The expression arm already records a
// failure for the same condition.

// TestProcess_ResourceRulesRecordsFailureForDroppedClusterScopedKind: dropping a cluster-scoped
// kind from a namespaced policy's rules must be reported, not silent. Otherwise a policy whose
// only rule is cluster-scoped resolves no targets and the UpdateRequest is marked Succeeded
// having done nothing, leaving the operator no signal. The expression arm already records a
// failure for the same condition.
func TestProcess_ResourceRulesRecordsFailureForDroppedClusterScopedKind(t *testing.T) {
	setNamespacedPoliciesEnabled(t, true)
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "NamespaceList"}, &unstructured.UnstructuredList{})
	fakeClient, err := dclient.NewFakeClient(scheme,
		map[schema.GroupVersionResource]string{{Version: "v1", Resource: "namespaces"}: "NamespaceList"},
		unstructuredObj("v1", "Namespace", "", "ns1"))
	assert.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	m.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)

	nmpol := namespacedTargetPolicy("cluster-rule", "ns1", []string{""}, []string{"namespaces"})

	sc := &fakeStatusControl{}
	p := NewProcessor(fakeClient, fake.NewSimpleClientset(nmpol), labellingEngine{}, m,
		&libs.FakeContextProvider{}, sc, event.NewFake(), nil)

	assert.NoError(t, p.Process(&kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-dropped", Namespace: "kyverno"},
		Spec:       kyvernov2.UpdateRequestSpec{Policy: "ns1/cluster-rule"},
	}))

	assert.True(t, sc.failedCalled, "dropping the only target rule must be reported, not silently succeed")
	assert.False(t, sc.successCalled)
	assert.Contains(t, sc.failedMsg, "cluster-scoped")
}

// TestProcess_ClusterScopedPolicyStillTargetsClusterScopedKinds is the regression guard for the
// confinement above: MutatingPolicy and NamespacedMutatingPolicy share one spec type, and a
// cluster-scoped MutatingPolicy mutating every Namespace is its legitimate job.

// TestProcess_ClusterScopedPolicyStillTargetsClusterScopedKinds is the regression guard for the
// confinement above: MutatingPolicy and NamespacedMutatingPolicy share one spec type, and a
// cluster-scoped MutatingPolicy mutating every Namespace is its legitimate job.
func TestProcess_ClusterScopedPolicyStillTargetsClusterScopedKinds(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "NamespaceList"}, &unstructured.UnstructuredList{})
	fakeClient, err := dclient.NewFakeClient(scheme,
		map[schema.GroupVersionResource]string{{Version: "v1", Resource: "namespaces"}: "NamespaceList"},
		unstructuredObj("v1", "Namespace", "", "ns1"), unstructuredObj("v1", "Namespace", "", "ns2"))
	assert.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))
	tc := &targetTrackingClient{Interface: fakeClient}

	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	m.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "psa-label"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				MatchResources: admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
							Rule: admissionregistrationv1alpha1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"namespaces"},
							},
						},
					}},
				},
			},
		},
	}

	p := NewProcessor(tc, fake.NewSimpleClientset(mpol), labellingEngine{}, m,
		&libs.FakeContextProvider{}, &fakeStatusControl{}, event.NewFake(), nil)

	assert.NoError(t, p.Process(&kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-cluster", Namespace: "kyverno"},
		Spec:       kyvernov2.UpdateRequestSpec{Policy: "psa-label"},
	}))

	assert.Equal(t, []string{"Namespace|"}, tc.lists, "cluster-scoped policy must list cluster-wide")
	assert.Len(t, tc.writes, 2, "cluster-scoped policy must still mutate every Namespace")
}

// TestCollectGVK_FailsClosedWhenRESTScopeIsUnknown: a kind the mapper can name but cannot map
// has an unknown REST scope, and an unknown scope must never be treated as safe to list
// cluster-wide. It is dropped, and reported rather than dropped silently.

// TestCollectGVK_FailsClosedWhenRESTScopeIsUnknown: a kind the mapper can name but cannot map
// has an unknown REST scope, and an unknown scope must never be treated as safe to list
// cluster-wide. It is dropped, and reported rather than dropped silently.
func TestCollectGVK_FailsClosedWhenRESTScopeIsUnknown(t *testing.T) {
	// unmappableMapper resolves the kind but refuses to map it, which is what a partially
	// discovered CRD looks like to the processor.
	mapper := &unmappableMapper{RESTMapper: meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})}
	mapper.RESTMapper.(*meta.DefaultRESTMapper).Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	constraints := admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
				Rule: admissionregistrationv1alpha1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"configmaps"},
				},
			},
		}},
	}

	for _, policyNS := range []string{"ns1", ""} {
		result, skipped := collectGVK(&fakeNSClient{Interface: dclient.NewEmptyFakeClient()}, mapper, constraints, policyNS)
		for _, set := range result {
			assert.Equal(t, 0, set.Len(), "a kind with no REST mapping must not be resolved (policy namespace %q)", policyNS)
		}
		assert.Error(t, skipped, "dropping a kind with an unknown REST scope must be reported")
		assert.Contains(t, skipped.Error(), "REST scope")
	}
}

type unmappableMapper struct {
	meta.RESTMapper
}

func (unmappableMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, errors.New("no matches for kind")
}

// TestCollectGVK_ReportsWhenNoKindResolves: resource rules are a group x version x resource
// cross-product, so individual KindFor misses are expected and not worth reporting. But when
// the whole rule set resolves nothing - a misspelled resource, a CRD that was never discovered -
// the policy would otherwise resolve no targets and the UpdateRequest would report Succeeded
// having done nothing.
func TestCollectGVK_ReportsWhenNoKindResolves(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	constraints := admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
				Rule: admissionregistrationv1alpha1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"widgets"}, // no such resource
				},
			},
		}},
	}

	_, skipped := collectGVK(&fakeNSClient{Interface: dclient.NewEmptyFakeClient()}, mapper, constraints, "ns1")
	assert.Error(t, skipped, "a rule set that resolves no kind at all must be reported")
	assert.Contains(t, skipped.Error(), "no target kinds could be resolved")
}

// TestProcess_ClusterScopedKindListedOnceUnderNamespaceSelector: a cluster-scoped kind is the
// same set of objects whichever selected namespace led to it, so a cluster policy with a
// namespaceSelector must list it once, not once per matched namespace. Otherwise every target
// is resolved and written once per namespace the selector matched.

// TestProcess_ClusterScopedKindListedOnceUnderNamespaceSelector: a cluster-scoped kind is the
// same set of objects whichever selected namespace led to it, so a cluster policy with a
// namespaceSelector must list it once, not once per matched namespace. Otherwise every target
// is resolved and written once per namespace the selector matched.
func TestProcess_ClusterScopedKindListedOnceUnderNamespaceSelector(t *testing.T) {
	// A stub rather than the fake dynamic client: this test is about how many times
	// ListResource is called, and the fake discovery client cannot resolve a non-core GVR.
	sc := &scriptedListClient{
		Interface:    dclient.NewEmptyFakeClient(),
		namespaces:   []string{"ns1", "ns2", "ns3"},
		clusterRoles: []string{"cluster-admin"},
	}

	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}, {Group: "rbac.authorization.k8s.io", Version: "v1"}})
	m.Add(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}, meta.RESTScopeRoot)

	// Cluster-scoped policy whose namespaceSelector matches three namespaces, targeting a
	// cluster-scoped kind.
	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-roles"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				MatchResources: admissionregistrationv1.MatchResources{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "app"}},
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
							Rule: admissionregistrationv1alpha1.Rule{
								APIGroups:   []string{"rbac.authorization.k8s.io"},
								APIVersions: []string{"v1"},
								Resources:   []string{"clusterroles"},
							},
						},
					}},
				},
			},
		},
	}

	p := NewProcessor(sc, fake.NewSimpleClientset(mpol), labellingEngine{}, m,
		&libs.FakeContextProvider{}, &fakeStatusControl{}, event.NewFake(), nil)

	assert.NoError(t, p.Process(&kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-dedupe", Namespace: "kyverno"},
		Spec:       kyvernov2.UpdateRequestSpec{Policy: "cluster-roles"},
	}))

	assert.Equal(t, 1, sc.clusterRoleLists,
		"a cluster-scoped kind must be listed once, not once per selected namespace")
	assert.Equal(t, []string{"cluster-admin"}, sc.written)
}

// scriptedListClient answers just the calls this dedupe test needs, counting how many times the
// cluster-scoped kind was listed.

// scriptedListClient answers just the calls this dedupe test needs, counting how many times the
// cluster-scoped kind was listed.
type scriptedListClient struct {
	dclient.Interface
	namespaces       []string
	clusterRoles     []string
	clusterRoleLists int
	written          []string
}

func (c *scriptedListClient) ListResource(_ context.Context, apiVersion, kind, namespace string, _ *metav1.LabelSelector) (*unstructured.UnstructuredList, error) {
	out := &unstructured.UnstructuredList{}
	switch kind {
	case "Namespace":
		for _, n := range c.namespaces {
			out.Items = append(out.Items, *unstructuredObj("v1", "Namespace", "", n))
		}
	case "ClusterRole":
		c.clusterRoleLists++
		for _, n := range c.clusterRoles {
			out.Items = append(out.Items, *unstructuredObj(apiVersion, "ClusterRole", "", n))
		}
	}
	return out, nil
}

func (c *scriptedListClient) GetResource(_ context.Context, apiVersion, kind, namespace, name string, _ ...string) (*unstructured.Unstructured, error) {
	return unstructuredObj(apiVersion, kind, namespace, name), nil
}

func (c *scriptedListClient) UpdateResource(_ context.Context, _, _, _ string, obj interface{}, _ bool, _ ...string) (*unstructured.Unstructured, error) {
	u := unstructured.Unstructured{Object: obj.(map[string]interface{})}
	c.written = append(c.written, u.GetName())
	return &u, nil
}

func labelled(u *unstructured.Unstructured, labels map[string]string) *unstructured.Unstructured {
	u.SetLabels(labels)
	return u
}

// fakeNSClient answers GetResource("v1", "Namespace", ...) so collectGVK's namespace-existence
// lookup succeeds for a namespaced policy, without needing a fully scheme-registered fake dynamic client.
type fakeNSClient struct {
	dclient.Interface
}

func (f *fakeNSClient) GetResource(ctx context.Context, apiVersion, kind, namespace, name string, subresources ...string) (*unstructured.Unstructured, error) {
	if kind == "Namespace" {
		ns := &unstructured.Unstructured{}
		ns.SetAPIVersion("v1")
		ns.SetKind("Namespace")
		ns.SetName(name)
		return ns, nil
	}
	return f.Interface.GetResource(ctx, apiVersion, kind, namespace, name, subresources...)
}

// TestCollectGVK_RejectsClusterScopedKindForNamespacedPolicy verifies that a namespaced policy's
// resource rules never resolve a cluster-scoped kind (e.g. Namespace), which would otherwise be
// relisted across the whole cluster instead of being confined to the policy's own namespace.

// TestCollectGVK_RejectsClusterScopedKindForNamespacedPolicy verifies that a namespaced policy's
// resource rules never resolve a cluster-scoped kind (e.g. Namespace), which would otherwise be
// relisted across the whole cluster instead of being confined to the policy's own namespace.
func TestCollectGVK_RejectsClusterScopedKindForNamespacedPolicy(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)

	constraints := admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"configmaps", "namespaces"},
				},
			},
		}},
	}

	result, err := collectGVK(&fakeNSClient{Interface: dclient.NewEmptyFakeClient()}, mapper, constraints, "ns1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cluster-scoped")

	assert.Contains(t, result, "ns1")
	assert.Len(t, result["ns1"], 1, "only the namespace-scoped ConfigMap kind should be resolved for a namespaced policy")
	for item := range result["ns1"] {
		assert.Equal(t, "ConfigMap", item.gvk.Kind)
	}
}

// TestProcess_RejectsExpressionTargetInAnotherNamespace verifies that a NamespacedMutatingPolicy
// whose targetMatchConstraints.expression resolves a target reporting a different namespace is
// rejected, rather than patched.
//
// The target-expression compiler (both the real one in pkg/cel/policies/mpol/compiler and the
// getResourcesFromExpression fallback used here) requires the expression's static output type to
// be exactly map(string, google.protobuf.Any) - the return type the resource.Get/List/Post CEL
// bindings declare. A hand-written map literal infers as map(string, dyn) and is rejected at
// compile time, so the only expressions that can compile at all return a resource.Get/List/Post
// result verbatim. Those bindings' namespaced implementation (namespacedImpl in the kyverno/sdk
// resource CEL library) always substitutes the policy's own namespace for the query, so this test
// cannot reproduce a live cross-namespace *query*; instead it registers the fake fetch target's
// own self-reported metadata.namespace as "ns2" while still being found by the "ns1"-scoped query,
// modelling a context provider (a different implementation, a bug, or a resource whose storage
// key doesn't match its own reported metadata) that doesn't keep the two in lockstep. The guard
// must not trust the resolved object's self-reported fields without checking them.
func TestProcess_RejectsExpressionTargetInAnotherNamespace(t *testing.T) {
	setNamespacedPoliciesEnabled(t, true)
	oldLibCtx := libs.LibraryContext
	libCtx := libs.NewFakeContextProvider()
	libs.LibraryContext = libCtx
	defer func() {
		libs.LibraryContext = oldLibCtx
	}()

	// Register the fake fetch target under "ns1" - the key the namespaced resource.Get binding
	// will query with (it always substitutes the policy's own namespace, "ns1" here) - then mutate
	// its own metadata.namespace to "ns2" afterwards, without changing where it's stored. This
	// models a context provider whose storage key and the object's self-reported namespace can
	// disagree; Process must reject based on the object's own field, not trust the query context.
	target := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "other-ns-cm",
			"namespace": "ns1",
		},
	}}
	assert.NoError(t, libCtx.AddResource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}, target))
	target.Object["metadata"].(map[string]any)["namespace"] = "ns2"

	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	m.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	nmpol := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "mypol", Namespace: "ns1"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				Expression: "resource.Get('v1', 'configmaps', 'other-ns-cm')",
			},
		},
	}

	trigger := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "trigger-cm",
			"namespace": "ns1",
		},
	}
	raw, err := json.Marshal(trigger)
	assert.NoError(t, err)

	sc := &fakeStatusControl{}
	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		fake.NewSimpleClientset(nmpol),
		&fakeEngine{},
		m,
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-cross-ns", Namespace: "kyverno"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "ns1/mypol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: admissionv1.Delete,
						OldObject: runtime.RawExtension{Raw: raw},
					},
					Operation: admissionv1.Delete,
				},
			},
		},
	}

	err = p.Process(ur)
	assert.NoError(t, err)
	assert.True(t, sc.failedCalled, "expected cross-namespace expression target to be rejected")
	assert.Contains(t, sc.failedMsg, "outside policy namespace")
}

// TestProcess_RejectsExpressionTargetClusterScoped verifies that a NamespacedMutatingPolicy
// whose targetMatchConstraints.expression resolves a cluster-scoped target is rejected. As in
// TestProcess_RejectsExpressionTargetInAnotherNamespace, the expression must return a
// resource.Get/List/Post result verbatim to compile at all, so the fetch target is registered
// under the fake context provider and returned via resource.Get.

// TestProcess_RejectsExpressionTargetClusterScoped verifies that a NamespacedMutatingPolicy
// whose targetMatchConstraints.expression resolves a cluster-scoped target is rejected. As in
// TestProcess_RejectsExpressionTargetInAnotherNamespace, the expression must return a
// resource.Get/List/Post result verbatim to compile at all, so the fetch target is registered
// under the fake context provider and returned via resource.Get.
func TestProcess_RejectsExpressionTargetClusterScoped(t *testing.T) {
	setNamespacedPoliciesEnabled(t, true)
	oldLibCtx := libs.LibraryContext
	libCtx := libs.NewFakeContextProvider()
	libs.LibraryContext = libCtx
	defer func() {
		libs.LibraryContext = oldLibCtx
	}()

	target := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name":      "ns2",
			"namespace": "ns1",
		},
	}}
	assert.NoError(t, libCtx.AddResource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"}, target))

	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	m.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)

	nmpol := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "mypol", Namespace: "ns1"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				Expression: "resource.Get('v1', 'namespaces', 'ns2')",
			},
		},
	}

	trigger := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "trigger-cm",
			"namespace": "ns1",
		},
	}
	raw, err := json.Marshal(trigger)
	assert.NoError(t, err)

	sc := &fakeStatusControl{}
	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		fake.NewSimpleClientset(nmpol),
		&fakeEngine{},
		m,
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-cluster-scoped", Namespace: "kyverno"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "ns1/mypol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: admissionv1.Delete,
						OldObject: runtime.RawExtension{Raw: raw},
					},
					Operation: admissionv1.Delete,
				},
			},
		},
	}

	err = p.Process(ur)
	assert.NoError(t, err)
	assert.True(t, sc.failedCalled, "expected cluster-scoped expression target to be rejected")
	assert.Contains(t, sc.failedMsg, "cluster-scoped")
}

// TestProcess_RejectsMutationThatRedirectsTargetIdentity verifies that Process does not write a
// mutation whose patch changes the resolved target's own namespace/kind/apiVersion/name - the
// confinement checks above only validate the *resolved* target, so the write path must
// independently confirm the mutation didn't redirect itself to a different object before calling
// UpdateResource.

// TestProcess_RejectsMutationThatRedirectsTargetIdentity verifies that Process does not write a
// mutation whose patch changes the resolved target's own namespace/kind/apiVersion/name - the
// confinement checks above only validate the *resolved* target, so the write path must
// independently confirm the mutation didn't redirect itself to a different object before calling
// UpdateResource.
func TestProcess_RejectsMutationThatRedirectsTargetIdentity(t *testing.T) {
	setNamespacedPoliciesEnabled(t, true)
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "NamespaceList"}, &unstructured.UnstructuredList{})
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	cm.SetNamespace("ns1")
	cm.SetName("target-cm")
	// collectGVK looks up the policy's own namespace object to confine the target list -
	// register it so the namespaced policy's target resolution succeeds.
	ns1 := &unstructured.Unstructured{}
	ns1.SetAPIVersion("v1")
	ns1.SetKind("Namespace")
	ns1.SetName("ns1")
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		{Group: "", Version: "v1", Resource: "namespaces"}: "NamespaceList",
	}
	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, cm, ns1)
	assert.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

	nmpol := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "mypol", Namespace: "ns1"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
						Rule: admissionregistrationv1alpha1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps"},
						},
					},
				}},
			},
		},
	}
	kyvernoClient := fake.NewSimpleClientset(nmpol)

	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	// The mutation redirects the patched object into a different namespace - this must never
	// be written, regardless of the fact that the originally-resolved target ("ns1/target-cm")
	// was itself perfectly in-bounds.
	redirected := cm.DeepCopy()
	redirected.SetNamespace("ns2")

	engine := &fakeEngine{}
	engine.On("Evaluate").Return(mpolengine.EngineResponse{
		Resource:        cm,
		PatchedResource: redirected,
	}, nil)

	sc := &fakeStatusControl{}
	updateCalled := false
	mockClient := &mockUpdateTrackingClient{
		Interface: fakeClient,
		updateResource: func(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool, subresources ...string) (*unstructured.Unstructured, error) {
			updateCalled = true
			return nil, nil
		},
	}

	p := NewProcessor(
		mockClient,
		kyvernoClient,
		engine,
		restMapper,
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-redirect", Namespace: "kyverno"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "ns1/mypol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{},
			},
		},
	}

	err = p.Process(ur)
	assert.NoError(t, err)
	assert.False(t, updateCalled, "UpdateResource must not be called when the patch redirects the target's identity")
	assert.True(t, sc.failedCalled)
	assert.Contains(t, sc.failedMsg, "changed the target's identity")
}

// mockUpdateTrackingClient overrides UpdateResource to observe whether it was called, while
// delegating everything else (including the initial ListResource/GetResource calls) to a real
// fake dclient.Interface.

// mockUpdateTrackingClient overrides UpdateResource to observe whether it was called, while
// delegating everything else (including the initial ListResource/GetResource calls) to a real
// fake dclient.Interface.
type mockUpdateTrackingClient struct {
	dclient.Interface
	updateResource func(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool, subresources ...string) (*unstructured.Unstructured, error)
}

func (m *mockUpdateTrackingClient) UpdateResource(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool, subresources ...string) (*unstructured.Unstructured, error) {
	if m.updateResource != nil {
		return m.updateResource(ctx, apiVersion, kind, namespace, obj, dryRun, subresources...)
	}
	return m.Interface.UpdateResource(ctx, apiVersion, kind, namespace, obj, dryRun, subresources...)
}

type capturingRequestEngine struct {
	fakeEngine
	capturedRequests []admissionv1.AdmissionRequest
	evaluateFn       func(attr admission.Attributes, req admissionv1.AdmissionRequest) (mpolengine.EngineResponse, error)
}

func (e *capturingRequestEngine) Evaluate(_ context.Context, attr admission.Attributes, req admissionv1.AdmissionRequest, _ mpolengine.Predicate) (mpolengine.EngineResponse, error) {
	e.capturedRequests = append(e.capturedRequests, req)
	if e.evaluateFn != nil {
		return e.evaluateFn(attr, req)
	}
	obj := attr.GetObject().(*unstructured.Unstructured)
	return mpolengine.EngineResponse{Resource: obj}, nil
}

type compiledPolicyEngine struct {
	fakeEngine
	policy mpolengine.Policy
}

func (e *compiledPolicyEngine) GetCompiledPolicy(string) (mpolengine.Policy, error) {
	return e.policy, nil
}

func TestProcess_RejectedUpdateFailsWithoutMutation(t *testing.T) {
	oldPod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":            "trigger-pod",
			"namespace":       "default",
			"uid":             "pod-uid-1",
			"resourceVersion": "1",
			"labels": map[string]any{
				"copy": "safe",
			},
		},
	}}
	livePod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":            "trigger-pod",
			"namespace":       "default",
			"uid":             "pod-uid-1",
			"resourceVersion": "2",
			"managedFields":   []any{map[string]any{"manager": "kubectl"}},
			"labels": map[string]any{
				"copy": "safe",
			},
		},
		"status": map[string]any{
			"phase": "Running",
		},
	}}
	rejectedPod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":            "trigger-pod",
			"namespace":       "default",
			"uid":             "pod-uid-1",
			"resourceVersion": "1",
			"labels": map[string]any{
				"copy": "rejected",
			},
		},
	}}
	targetCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":            "target-cm",
			"namespace":       "default",
			"resourceVersion": "1",
		},
	}}

	oldRaw, err := json.Marshal(oldPod.Object)
	assert.NoError(t, err)
	rejectedRaw, err := json.Marshal(rejectedPod.Object)
	assert.NoError(t, err)

	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}, livePod, targetCM)
	assert.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "copy-label"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
						},
					},
				}},
			},
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				MatchResources: admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					}},
				},
			},
		},
	}

	eng := &capturingRequestEngine{
		evaluateFn: func(attr admission.Attributes, req admissionv1.AdmissionRequest) (mpolengine.EngineResponse, error) {
			var reqObj unstructured.Unstructured
			if err := json.Unmarshal(req.Object.Raw, &reqObj); err != nil {
				return mpolengine.EngineResponse{}, err
			}
			cm := attr.GetObject().(*unstructured.Unstructured)
			patched := cm.DeepCopy()
			labels := patched.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels["copied"] = reqObj.GetLabels()["copy"]
			patched.SetLabels(labels)
			return mpolengine.EngineResponse{
				Resource:        cm,
				PatchedResource: patched,
			}, nil
		},
	}

	t.Run("rejected-update-fails-and-does-not-mutate", func(t *testing.T) {
		unpersistedClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
			{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		}, oldPod, targetCM)
		assert.NoError(t, err)
		unpersistedClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

		sc := &fakeStatusControl{}
		p := NewProcessor(
			unpersistedClient,
			fake.NewSimpleClientset(mpol),
			eng,
			restMapper,
			&libs.FakeContextProvider{},
			sc,
			event.NewFake(),
			config.NewDefaultConfiguration(false),
		)

		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-rejected-update", Namespace: "kyverno"},
			Spec: kyvernov2.UpdateRequestSpec{
				Policy: "copy-label",
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Namespace: "default",
							Name:      "trigger-pod",
							Object:    runtime.RawExtension{Raw: rejectedRaw},
							OldObject: runtime.RawExtension{Raw: oldRaw},
						},
					},
				},
			},
		}

		err = p.Process(ur)
		assert.NoError(t, err)
		assert.True(t, sc.failedCalled, "expected UR to fail/retry when live object still has pre-update resourceVersion")
		assert.Contains(t, sc.failedMsg, "still has pre-update resourceVersion")
		assert.Empty(t, eng.capturedRequests, "engine must not evaluate when UPDATE payload was not persisted")

		unchangedCM, err := unpersistedClient.GetResource(context.Background(), "v1", "ConfigMap", "default", "target-cm")
		assert.NoError(t, err)
		assert.Empty(t, unchangedCM.GetLabels()["copied"])
	})

	t.Run("accepted-update-with-status-and-mutation-diffs-succeeds", func(t *testing.T) {
		acceptedPod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":            "trigger-pod",
				"namespace":       "default",
				"uid":             "pod-uid-1",
				"resourceVersion": "1",
				"labels": map[string]any{
					"copy": "safe",
				},
			},
		}}
		acceptedRaw, err := json.Marshal(acceptedPod.Object)
		assert.NoError(t, err)

		eng.capturedRequests = nil
		sc := &fakeStatusControl{}
		p := NewProcessor(
			fakeClient,
			fake.NewSimpleClientset(mpol),
			eng,
			restMapper,
			&libs.FakeContextProvider{},
			sc,
			event.NewFake(),
			config.NewDefaultConfiguration(false),
		)

		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-accepted-update", Namespace: "kyverno"},
			Spec: kyvernov2.UpdateRequestSpec{
				Policy: "copy-label",
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Namespace: "default",
							Name:      "trigger-pod",
							Object:    runtime.RawExtension{Raw: acceptedRaw},
							OldObject: runtime.RawExtension{Raw: oldRaw},
						},
					},
				},
			},
		}

		err = p.Process(ur)
		assert.NoError(t, err)
		assert.False(t, sc.failedCalled, "unexpected failure: %s", sc.failedMsg)
		assert.True(t, sc.successCalled)
		if assert.Len(t, eng.capturedRequests, 1) {
			var evaluatedTrigger unstructured.Unstructured
			assert.NoError(t, json.Unmarshal(eng.capturedRequests[0].Object.Raw, &evaluatedTrigger))
			assert.Equal(t, "2", evaluatedTrigger.GetResourceVersion(), "request.object must come from the live trigger, not the saved admission payload")
		}

		updatedCM, err := fakeClient.GetResource(context.Background(), "v1", "ConfigMap", "default", "target-cm")
		assert.NoError(t, err)
		assert.Equal(t, "safe", updatedCM.GetLabels()["copied"])
	})

	t.Run("background-scan-update-without-oldObject-succeeds", func(t *testing.T) {
		liveRaw, err := json.Marshal(livePod.Object)
		assert.NoError(t, err)

		eng.capturedRequests = nil
		sc := &fakeStatusControl{}
		p := NewProcessor(
			fakeClient,
			fake.NewSimpleClientset(mpol),
			eng,
			restMapper,
			&libs.FakeContextProvider{},
			sc,
			event.NewFake(),
			config.NewDefaultConfiguration(false),
		)

		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-bg-scan", Namespace: "kyverno"},
			Spec: kyvernov2.UpdateRequestSpec{
				Policy: "copy-label",
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Namespace: "default",
							Name:      "trigger-pod",
							Object:    runtime.RawExtension{Raw: liveRaw},
						},
					},
				},
			},
		}

		err = p.Process(ur)
		assert.NoError(t, err)
		assert.False(t, sc.failedCalled, "unexpected failure: %s", sc.failedMsg)
		assert.True(t, sc.successCalled)
		assert.Len(t, eng.capturedRequests, 1)
	})
}

func TestProcess_StaleUIDRejectsStaticAndExpressionTargets(t *testing.T) {
	livePod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      "trigger-pod",
			"namespace": "default",
			"uid":       "live-uid",
		},
	}}
	stalePod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      "trigger-pod",
			"namespace": "default",
			"uid":       "stale-uid",
		},
	}}
	targetCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "target-cm",
			"namespace": "default",
		},
	}}

	staleRaw, err := json.Marshal(stalePod.Object)
	assert.NoError(t, err)

	for _, tc := range []struct {
		name string
		expr string
	}{
		{name: "static-targets", expr: ""},
		{name: "expression-targets", expr: "resource.Get('v1', 'configmaps', 'default', 'target-cm')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
				{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
			}, livePod, targetCM)
			assert.NoError(t, err)
			fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

			restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
			restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
			restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)

			mpol := &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "copy-label"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
						Expression: tc.expr,
						MatchResources: admissionregistrationv1.MatchResources{
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
								RuleWithOperations: admissionregistrationv1.RuleWithOperations{
									Rule: admissionregistrationv1.Rule{
										APIGroups:   []string{""},
										APIVersions: []string{"v1"},
										Resources:   []string{"configmaps"},
									},
								},
							}},
						},
					},
				},
			}

			eng := &capturingRequestEngine{}
			sc := &fakeStatusControl{}
			p := NewProcessor(
				fakeClient,
				fake.NewSimpleClientset(mpol),
				eng,
				restMapper,
				&libs.FakeContextProvider{},
				sc,
				event.NewFake(),
				config.NewDefaultConfiguration(false),
			)

			ur := &kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-stale-uid", Namespace: "kyverno"},
				Spec: kyvernov2.UpdateRequestSpec{
					Policy: "copy-label",
					Context: kyvernov2.UpdateRequestSpecContext{
						AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
							Operation: admissionv1.Update,
							AdmissionRequest: &admissionv1.AdmissionRequest{
								Operation: admissionv1.Update,
								Namespace: "default",
								Name:      "trigger-pod",
								Object:    runtime.RawExtension{Raw: staleRaw},
							},
						},
					},
				},
			}

			err = p.Process(ur)
			assert.NoError(t, err)
			assert.True(t, sc.failedCalled, "expected UR to fail on stale trigger UID")
			assert.Contains(t, sc.failedMsg, "not found in the cluster")
			assert.Empty(t, eng.capturedRequests, "engine must not evaluate when trigger UID does not match live resource")
		})
	}
}

func TestProcess_RejectedCreateAndDeleteFailForStaticTargets(t *testing.T) {
	livePod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      "trigger-pod",
			"namespace": "default",
			"uid":       "pod-uid-1",
		},
	}}
	targetCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "target-cm",
			"namespace": "default",
		},
	}}
	podRaw, err := json.Marshal(livePod.Object)
	assert.NoError(t, err)

	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "copy-label"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				MatchResources: admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					}},
				},
			},
		},
	}

	t.Run("rejected-create", func(t *testing.T) {
		createPod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "trigger-pod",
				"namespace": "default",
			},
		}}
		createRaw, err := json.Marshal(createPod.Object)
		assert.NoError(t, err)

		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
			{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		}, targetCM)
		assert.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

		eng := &capturingRequestEngine{}
		sc := &fakeStatusControl{}
		p := NewProcessor(fakeClient, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), nil)

		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-rejected-create", Namespace: "kyverno"},
			Spec: kyvernov2.UpdateRequestSpec{
				Policy: "copy-label",
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Create,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Create,
							Namespace: "default",
							Name:      "trigger-pod",
							Object:    runtime.RawExtension{Raw: createRaw},
						},
					},
				},
			},
		}

		assert.NoError(t, p.Process(ur))
		assert.True(t, sc.failedCalled)
		assert.Empty(t, eng.capturedRequests)
	})

	t.Run("accepted-create-with-api-defaulting-and-scheduling-succeeds", func(t *testing.T) {
		createPod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "trigger-pod",
				"namespace": "default",
			},
			"spec": map[string]any{
				"containers": []any{map[string]any{"name": "app", "image": "nginx"}},
			},
		}}
		persistedPod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":              "trigger-pod",
				"namespace":         "default",
				"uid":               "pod-uid-1",
				"resourceVersion":   "1",
				"creationTimestamp": "2026-01-01T00:00:00Z",
			},
			"spec": map[string]any{
				"dnsPolicy":          "ClusterFirst",
				"schedulerName":      "default-scheduler",
				"serviceAccountName": "default",
				"nodeName":           "kind-control-plane",
				"containers":         []any{map[string]any{"name": "app", "image": "nginx"}},
			},
		}}
		createRaw, err := json.Marshal(createPod.Object)
		assert.NoError(t, err)

		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
			{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		}, persistedPod, targetCM)
		assert.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

		eng := &capturingRequestEngine{}
		sc := &fakeStatusControl{}
		p := NewProcessor(fakeClient, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), nil)

		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-accepted-create", Namespace: "kyverno"},
			Spec: kyvernov2.UpdateRequestSpec{
				Policy: "copy-label",
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Create,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Create,
							Namespace: "default",
							Name:      "trigger-pod",
							Object:    runtime.RawExtension{Raw: createRaw},
						},
					},
				},
			},
		}

		assert.NoError(t, p.Process(ur))
		assert.False(t, sc.failedCalled, "unexpected failure: %s", sc.failedMsg)
		assert.True(t, sc.successCalled)
		assert.Len(t, eng.capturedRequests, 1)
	})

	t.Run("rejected-delete", func(t *testing.T) {
		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
			{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		}, livePod, targetCM)
		assert.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

		eng := &capturingRequestEngine{}
		sc := &fakeStatusControl{}
		p := NewProcessor(fakeClient, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), nil)

		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-rejected-delete", Namespace: "kyverno"},
			Spec: kyvernov2.UpdateRequestSpec{
				Policy: "copy-label",
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Delete,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Delete,
							Namespace: "default",
							Name:      "trigger-pod",
							OldObject: runtime.RawExtension{Raw: podRaw},
						},
					},
				},
			},
		}

		assert.NoError(t, p.Process(ur))
		assert.True(t, sc.failedCalled)
		assert.Contains(t, sc.failedMsg, "still exists in the cluster")
		assert.Empty(t, eng.capturedRequests)
	})

	t.Run("generateName-create-uses-payload-without-matching-siblings", func(t *testing.T) {
		generateNamePod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"generateName": "rs-pod-",
				"namespace":    "default",
				"labels": map[string]any{
					"app": "web",
				},
			},
		}}
		siblingPod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":              "rs-pod-old-sibling",
				"generateName":      "rs-pod-",
				"namespace":         "default",
				"uid":               "pod-uid-sibling",
				"resourceVersion":   "1",
				"creationTimestamp": "2026-01-01T00:00:00Z",
				"labels": map[string]any{
					"app": "web",
				},
			},
		}}
		genRaw, err := json.Marshal(generateNamePod.Object)
		assert.NoError(t, err)

		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
			{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		}, siblingPod, targetCM)
		assert.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

		eng := &capturingRequestEngine{}
		sc := &fakeStatusControl{}
		p := NewProcessor(fakeClient, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), nil)

		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-createname-ok", Namespace: "kyverno"},
			Spec: kyvernov2.UpdateRequestSpec{
				Policy: "copy-label",
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Create,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Create,
							Namespace: "default",
							Object:    runtime.RawExtension{Raw: genRaw},
						},
					},
				},
			},
		}

		assert.NoError(t, p.Process(ur))
		assert.False(t, sc.failedCalled, "unexpected failure: %s", sc.failedMsg)
		assert.True(t, sc.successCalled)
		if assert.Len(t, eng.capturedRequests, 1) {
			assert.Empty(t, eng.capturedRequests[0].Name, "generateName create must not bind to an unrelated sibling Pod")
		}
	})

	t.Run("unidentifiable-trigger-without-name-uid-generatename-fails", func(t *testing.T) {
		emptyPod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"namespace": "default",
			},
		}}
		emptyRaw, err := json.Marshal(emptyPod.Object)
		assert.NoError(t, err)

		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
			{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		}, targetCM)
		assert.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

		eng := &capturingRequestEngine{}
		sc := &fakeStatusControl{}
		p := NewProcessor(fakeClient, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), nil)

		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-unidentifiable", Namespace: "kyverno"},
			Spec: kyvernov2.UpdateRequestSpec{
				Policy: "copy-label",
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Create,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Create,
							Namespace: "default",
							Object:    runtime.RawExtension{Raw: emptyRaw},
						},
					},
				},
			},
		}

		assert.NoError(t, p.Process(ur))
		assert.True(t, sc.failedCalled)
		assert.Empty(t, eng.capturedRequests)
	})
}

type errorGetClient struct {
	dclient.Interface
	err error
}

func (c *errorGetClient) GetResource(_ context.Context, _, _, _, _ string, _ ...string) (*unstructured.Unstructured, error) {
	return nil, c.err
}

func TestProcess_DeleteLiveObjectBranches(t *testing.T) {
	deletedPod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      "trigger-pod",
			"namespace": "default",
			"uid":       "pod-uid-old",
		},
	}}
	podRaw, err := json.Marshal(deletedPod.Object)
	assert.NoError(t, err)

	targetCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":            "target-cm",
			"namespace":       "default",
			"resourceVersion": "1",
		},
	}}

	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "copy-label"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				MatchResources: admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					}},
				},
			},
		},
	}

	makeDeleteUR := func() *kyvernov2.UpdateRequest {
		return &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-delete", Namespace: "kyverno"},
			Spec: kyvernov2.UpdateRequestSpec{
				Policy: "copy-label",
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Delete,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Delete,
							Namespace: "default",
							Name:      "trigger-pod",
							OldObject: runtime.RawExtension{Raw: podRaw},
						},
					},
				},
			},
		}
	}

	t.Run("recreated-with-different-uid-succeeds", func(t *testing.T) {
		recreatedPod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "trigger-pod",
				"namespace": "default",
				"uid":       "pod-uid-new",
			},
		}}
		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
			{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		}, recreatedPod, targetCM)
		assert.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

		eng := &capturingRequestEngine{}
		sc := &fakeStatusControl{}
		p := NewProcessor(fakeClient, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), nil)

		assert.NoError(t, p.Process(makeDeleteUR()))
		assert.False(t, sc.failedCalled, "unexpected failure: %s", sc.failedMsg)
		assert.True(t, sc.successCalled)
		assert.Len(t, eng.capturedRequests, 1)
	})

	t.Run("terminating-same-uid-succeeds", func(t *testing.T) {
		terminatingPod := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":              "trigger-pod",
				"namespace":         "default",
				"uid":               "pod-uid-old",
				"deletionTimestamp": "2026-01-01T00:00:00Z",
			},
		}}
		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
			{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		}, terminatingPod, targetCM)
		assert.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

		eng := &capturingRequestEngine{}
		sc := &fakeStatusControl{}
		p := NewProcessor(fakeClient, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), nil)

		assert.NoError(t, p.Process(makeDeleteUR()))
		assert.False(t, sc.failedCalled, "unexpected failure: %s", sc.failedMsg)
		assert.True(t, sc.successCalled)
		assert.Len(t, eng.capturedRequests, 1)
	})

	t.Run("non-notfound-get-error-fails", func(t *testing.T) {
		baseClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:       "PodList",
			{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
		}, targetCM)
		assert.NoError(t, err)
		baseClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

		errClient := &errorGetClient{
			Interface: baseClient,
			err:       errors.New("apiserver timeout"),
		}

		eng := &capturingRequestEngine{}
		sc := &fakeStatusControl{}
		p := NewProcessor(errClient, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), nil)

		assert.NoError(t, p.Process(makeDeleteUR()))
		assert.True(t, sc.failedCalled)
		assert.Contains(t, sc.failedMsg, "failed to verify deletion")
		assert.Empty(t, eng.capturedRequests)
	})
}

func TestGetTargetsFromExpression_VerifiesLiveRequestObject(t *testing.T) {
	oldLibCtx := libs.LibraryContext
	libCtx := libs.NewFakeContextProvider()
	libs.LibraryContext = libCtx
	defer func() {
		libs.LibraryContext = oldLibCtx
	}()

	liveCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":            "trigger-cm",
			"namespace":       "default",
			"uid":             "cm-uid-1",
			"resourceVersion": "2",
			"managedFields":   []any{map[string]any{"manager": "kubectl"}},
			"labels": map[string]any{
				"target": "live-cm",
			},
		},
	}}
	matchingPayloadCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":            "trigger-cm",
			"namespace":       "default",
			"uid":             "cm-uid-1",
			"resourceVersion": "1",
			"labels": map[string]any{
				"target": "live-cm",
			},
		},
	}}
	rejectedCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "trigger-cm",
			"namespace": "default",
			"uid":       "cm-uid-1",
			"labels": map[string]any{
				"target": "rejected-cm",
			},
		},
	}}
	targetObj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "live-cm",
			"namespace": "default",
		},
	}}
	assert.NoError(t, libCtx.AddResource(schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}, targetObj))

	matchingRaw, err := json.Marshal(matchingPayloadCM.Object)
	assert.NoError(t, err)
	rejectedRaw, err := json.Marshal(rejectedCM.Object)
	assert.NoError(t, err)

	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}, liveCM)
	assert.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "mypol"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{
					Name:       "check-live-request-object",
					Expression: "request.object.metadata.resourceVersion == '2'",
				},
			},
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				Expression: "resource.List('v1', 'configmaps', 'default')",
			},
		},
	}

	compiled, errs := mpolcompiler.NewCompiler().Compile(mpol, nil)
	assert.Empty(t, errs)
	eng := &compiledPolicyEngine{
		policy: mpolengine.Policy{
			Policy:         mpol,
			CompiledPolicy: compiled,
		},
	}
	p := NewProcessor(
		fakeClient,
		fake.NewSimpleClientset(),
		eng,
		meta.NewDefaultRESTMapper(nil),
		libCtx,
		&fakeStatusControl{},
		event.NewFake(),
		nil,
	)

	oldCM := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":            "trigger-cm",
			"namespace":       "default",
			"uid":             "cm-uid-1",
			"resourceVersion": "1",
			"labels": map[string]any{
				"target": "live-cm",
			},
		},
	}}
	oldCMRaw, err := json.Marshal(oldCM.Object)
	assert.NoError(t, err)

	rejectedUR := &kyvernov2.UpdateRequest{
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "mypol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					Operation: admissionv1.Update,
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: admissionv1.Update,
						Namespace: "default",
						Name:      "trigger-cm",
						Object:    runtime.RawExtension{Raw: rejectedRaw},
						OldObject: runtime.RawExtension{Raw: matchingRaw},
					},
				},
			},
		},
	}

	unpersistedClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}, oldCM)
	assert.NoError(t, err)
	unpersistedClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))
	unpersistedProcessor := NewProcessor(
		unpersistedClient,
		fake.NewSimpleClientset(),
		eng,
		meta.NewDefaultRESTMapper(nil),
		libCtx,
		&fakeStatusControl{},
		event.NewFake(),
		nil,
	)

	_, err = unpersistedProcessor.getTargetsFromExpression(context.Background(), rejectedUR, mpol)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "still has pre-update resourceVersion")

	matchingUR := &kyvernov2.UpdateRequest{
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "mypol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					Operation: admissionv1.Update,
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: admissionv1.Update,
						Namespace: "default",
						Name:      "trigger-cm",
						Object:    runtime.RawExtension{Raw: matchingRaw},
						OldObject: runtime.RawExtension{Raw: oldCMRaw},
					},
				},
			},
		},
	}

	targets, err := p.getTargetsFromExpression(context.Background(), matchingUR, mpol)
	assert.NoError(t, err)
	if assert.NotNil(t, targets) && assert.Len(t, targets.Items, 1) {
		assert.Equal(t, "live-cm", targets.Items[0].GetName())
	}
}

func TestResolveTrigger_SubresourceScale(t *testing.T) {
	liveScale := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "autoscaling/v1",
		"kind":       "Scale",
		"metadata": map[string]any{
			"name":            "my-deploy",
			"namespace":       "default",
			"uid":             "deploy-uid-1",
			"resourceVersion": "2",
		},
		"spec": map[string]any{
			"replicas": int64(3),
		},
	}}
	oldScale := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "autoscaling/v1",
		"kind":       "Scale",
		"metadata": map[string]any{
			"name":            "my-deploy",
			"namespace":       "default",
			"uid":             "deploy-uid-1",
			"resourceVersion": "1",
		},
		"spec": map[string]any{
			"replicas": int64(1),
		},
	}}
	liveRaw, err := json.Marshal(liveScale.Object)
	assert.NoError(t, err)
	oldRaw, err := json.Marshal(oldScale.Object)
	assert.NoError(t, err)

	baseClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)
	subClient := &subresourceScaleClient{Interface: baseClient, live: liveScale}

	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "apps", Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)

	p := NewProcessor(subClient, fake.NewSimpleClientset(), eng, restMapper, &libs.FakeContextProvider{}, &fakeStatusControl{}, event.NewFake(), nil)
	ur := &kyvernov2.UpdateRequest{
		Spec: kyvernov2.UpdateRequestSpec{
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					Operation: admissionv1.Update,
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation:   admissionv1.Update,
						Resource:    metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
						SubResource: "scale",
						Namespace:   "default",
						Name:        "my-deploy",
						Object:      runtime.RawExtension{Raw: liveRaw},
						OldObject:   runtime.RawExtension{Raw: oldRaw},
					},
				},
			},
		},
	}

	resolved, ar, err := p.resolveTrigger(context.Background(), ur)
	assert.NoError(t, err)
	assert.NotNil(t, resolved)
	assert.NotNil(t, ar)
	assert.Equal(t, "scale", subClient.gotSubresource)

	// Unresolvable subresource mapping must fail closed instead of falling back to the unverified payload.
	pUnmapped := NewProcessor(subClient, fake.NewSimpleClientset(), eng, meta.NewDefaultRESTMapper(nil), &libs.FakeContextProvider{}, &fakeStatusControl{}, event.NewFake(), nil)
	_, _, err = pUnmapped.resolveTrigger(context.Background(), ur)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to resolve subresource trigger")
}

type subresourceScaleClient struct {
	dclient.Interface
	live           *unstructured.Unstructured
	gotSubresource string
}

func (c *subresourceScaleClient) GetResource(_ context.Context, _, _, _, _ string, subresources ...string) (*unstructured.Unstructured, error) {
	if len(subresources) > 0 {
		c.gotSubresource = subresources[0]
	}
	return c.live.DeepCopy(), nil
}

// TestProcess_LegacyBareNameNamespacedPolicyRetiredWhenDisabled verifies that a legacy bare-name
// UR that resolves to a NamespacedMutatingPolicy completes instead of staying Pending while
// namespaced policies are disabled.
func TestProcess_LegacyBareNameNamespacedPolicyRetiredWhenDisabled(t *testing.T) {
	setNamespacedPoliciesEnabled(t, false)

	nmpol := &policiesv1beta1.NamespacedMutatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "my-nmpol", Namespace: "my-ns"}}
	sc := &fakeStatusControl{}
	p := NewProcessor(
		dclient.NewEmptyFakeClient(),
		fake.NewSimpleClientset(nmpol),
		&fakeEngine{},
		meta.NewDefaultRESTMapper(nil),
		&libs.FakeContextProvider{},
		sc,
		event.NewFake(),
		nil,
	)
	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-legacy", Namespace: "kyverno"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy:  "my-nmpol",
			Context: kyvernov2.UpdateRequestSpecContext{AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{AdmissionRequest: &admissionv1.AdmissionRequest{Namespace: "my-ns"}}},
		},
	}
	require.NoError(t, p.Process(ur))
	assert.True(t, sc.successCalled)
	assert.False(t, sc.failedCalled)
}

func setNamespacedPoliciesEnabled(t *testing.T, enabled bool) {
	t.Helper()
	require.NoError(t, toggle.EnableNamespacedPolicies.Parse(fmt.Sprint(enabled)))
	t.Cleanup(func() { _ = toggle.EnableNamespacedPolicies.Parse("") })
}

type recordingEventGen struct {
	events []event.Info
}

func (r *recordingEventGen) Add(infoList ...event.Info) {
	r.events = append(r.events, infoList...)
}

func newTriggerRetryFixture(t *testing.T, triggerRV string) (*processor, dclient.Interface, versioned.Interface, *kyvernov2.UpdateRequest, *recordingEventGen) {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})

	trigger := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":            "trigger-cm",
				"namespace":       "default",
				"uid":             "trigger-uid-1",
				"resourceVersion": triggerRV,
			},
		},
	}
	target := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":            "target-cm",
				"namespace":       "default",
				"uid":             "target-uid-1",
				"resourceVersion": "1",
			},
		},
	}

	gvrToListKind := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}
	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, trigger, target)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mpol"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				MatchResources: admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
								Rule: admissionregistrationv1alpha1.Rule{
									APIGroups:   []string{""},
									APIVersions: []string{"v1"},
									Resources:   []string{"configmaps"},
								},
							},
							ResourceNames: []string{"target-cm"},
						},
					},
				},
			},
		},
	}

	oldRaw, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":            "trigger-cm",
			"namespace":       "default",
			"uid":             "trigger-uid-1",
			"resourceVersion": "1",
		},
	})
	require.NoError(t, err)
	newRaw, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":            "trigger-cm",
			"namespace":       "default",
			"uid":             "trigger-uid-1",
			"resourceVersion": "1",
			"labels":          map[string]any{"updated": "true"},
		},
	})
	require.NoError(t, err)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-late-trigger", Namespace: config.KyvernoNamespace()},
		Spec: kyvernov2.UpdateRequestSpec{
			Type:   kyvernov2.CELMutate,
			Policy: "test-mpol",
			Resource: kyverno.ResourceSpec{
				APIVersion: "v1",
				Kind:       "ConfigMap",
				Namespace:  "default",
				Name:       "trigger-cm",
				UID:        "trigger-uid-1",
			},
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					Operation: admissionv1.Update,
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: admissionv1.Update,
						Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
						Namespace: "default",
						Name:      "trigger-cm",
						UID:       "req-uid-1",
						Object:    runtime.RawExtension{Raw: newRaw},
						OldObject: runtime.RawExtension{Raw: oldRaw},
					},
				},
			},
		},
		Status: kyvernov2.UpdateRequestStatus{State: kyvernov2.Pending},
	}

	kClient := fake.NewSimpleClientset(mpol, ur)
	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	eng := &capturingRequestEngine{
		evaluateFn: func(attr admission.Attributes, _ admissionv1.AdmissionRequest) (mpolengine.EngineResponse, error) {
			obj := attr.GetObject().(*unstructured.Unstructured)
			patched := obj.DeepCopy()
			labels := patched.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels["mutated"] = "true"
			patched.SetLabels(labels)
			return mpolengine.EngineResponse{
				Resource:        obj,
				PatchedResource: patched,
			}, nil
		},
	}

	events := &recordingEventGen{}
	sc := common.NewStatusControl(kClient, nil)
	p := NewProcessor(fakeClient, kClient, eng, restMapper, &libs.FakeContextProvider{}, sc, events, config.NewDefaultConfiguration(false))
	return p, fakeClient, kClient, ur, events
}

// TestProcess_LatePersistedTriggerSucceedsPastDefaultRetryLimit verifies that when a
// trigger resource persists after more failures than DefaultURRetryLimit (simulating a
// slow admission chain >4.5s), the UR is retried instead of dropped and mutates the target.
func TestProcess_LatePersistedTriggerSucceedsPastDefaultRetryLimit(t *testing.T) {
	p, fakeClient, kClient, ur, events := newTriggerRetryFixture(t, "1")
	ctx := context.Background()

	// Fail 5 times (exceeding DefaultURRetryLimit=3) while trigger RV is still "1".
	for i := 0; i < 5; i++ {
		latest, err := kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, p.Process(latest))
	}

	after5, err := kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	require.NoError(t, err, "UR should not be deleted after 5 unverified-trigger retries")
	assert.Equal(t, 5, after5.Status.RetryCount)
	assert.Empty(t, events.events, "no drop warning event should be emitted while retrying")

	// Simulate the trigger update finally persisting with an advanced resourceVersion.
	trigger, err := fakeClient.GetResource(ctx, "v1", "ConfigMap", "default", "trigger-cm")
	require.NoError(t, err)
	trigger.SetResourceVersion("2")
	_, err = fakeClient.UpdateResource(ctx, "v1", "ConfigMap", "default", trigger.Object, false)
	require.NoError(t, err)

	require.NoError(t, p.Process(after5))

	completed, err := kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, kyvernov2.Completed, completed.Status.State)

	target, err := fakeClient.GetResource(ctx, "v1", "ConfigMap", "default", "target-cm")
	require.NoError(t, err)
	assert.Equal(t, "true", target.GetLabels()["mutated"])
}

// TestProcess_UnverifiedTriggerDroppedAfterExtendedRetryLimitEmitsWarningEvent verifies
// that once triggerNotVerifiedRetryLimit is exceeded, the UR is deleted and a warning
// event is emitted.
func TestProcess_UnverifiedTriggerDroppedAfterExtendedRetryLimitEmitsWarningEvent(t *testing.T) {
	p, _, kClient, ur, events := newTriggerRetryFixture(t, "1")
	ctx := context.Background()

	// RetryCount increments from 0 to triggerNotVerifiedRetryLimit+1 without deleting.
	for i := 0; i <= triggerNotVerifiedRetryLimit; i++ {
		latest, err := kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, p.Process(latest))
	}
	assert.Empty(t, events.events)

	// Next attempt sees RetryCount > triggerNotVerifiedRetryLimit, deletes the UR, and emits a warning event.
	latest, err := kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, p.Process(latest))

	_, err = kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "UR should be deleted once extended retry limit is exceeded")

	require.Len(t, events.events, 1)
	assert.Equal(t, event.MutateExistingController, events.events[0].Source)
	assert.Equal(t, event.PolicyError, events.events[0].Reason)
	assert.Equal(t, event.None, events.events[0].Action)
	assert.Equal(t, "trigger-cm", events.events[0].Regarding.Name)
	assert.Contains(t, events.events[0].Message, "test-mpol")
}

// TestProcess_NonTriggerErrorUsesDefaultRetryLimit verifies that permanent/non-trigger
// errors still use DefaultURRetryLimit rather than the extended trigger retry limit.
func TestProcess_NonTriggerErrorUsesDefaultRetryLimit(t *testing.T) {
	p, _, kClient, ur, events := newTriggerRetryFixture(t, "1")
	ctx := context.Background()

	// Clear Object.Raw so resolveTrigger returns a permanent malformed-UR error, and
	// set RetryCount past DefaultURRetryLimit (3) but below triggerNotVerifiedRetryLimit (8).
	latest, err := kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	require.NoError(t, err)
	latest.Status.RetryCount = common.DefaultURRetryLimit + 1
	latest, err = kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).UpdateStatus(ctx, latest, metav1.UpdateOptions{})
	require.NoError(t, err)

	latest.Spec.Context.AdmissionRequestInfo.AdmissionRequest.Object.Raw = nil
	require.NoError(t, p.Process(latest))

	_, err = kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "permanent non-trigger error should still delete UR at DefaultURRetryLimit")
	assert.Empty(t, events.events)
}

type forbiddenGetClient struct {
	dclient.Interface
	forbiddenKind string
	getCalls      int
}

func (c *forbiddenGetClient) GetResource(ctx context.Context, apiVersion, kind, namespace, name string, subresources ...string) (*unstructured.Unstructured, error) {
	if c.forbiddenKind == "" || kind == c.forbiddenKind {
		c.getCalls++
		return nil, apierrors.NewForbidden(
			schema.GroupResource{Resource: strings.ToLower(kind) + "s"},
			name,
			errors.New("background controller cannot get resource"),
		)
	}
	return c.Interface.GetResource(ctx, apiVersion, kind, namespace, name, subresources...)
}

// TestProcess_ForbiddenTriggerReadUsesDefaultRetryLimitAndDoesNotMutate verifies that
// a Forbidden error while reading a static-target trigger (e.g., named CREATE on a
// Secret) is preserved through common.GetResource, is NOT classified as
// triggerNotVerifiedError, drops at DefaultURRetryLimit instead of receiving the
// extended retry budget, and does not evaluate or mutate the target.
func TestProcess_ForbiddenTriggerReadUsesDefaultRetryLimitAndDoesNotMutate(t *testing.T) {
	p, baseClient, kClient, ur, events := newTriggerRetryFixture(t, "1")
	ctx := context.Background()

	// Use a named CREATE on a Secret (no UID), hitting common.GetResource's name-only branch.
	secretRaw, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      "trigger-secret",
			"namespace": "default",
		},
	})
	require.NoError(t, err)

	ur.Spec.Resource = kyverno.ResourceSpec{
		APIVersion: "v1",
		Kind:       "Secret",
		Namespace:  "default",
		Name:       "trigger-secret",
	}
	ur.Spec.Context.AdmissionRequestInfo.Operation = admissionv1.Create
	ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest = &admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
		Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Secret"},
		Namespace: "default",
		Name:      "trigger-secret",
		UID:       "req-uid-secret",
		Object:    runtime.RawExtension{Raw: secretRaw},
	}
	// Process during an intermediate retry (RetryCount == DefaultURRetryLimit) must keep the UR and emit no warning event.
	ur.Status.RetryCount = common.DefaultURRetryLimit
	_, err = kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Update(ctx, ur, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).UpdateStatus(ctx, ur, metav1.UpdateOptions{})
	require.NoError(t, err)

	fc := &forbiddenGetClient{Interface: baseClient, forbiddenKind: "Secret"}
	p.client = fc
	eng := p.engine.(*capturingRequestEngine)

	// Confirm resolveTriggerForTargets preserves apierrors.IsForbidden and does NOT wrap in triggerNotVerifiedError.
	_, _, resolveErr := p.resolveTriggerForTargets(ctx, ur, true)
	require.Error(t, resolveErr)
	assert.True(t, apierrors.IsForbidden(resolveErr), "expected apierrors.IsForbidden to be preserved, got: %v", resolveErr)
	var notVerified *triggerNotVerifiedError
	assert.False(t, errors.As(resolveErr, &notVerified), "Forbidden error must not be classified as triggerNotVerifiedError")

	// Intermediate retry keeps the UR and emits no warning event.
	require.NoError(t, p.Process(ur))
	afterRetry, err := kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	require.NoError(t, err, "UR should still exist before exceeding DefaultURRetryLimit")
	assert.Equal(t, common.DefaultURRetryLimit+1, afterRetry.Status.RetryCount)
	assert.Empty(t, events.events, "warning event must not be emitted on intermediate retries")

	// Terminal failure (RetryCount > DefaultURRetryLimit) deletes the UR and emits a single warning event without mutating target-cm.
	require.NoError(t, p.Process(afterRetry))
	_, err = kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "Forbidden trigger error should delete UR at DefaultURRetryLimit")
	assert.Empty(t, eng.capturedRequests, "policy engine must not be evaluated when trigger read is forbidden")

	require.Len(t, events.events, 1, "expected a warning event when Forbidden error drops the UR")
	assert.Equal(t, event.MutateExistingController, events.events[0].Source)
	assert.Equal(t, event.PolicyError, events.events[0].Reason)
	assert.Equal(t, event.None, events.events[0].Action)
	assert.Equal(t, "v1", events.events[0].Regarding.APIVersion)
	assert.Equal(t, "Secret", events.events[0].Regarding.Kind)
	assert.Equal(t, "default", events.events[0].Regarding.Namespace)
	assert.Equal(t, "trigger-secret", events.events[0].Regarding.Name)
	assert.Empty(t, events.events[0].Regarding.UID, "must not substitute AdmissionRequest UID when object UID is absent")
	assert.Contains(t, events.events[0].Message, "test-mpol")
	assert.Contains(t, strings.ToLower(events.events[0].Message), "forbidden")

	target, err := baseClient.GetResource(ctx, "v1", "ConfigMap", "default", "target-cm")
	require.NoError(t, err)
	assert.Empty(t, target.GetLabels()["mutated"], "target must not be mutated when trigger read is forbidden")
	assert.GreaterOrEqual(t, fc.getCalls, 1)
}

// TestProcess_ForbiddenTriggerBypassesExtendedRetry_AllPaths checks that Forbidden
// errors on UPDATE, DELETE, and subresource trigger reads are never wrapped as
// triggerNotVerifiedError.
func TestProcess_ForbiddenTriggerBypassesExtendedRetry_AllPaths(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		op          admissionv1.Operation
		subresource string
		uid         string
	}{
		{name: "update", op: admissionv1.Update, uid: "trigger-uid-1"},
		{name: "delete", op: admissionv1.Delete, uid: "trigger-uid-1"},
		{name: "subresource", op: admissionv1.Update, subresource: "status", uid: "trigger-uid-1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, baseClient, _, ur, _ := newTriggerRetryFixture(t, "1")
			p.client = &forbiddenGetClient{Interface: baseClient, forbiddenKind: "ConfigMap"}
			restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
			restMapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
			p.mapper = restMapper

			raw, err := json.Marshal(map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]any{
					"name":            "trigger-cm",
					"namespace":       "default",
					"uid":             tc.uid,
					"resourceVersion": "1",
				},
			})
			require.NoError(t, err)

			ur.Spec.Context.AdmissionRequestInfo.Operation = tc.op
			ar := &admissionv1.AdmissionRequest{
				Operation:   tc.op,
				Kind:        metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
				Resource:    metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
				SubResource: tc.subresource,
				Namespace:   "default",
				Name:        "trigger-cm",
				UID:         "req-uid-1",
				Object:      runtime.RawExtension{Raw: raw},
				OldObject:   runtime.RawExtension{Raw: raw},
			}
			ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest = ar

			_, _, resolveErr := p.resolveTriggerForTargets(ctx, ur, true)
			require.Error(t, resolveErr)
			assert.True(t, apierrors.IsForbidden(resolveErr), "expected Forbidden error, got: %v", resolveErr)
			var notVerified *triggerNotVerifiedError
			assert.False(t, errors.As(resolveErr, &notVerified), "Forbidden error must not be wrapped as triggerNotVerifiedError")
		})
	}
}

// TestProcess_ExpressionTarget_GenerateNameCreateFailsWithoutEvaluating verifies that
// expression-target policies reject generateName CREATE triggers lacking name and UID
// before evaluating target expressions or mutations, and do not enter the extended
// triggerNotVerifiedError retry budget.
func TestProcess_ExpressionTarget_GenerateNameCreateFailsWithoutEvaluating(t *testing.T) {
	p, baseClient, _, _, events := newTriggerRetryFixture(t, "1")
	ctx := context.Background()

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "expr-mpol"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
				Expression: "object",
			},
		},
	}

	raw, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"generateName": "app-",
			"namespace":    "default",
		},
	})
	require.NoError(t, err)

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-expr-genname", Namespace: config.KyvernoNamespace()},
		Spec: kyvernov2.UpdateRequestSpec{
			Type:   kyvernov2.CELMutate,
			Policy: "expr-mpol",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					Operation: admissionv1.Create,
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: admissionv1.Create,
						Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
						Namespace: "default",
						UID:       "req-uid-genname",
						Object:    runtime.RawExtension{Raw: raw},
					},
				},
			},
		},
		Status: kyvernov2.UpdateRequestStatus{
			State:      kyvernov2.Pending,
			RetryCount: common.DefaultURRetryLimit + 1,
		},
	}

	kClient := fake.NewSimpleClientset(mpol, ur)
	p.kyvernoClient = kClient
	p.statusControl = common.NewStatusControl(kClient, nil)
	eng := p.engine.(*capturingRequestEngine)

	// Confirm resolveTriggerForTargets fails closed for expression targets (not triggerNotVerifiedError).
	_, _, resolveErr := p.resolveTriggerForTargets(ctx, ur, false)
	require.Error(t, resolveErr)
	var notVerified *triggerNotVerifiedError
	assert.False(t, errors.As(resolveErr, &notVerified), "generateName on expression target must not use extended retry")
	assert.Contains(t, resolveErr.Error(), "generateName")

	// Process must delete the UR at DefaultURRetryLimit without evaluating or mutating.
	require.NoError(t, p.Process(ur))
	_, err = kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expression-target generateName CREATE should drop at DefaultURRetryLimit")
	assert.Empty(t, eng.capturedRequests, "engine must not be evaluated for unverified generateName CREATE on expression target")
	assert.Empty(t, events.events)

	target, err := baseClient.GetResource(ctx, "v1", "ConfigMap", "default", "target-cm")
	require.NoError(t, err)
	assert.Empty(t, target.GetLabels()["mutated"], "target must not be mutated for unverified generateName CREATE on expression target")
}

// TestTriggerSpecFromUR_UsesObjectUIDNotAdmissionRequestUID verifies that
// triggerSpecFromUR uses the trigger object's metadata.uid (never ar.UID) for
// UPDATE, DELETE, and CREATE, and leaves UID empty when unavailable.
func TestTriggerSpecFromUR_UsesObjectUIDNotAdmissionRequestUID(t *testing.T) {
	const (
		reqUID = "admission-request-uid-do-not-use"
		objUID = "trigger-object-uid-expected"
	)

	makeRaw := func(uid string) []byte {
		metaMap := map[string]any{"name": "trigger-cm", "namespace": "default"}
		if uid != "" {
			metaMap["uid"] = uid
		}
		raw, err := json.Marshal(map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   metaMap,
		})
		require.NoError(t, err)
		return raw
	}

	cases := []struct {
		name      string
		urSpec    kyvernov2.UpdateRequestSpec
		expectUID string
	}{
		{
			name: "update uses object metadata.uid",
			urSpec: kyvernov2.UpdateRequestSpec{
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
							Namespace: "default",
							Name:      "trigger-cm",
							UID:       reqUID,
							Object:    runtime.RawExtension{Raw: makeRaw(objUID)},
						},
					},
				},
			},
			expectUID: objUID,
		},
		{
			name: "delete uses oldObject metadata.uid",
			urSpec: kyvernov2.UpdateRequestSpec{
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Delete,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Delete,
							Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
							Namespace: "default",
							Name:      "trigger-cm",
							UID:       reqUID,
							OldObject: runtime.RawExtension{Raw: makeRaw(objUID)},
						},
					},
				},
			},
			expectUID: objUID,
		},
		{
			name: "named create without object uid leaves uid empty",
			urSpec: kyvernov2.UpdateRequestSpec{
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Create,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Create,
							Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
							Namespace: "default",
							Name:      "trigger-cm",
							UID:       reqUID,
							Object:    runtime.RawExtension{Raw: makeRaw("")},
						},
					},
				},
			},
			expectUID: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ur := &kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-uid-test", Namespace: config.KyvernoNamespace()},
				Spec:       tc.urSpec,
			}
			spec := triggerSpecFromUR(ur)
			assert.Equal(t, tc.expectUID, string(spec.UID))
			assert.NotEqual(t, reqUID, string(spec.UID))
			assert.Equal(t, "v1", spec.APIVersion)
			assert.Equal(t, "ConfigMap", spec.Kind)
			assert.Equal(t, "default", spec.Namespace)
			assert.Equal(t, "trigger-cm", spec.Name)
		})
	}
}

// TestProcess_WarningEventUsesObjectUIDNotAdmissionRequestUID verifies that both
// Forbidden and unverified-trigger drop warning events use the trigger object's
// metadata.uid rather than AdmissionRequest.UID when falling back to AdmissionRequest.
func TestProcess_WarningEventUsesObjectUIDNotAdmissionRequestUID(t *testing.T) {
	const (
		reqUID = "admission-req-uid-wrong"
		objUID = "trigger-uid-1"
	)

	cases := []struct {
		name       string
		forbidden  bool
		retryCount int
	}{
		{name: "forbidden drop", forbidden: true, retryCount: common.DefaultURRetryLimit + 1},
		{name: "unverified trigger drop", forbidden: false, retryCount: triggerNotVerifiedRetryLimit + 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, baseClient, kClient, ur, events := newTriggerRetryFixture(t, "1")
			ctx := context.Background()

			// Clear ur.Spec.Resource so triggerSpecFromUR reads from AdmissionRequest.
			ur.Spec.Resource = kyverno.ResourceSpec{}
			ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest.UID = reqUID
			ur.Status.RetryCount = tc.retryCount
			_, err := kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Update(ctx, ur, metav1.UpdateOptions{})
			require.NoError(t, err)
			_, err = kClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).UpdateStatus(ctx, ur, metav1.UpdateOptions{})
			require.NoError(t, err)

			if tc.forbidden {
				p.client = &forbiddenGetClient{Interface: baseClient, forbiddenKind: "ConfigMap"}
			}

			require.NoError(t, p.Process(ur))
			require.Len(t, events.events, 1)
			assert.Equal(t, objUID, string(events.events[0].Regarding.UID))
			assert.NotEqual(t, reqUID, string(events.events[0].Regarding.UID))
			assert.Equal(t, "trigger-cm", events.events[0].Regarding.Name)
		})
	}
}

// TestProcess_ExcludeResourceRules checks that mutate-existing does not write to targets
// matched by excludeResourceRules (https://github.com/kyverno/kyverno/issues/19515).
func TestProcess_ExcludeResourceRules(t *testing.T) {
	configMaps := func(operation admissionregistrationv1.OperationType, names ...string) []admissionregistrationv1.NamedRuleWithOperations {
		return []admissionregistrationv1.NamedRuleWithOperations{{
			ResourceNames: names,
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{operation},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"configmaps"},
				},
			},
		}}
	}
	all := configMaps(admissionregistrationv1.Update)
	excludeOnUpdate := configMaps(admissionregistrationv1.Update, "protected")
	both := []string{"ConfigMap|default/control", "ConfigMap|default/protected"}
	controlOnly := []string{"ConfigMap|default/control"}

	tests := []struct {
		name   string
		match  admissionregistrationv1.MatchResources
		target *policiesv1beta1.TargetMatchConstraints
		want   []string
	}{{
		name:  "matchConstraints exclusion applies when it describes the targets",
		match: admissionregistrationv1.MatchResources{ResourceRules: all, ExcludeResourceRules: excludeOnUpdate},
		want:  controlOnly,
	}, {
		name:  "CREATE-only exclusion still protects the target",
		match: admissionregistrationv1.MatchResources{ResourceRules: all, ExcludeResourceRules: configMaps(admissionregistrationv1.Create, "protected")},
		want:  controlOnly,
	}, {
		name:  "targetMatchConstraints exclusion applies",
		match: admissionregistrationv1.MatchResources{ResourceRules: all},
		target: &policiesv1beta1.TargetMatchConstraints{
			MatchResources: admissionregistrationv1.MatchResources{ResourceRules: all, ExcludeResourceRules: excludeOnUpdate},
		},
		want: controlOnly,
	}, {
		name:  "matchConstraints exclusion is ignored when targets are defined separately",
		match: admissionregistrationv1.MatchResources{ResourceRules: all, ExcludeResourceRules: excludeOnUpdate},
		target: &policiesv1beta1.TargetMatchConstraints{
			MatchResources: admissionregistrationv1.MatchResources{ResourceRules: all},
		},
		want: both,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
			scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
			fakeClient, err := dclient.NewFakeClient(scheme,
				map[schema.GroupVersionResource]string{{Version: "v1", Resource: "configmaps"}: "ConfigMapList"},
				unstructuredObj("v1", "ConfigMap", "default", "control"),
				unstructuredObj("v1", "ConfigMap", "default", "protected"))
			require.NoError(t, err)
			fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))
			client := &targetTrackingClient{Interface: fakeClient}

			restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
			restMapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

			mpol := &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "exclusion"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					MatchConstraints:       &tt.match,
					TargetMatchConstraints: tt.target,
				},
			}
			sc := &fakeStatusControl{}
			p := NewProcessor(client, fake.NewSimpleClientset(mpol), labellingEngine{}, restMapper,
				&libs.FakeContextProvider{}, sc, event.NewFake(), nil)

			require.NoError(t, p.Process(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-exclusion", Namespace: "kyverno"},
				Spec:       kyvernov2.UpdateRequestSpec{Policy: "exclusion"},
			}))

			assert.ElementsMatch(t, tt.want, client.writes)
			assert.True(t, sc.successCalled)
			assert.False(t, sc.failedCalled)
		})
	}
}

type expressionLabellingEngine struct{ labellingEngine }

func (expressionLabellingEngine) GetCompiledPolicy(string) (mpolengine.Policy, error) {
	return mpolengine.Policy{CompiledPolicy: &mpolcompiler.Policy{}}, nil
}

func TestProcess_ExcludeResourceRulesExpressionTarget(t *testing.T) {
	exclude := []admissionregistrationv1.NamedRuleWithOperations{{
		ResourceNames: []string{"protected"},
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
		},
	}}
	tests := []struct {
		name          string
		match, target []admissionregistrationv1.NamedRuleWithOperations
		want          []string
	}{
		{name: "target exclusion applies", target: exclude},
		{name: "trigger exclusion is ignored", match: exclude, want: []string{"ConfigMap|default/protected"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldLibCtx := libs.LibraryContext
			libCtx := libs.NewFakeContextProvider()
			libs.LibraryContext = libCtx
			defer func() { libs.LibraryContext = oldLibCtx }()
			require.NoError(t, libCtx.AddResource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
				unstructuredObj("v1", "ConfigMap", "default", "protected")))

			scheme := runtime.NewScheme()
			scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
			scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
			fakeClient, err := dclient.NewFakeClient(scheme,
				map[schema.GroupVersionResource]string{{Version: "v1", Resource: "configmaps"}: "ConfigMapList"},
				unstructuredObj("v1", "ConfigMap", "default", "protected"))
			require.NoError(t, err)
			fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}}))
			client := &targetTrackingClient{Interface: fakeClient}

			restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
			restMapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

			mpol := &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "exclusion"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					MatchConstraints: &admissionregistrationv1.MatchResources{ExcludeResourceRules: tt.match},
					TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
						Expression:     "resource.Get('v1', 'configmaps', 'default', 'protected')",
						MatchResources: admissionregistrationv1.MatchResources{ExcludeResourceRules: tt.target},
					},
				},
			}
			raw, err := json.Marshal(unstructuredObj("v1", "ConfigMap", "default", "trigger").Object)
			require.NoError(t, err)

			sc := &fakeStatusControl{}
			p := NewProcessor(client, fake.NewSimpleClientset(mpol), expressionLabellingEngine{}, restMapper,
				&libs.FakeContextProvider{}, sc, event.NewFake(), nil)
			require.NoError(t, p.Process(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-expression", Namespace: "kyverno"},
				Spec: kyvernov2.UpdateRequestSpec{
					Policy: "exclusion",
					Context: kyvernov2.UpdateRequestSpecContext{
						AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
							Operation: admissionv1.Delete,
							AdmissionRequest: &admissionv1.AdmissionRequest{
								Operation: admissionv1.Delete,
								OldObject: runtime.RawExtension{Raw: raw},
							},
						},
					},
				},
			}))
			assert.ElementsMatch(t, tt.want, client.writes)
			assert.False(t, sc.failedCalled)
		})
	}
}
