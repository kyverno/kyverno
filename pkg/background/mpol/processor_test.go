package mpol

import (
	"context"
	"errors"
	"testing"

	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/event"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
)

type fakeContext struct{}

func (f *fakeContext) GenerateResources(string, []map[string]any) error        { return nil }
func (f *fakeContext) GetGlobalReference(name, projection string) (any, error) { return name, nil }
func (f *fakeContext) GetImageData(image string) (map[string]any, error) {
	return map[string]any{"test": image}, nil
}
func (f *fakeContext) GetResource(apiVersion, resource, namespace, name string) (*unstructured.Unstructured, error) {
	return &unstructured.Unstructured{}, nil
}
func (f *fakeContext) ListResources(apiVersion, resource, namespace string) (*unstructured.UnstructuredList, error) {
	return &unstructured.UnstructuredList{}, nil
}
func (f *fakeContext) GetGeneratedResources() []*unstructured.Unstructured { return nil }
func (f *fakeContext) PostResource(apiVersion, resource, namespace string, data map[string]any) (*unstructured.Unstructured, error) {
	return &unstructured.Unstructured{}, nil
}
func (f *fakeContext) ClearGeneratedResources() {}
func (f *fakeContext) SetGenerateContext(polName, triggerName, triggerNamespace, triggerAPIVersion, triggerGroup, triggerKind, triggerUID string, restoreCache bool) {
	panic("not implemented")
}

var (
	kyvernoClient = versioned.Clientset{}
	client        = dclient.NewEmptyFakeClient()
	eng           = mpolengine.NewEngine(nil, nil, nil, nil, nil)
	mapper        = meta.NewDefaultRESTMapper([]schema.GroupVersion{{
		Group:   "kyverno.io",
		Version: "v1",
	}})
	ctx           = &fakeContext{}
	statusControl = common.NewStatusControl(&kyvernoClient, nil)
	reportsConfig = reportutils.NewReportingConfig([]string{})
)

type fakeStatusControl struct {
	failedCalled  bool
	successCalled bool
}

func (f *fakeStatusControl) Failed(name, msg string, genResources []kyvernov1.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	f.failedCalled = true
	return &kyvernov2.UpdateRequest{}, nil
}
func (f *fakeStatusControl) Success(name string, genResources []kyvernov1.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	f.successCalled = true
	return &kyvernov2.UpdateRequest{}, nil
}
func (f *fakeStatusControl) Skip(name string, genResources []kyvernov1.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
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
	return mpolengine.Policy{}, nil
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
		event.NewFake())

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
		&policiesv1alpha1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "mypol",
			},
			Spec: policiesv1alpha1.MutatingPolicySpec{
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

	result := collectGVK(dclient.NewEmptyFakeClient(), mapper, m, "")

	assert.Contains(t, result, "*")
	assert.Equal(t, 1, len(result["*"]))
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
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	kyvernoClient := fake.NewSimpleClientset(
		&policiesv1alpha1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "remove-a"},
			Spec: policiesv1alpha1.MutatingPolicySpec{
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
	p := NewProcessor(client, kyvernoClient, eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake())
	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-remove-a", Namespace: "kyverno"},
		Spec: kyvernov2.UpdateRequestSpec{
			Policy: "remove-a",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{AdmissionRequest: &admissionv1.AdmissionRequest{}},
			},
		},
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
