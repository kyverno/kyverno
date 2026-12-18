package engine

import (
	"context"
	"encoding/json"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apiserver/pkg/admission"
	auditinternal "k8s.io/apiserver/pkg/apis/audit"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/openapi"
	"k8s.io/client-go/rest"
)

func TestGetPatches(t *testing.T) {
	t.Run("returns expected patch and policies when resource is mutated", func(t *testing.T) {
		original := &unstructured.Unstructured{}
		original.Object = map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      "test-cm",
				"namespace": "default",
			},
			"data": map[string]interface{}{
				"key1": "value1",
			},
		}

		patched := original.DeepCopy()
		data := patched.Object["data"].(map[string]interface{})
		data["key2"] = "value2"

		policy := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sample-policy",
				Namespace: "default",
			},
		}

		ruleResponse := engineapi.NewRuleResponse(
			"add-key2",
			engineapi.Mutation,
			"added key2 to configmap",
			engineapi.RuleStatusPass,
			map[string]string{"source": "mutation"},
		)

		er := EngineResponse{
			Resource:        original,
			PatchedResource: patched,
			Policies: []MutatingPolicyResponse{
				{
					Policy: policy,
					Rules:  []engineapi.RuleResponse{*ruleResponse},
				},
			},
		}

		patches := er.GetPatches()

		assert.NotNil(t, patches)
		assert.Len(t, patches, 1)
		assert.Equal(t, "add", patches[0].Operation)
		assert.Equal(t, "/data/key2", patches[0].Path)
		assert.Equal(t, "value2", patches[0].Value)

		assert.Len(t, er.Policies, 1)
		assert.Equal(t, "sample-policy", er.Policies[0].Policy.GetName())
		assert.Len(t, er.Policies[0].Rules, 1)
	})

	t.Run("returns nil when jsonpatch.CreatePatch fails due to invalid input", func(t *testing.T) {
		badOriginal := &unstructured.Unstructured{}
		badOriginal.Object = map[string]interface{}{
			"key": json.RawMessage("invalid"),
		}
		badPatched := &unstructured.Unstructured{}
		badPatched.Object = map[string]interface{}{
			"key": func() {},
		}

		er := EngineResponse{
			Resource:        badOriginal,
			PatchedResource: badPatched,
		}

		patches := er.GetPatches()
		assert.Nil(t, patches)
	})

	t.Run("returns nil when Resource.MarshalJSON fails", func(t *testing.T) {
		res := &unstructured.Unstructured{}
		res.Object = map[string]interface{}{
			"noncodeable": func() {},
		}

		patched := &unstructured.Unstructured{}

		er := EngineResponse{
			Resource:        res,
			PatchedResource: patched,
		}
		patches := er.GetPatches()
		assert.Nil(t, patches)
	})

	t.Run("returns nil when PatchedResource.MarshalJSON fails", func(t *testing.T) {
		res := &unstructured.Unstructured{}

		patched := &unstructured.Unstructured{}
		patched.Object = map[string]interface{}{
			"noncodeable": func() {},
		}

		er := EngineResponse{
			Resource:        res,
			PatchedResource: patched,
		}

		patches := er.GetPatches()

		assert.Nil(t, patches)
	})
}

type mockAttributes struct{}

func (m *mockAttributes) GetName() string      { return "" }
func (m *mockAttributes) GetNamespace() string { return "default" }
func (m *mockAttributes) GetResource() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
}
func (m *mockAttributes) GetSubresource() string { return "" }
func (m *mockAttributes) GetOperation() admission.Operation {
	return admission.Create
}
func (m *mockAttributes) GetOperationOptions() runtime.Object { return nil }
func (m *mockAttributes) IsDryRun() bool                      { return false }
func (m *mockAttributes) GetObject() runtime.Object {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nginx",
			Namespace: "default",
			Labels:    map[string]string{},
		},
	}
}
func (m *mockAttributes) GetOldObject() runtime.Object { return nil }
func (m *mockAttributes) GetKind() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
}
func (m *mockAttributes) GetUserInfo() user.Info                { return &user.DefaultInfo{} }
func (m *mockAttributes) AddAnnotation(key, value string) error { return nil }
func (m *mockAttributes) AddAnnotationWithLevel(key, value string, level auditinternal.Level) error {
	return nil
}
func (m *mockAttributes) GetReinvocationContext() admission.ReinvocationContext { return nil }

var (
	mapper = meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{
			Group:   "apps",
			Version: "v1",
		},
	})

	ctx        = context.Background()
	res        = unstructured.Unstructured{}
	matcher    = matching.NewMatcher()
	nsResolver = func(ns string) *corev1.Namespace {
		return nil
	}
	predicate     = func(p policiesv1beta1.MutatingPolicyLike) bool { return true }
	typeConverter = compiler.NewStaticTypeConverterManager(openapi.NewClient(&rest.RESTClient{}))
)

type mockFailingProvider struct{}

func (m *mockFailingProvider) Fetch(ctx context.Context, mutate bool) []Policy {
	return nil
}

func (m *mockFailingProvider) MatchesMutateExisting(context.Context, admission.Attributes, *admissionv1.AdmissionRequest, *corev1.Namespace, func() (map[string]any, error)) []string {
	return nil
}

type fakeTypeConverter struct{}

func (f *fakeTypeConverter) GetTypeConverter(gvk schema.GroupVersionKind) managedfields.TypeConverter {
	return managedfields.NewDeducedTypeConverter()
}

func TestEvaluate(t *testing.T) {
	t.Run("no policies and no exceptions returns empty response without error", func(t *testing.T) {
		pols := []policiesv1beta1.MutatingPolicyLike{}
		polexs := []*policiesv1beta1.PolicyException{}

		provider, err := NewProvider(compiler.NewCompiler(), pols, polexs, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)

		assert.NoError(t, err)
		engine := NewEngine(provider, nsResolver, matcher, typeConverter, &libs.FakeContextProvider{})
		resp, err := engine.Evaluate(ctx, &mockAttributes{}, admissionv1.AdmissionRequest{}, predicate)

		assert.NotNil(t, resp)
		assert.NoError(t, err)
	})

	t.Run("provider returns an empty response", func(t *testing.T) {
		engine := NewEngine(&mockFailingProvider{}, nsResolver, matcher, typeConverter, &libs.FakeContextProvider{})
		resp, _ := engine.Evaluate(ctx, &mockAttributes{}, admissionv1.AdmissionRequest{}, predicate)
		assert.Equal(t, EngineResponse{}, resp)
	})

	t.Run("successful match and mutation with mutateExisting enabled", func(t *testing.T) {
		mutateExisting := true
		mpol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "add-label",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
						Enabled: &mutateExisting,
					},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{"CREATE"},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						},
					},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{
					{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{metadata: Object.metadata{labels: {"env": "test"}}}`,
						},
					},
				},
			},
		}

		pols := []policiesv1beta1.MutatingPolicyLike{mpol}

		provider, err := NewProvider(compiler.NewCompiler(), pols, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)

		assert.NoError(t, err)
		engine := NewEngine(
			provider,
			func(ns string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
			}, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})
		resp, err := engine.Evaluate(ctx, &mockAttributes{}, admissionv1.AdmissionRequest{}, predicate)

		assert.NotNil(t, resp)
		assert.NoError(t, err)
	})

	t.Run("audit annotations surface as rule response properties", func(t *testing.T) {
		mutateExisting := true
		mpol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "add-label-with-annotations",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
						Enabled: &mutateExisting,
					},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{"CREATE"},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						},
					},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{
					{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{metadata: Object.metadata{labels: {"env": "test"}}}`,
						},
					},
				},
				AuditAnnotations: []admissionregistrationv1.AuditAnnotation{
					{Key: "resource-name", ValueExpression: `'name/' + object.metadata.name`},
					{Key: "empty-omitted", ValueExpression: `''`},
				},
			},
		}

		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		assert.NoError(t, err)
		engine := NewEngine(
			provider,
			func(ns string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
			}, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})
		resp, err := engine.Evaluate(ctx, &mockAttributes{}, admissionv1.AdmissionRequest{}, predicate)

		assert.NoError(t, err)
		if assert.Len(t, resp.Policies, 1) && assert.Len(t, resp.Policies[0].Rules, 1) {
			rule := resp.Policies[0].Rules[0]
			assert.Equal(t, engineapi.RuleStatusPass, rule.Status())
			assert.Equal(t, map[string]string{"resource-name": "name/nginx"}, rule.Properties())
		}
	})

	t.Run("matches target constraints with trigger variables", func(t *testing.T) {
		mutateExisting := true
		mpol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "different-trigger-target"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &mutateExisting},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups: []string{"apps"}, APIVersions: []string{"v1"}, Resources: []string{"deployments"},
							},
						},
					}},
				},
				Variables: []admissionregistrationv1.Variable{{Name: "triggerName", Expression: "request.name"}},
				TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
					MatchResources: admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
								Rule: admissionregistrationv1.Rule{
									APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"},
								},
							},
						}},
					},
				},
				TargetMatchConditions: []admissionregistrationv1.MatchCondition{{
					Name: "trigger-and-target", Expression: `variables.triggerName == "trigger" && object.metadata.name == "target"`,
				}},
				Mutations: []admissionregistrationv1alpha1.Mutation{{
					PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
					ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
						Expression: `Object{metadata: Object.metadata{labels: {"mutated": "true"}}}`,
					},
				}},
			},
		}
		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		if !assert.NoError(t, err) {
			return
		}
		target := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "target", "namespace": "default"},
		}}
		attr := admission.NewAttributesRecord(
			target, nil, schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			"default", "target", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			"", admission.Update, nil, false, &user.DefaultInfo{},
		)
		request := admissionv1.AdmissionRequest{Operation: admissionv1.Update, Name: "trigger", Namespace: "default"}
		eng := NewEngine(provider, nsResolver, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})

		response, err := eng.Evaluate(ctx, attr, request, predicate)

		assert.NoError(t, err)
		if assert.NotNil(t, response.PatchedResource) {
			assert.Equal(t, "true", response.PatchedResource.GetLabels()["mutated"])
		}
	})

	t.Run("matches expression-only target constraints with a target kind different from the trigger", func(t *testing.T) {
		mutateExisting := true
		mpol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "expression-only-target"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &mutateExisting},
				},
				// The trigger's matchConstraints only cover deployments; the target
				// resolved via the expression below is a ConfigMap. Because
				// targetMatchConstraints has no resourceRules of its own, the
				// matcher gate must not fall back to the trigger's matchConstraints
				// (a different kind) or the target would be rejected before its
				// targetMatchConditions ever run.
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups: []string{"apps"}, APIVersions: []string{"v1"}, Resources: []string{"deployments"},
							},
						},
					}},
				},
				TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
					Expression: `resource.get("v1", "configmaps", "default", "target")`,
				},
				TargetMatchConditions: []admissionregistrationv1.MatchCondition{{
					Name: "target-name", Expression: `object.metadata.name == "target"`,
				}},
				Mutations: []admissionregistrationv1alpha1.Mutation{{
					PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
					ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
						Expression: `Object{metadata: Object.metadata{labels: {"mutated": "true"}}}`,
					},
				}},
			},
		}
		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		if !assert.NoError(t, err) {
			return
		}
		target := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "target", "namespace": "default"},
		}}
		attr := admission.NewAttributesRecord(
			target, nil, schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			"default", "target", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			"", admission.Update, nil, false, &user.DefaultInfo{},
		)
		request := admissionv1.AdmissionRequest{Operation: admissionv1.Update, Name: "target", Namespace: "default"}
		eng := NewEngine(provider, nsResolver, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})

		response, err := eng.Evaluate(ctx, attr, request, predicate)

		assert.NoError(t, err)
		if assert.NotNil(t, response.PatchedResource) {
			assert.Equal(t, "true", response.PatchedResource.GetLabels()["mutated"])
		}
	})

	t.Run("respects matchConditions during background mutateExisting evaluation when no explicit target is defined", func(t *testing.T) {
		mutateExisting := true
		newPolicy := func() *policiesv1beta1.MutatingPolicy {
			return &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "conditional-mutate-existing"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
						MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &mutateExisting},
					},
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
								Rule: admissionregistrationv1.Rule{
									APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"},
								},
							},
						}},
					},
					MatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "require-enabled-annotation",
						Expression: `object.metadata.?annotations[?'enabled'].orValue('false') == 'true'`,
					}},
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{metadata: Object.metadata{labels: {"mutated": "true"}}}`,
						},
					}},
				},
			}
		}

		newAttr := func(annotations map[string]interface{}) admission.Attributes {
			metadata := map[string]interface{}{"name": "cm", "namespace": "default"}
			if annotations != nil {
				metadata["annotations"] = annotations
			}
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata,
			}}
			return admission.NewAttributesRecord(
				obj, nil, schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
				"default", "cm", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
				"", admission.Update, nil, false, &user.DefaultInfo{},
			)
		}
		nsResolver := func(ns string) *corev1.Namespace {
			return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		}
		req := admissionv1.AdmissionRequest{Operation: admissionv1.Update, Namespace: "default", Name: "cm"}

		// The resource does not satisfy spec.matchConditions: mutateExisting/background
		// evaluation must skip it just like admission-time evaluation would.
		providerSkip, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{newPolicy()}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		if !assert.NoError(t, err) {
			return
		}
		engSkip := NewEngine(providerSkip, nsResolver, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})
		respSkip, err := engSkip.Evaluate(ctx, newAttr(nil), req, predicate)
		assert.NoError(t, err)
		assert.Nil(t, respSkip.PatchedResource, "matchConditions should have excluded this resource from mutateExisting")

		// The resource satisfies spec.matchConditions: it should be mutated.
		providerMatch, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{newPolicy()}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		if !assert.NoError(t, err) {
			return
		}
		engMatch := NewEngine(providerMatch, nsResolver, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})
		respMatch, err := engMatch.Evaluate(ctx, newAttr(map[string]interface{}{"enabled": "true"}), req, predicate)
		assert.NoError(t, err)
		if assert.NotNil(t, respMatch.PatchedResource) {
			assert.Equal(t, "true", respMatch.PatchedResource.GetLabels()["mutated"])
		}
	})

	t.Run("multiple policies chain mutations correctly in Evaluate", func(t *testing.T) {
		mutateExisting := true
		mpol1 := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "add-label-env",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
						Enabled: &mutateExisting,
					},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{"CREATE"},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						},
					},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{
					{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{metadata: Object.metadata{labels: {"env": "staging"}}}`,
						},
					},
				},
			},
		}

		mpol2 := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "add-label-team",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
						Enabled: &mutateExisting,
					},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{"CREATE"},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						},
					},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{
					{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{metadata: Object.metadata{labels: {"team": "backend"}}}`,
						},
					},
				},
			},
		}

		pols := []policiesv1beta1.MutatingPolicyLike{mpol1, mpol2}

		provider, err := NewProvider(compiler.NewCompiler(), pols, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		assert.NoError(t, err)

		engine := NewEngine(
			provider,
			func(ns string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
			}, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})

		resp, err := engine.Evaluate(ctx, &mockAttributes{}, admissionv1.AdmissionRequest{}, predicate)

		assert.NoError(t, err)
		assert.NotNil(t, resp)
		assert.NotNil(t, resp.PatchedResource)
		assert.Len(t, resp.Policies, 2)

		// Verify that both mutations were applied (chained correctly)
		labels, found, _ := unstructured.NestedMap(resp.PatchedResource.Object, "metadata", "labels")
		assert.True(t, found, "expected labels to be present in patched resource")
		assert.Equal(t, "staging", labels["env"], "first policy mutation should be present")
		assert.Equal(t, "backend", labels["team"], "second policy mutation should be present")
	})

	t.Run("nil predicate evaluates and chains multiple matching policies", func(t *testing.T) {
		mutateExisting := true
		mpol1 := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "nil-pred-label-env",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
						Enabled: &mutateExisting,
					},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{"CREATE"},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						},
					},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{
					{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{metadata: Object.metadata{labels: {"env": "staging"}}}`,
						},
					},
				},
			},
		}

		mpol2 := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "nil-pred-label-team",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
						Enabled: &mutateExisting,
					},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{"CREATE"},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						},
					},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{
					{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{metadata: Object.metadata{labels: {"team": "backend"}}}`,
						},
					},
				},
			},
		}

		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol1, mpol2}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		assert.NoError(t, err)

		engine := NewEngine(
			provider,
			func(ns string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
			}, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})

		// Pass nil predicate: all matching policies must evaluate and chain mutations
		resp, err := engine.Evaluate(ctx, &mockAttributes{}, admissionv1.AdmissionRequest{}, nil)

		assert.NoError(t, err)
		assert.NotNil(t, resp)
		assert.NotNil(t, resp.PatchedResource)
		assert.Len(t, resp.Policies, 2)

		labels, found, _ := unstructured.NestedMap(resp.PatchedResource.Object, "metadata", "labels")
		assert.True(t, found)
		assert.Equal(t, "staging", labels["env"], "first policy mutation should be present")
		assert.Equal(t, "backend", labels["team"], "second policy mutation should be present")
	})

	t.Run("predicate rejects first matching policy and evaluates second", func(t *testing.T) {
		mutateExisting := true
		mpol1 := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "rejected-policy",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
						Enabled: &mutateExisting,
					},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{"CREATE"},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						},
					},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{
					{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{metadata: Object.metadata{labels: {"rejected": "true"}}}`,
						},
					},
				},
			},
		}

		mpol2 := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "accepted-policy",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
						Enabled: &mutateExisting,
					},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{"CREATE"},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						},
					},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{
					{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{metadata: Object.metadata{labels: {"accepted": "true"}}}`,
						},
					},
				},
			},
		}

		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol1, mpol2}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		assert.NoError(t, err)

		engine := NewEngine(
			provider,
			func(ns string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
			}, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})

		// Predicate filters out mpol1 and accepts mpol2
		resp, err := engine.Evaluate(ctx, &mockAttributes{}, admissionv1.AdmissionRequest{}, func(p policiesv1beta1.MutatingPolicyLike) bool {
			return p.GetName() == "accepted-policy"
		})

		assert.NoError(t, err)
		assert.NotNil(t, resp)
		assert.NotNil(t, resp.PatchedResource)
		assert.Len(t, resp.Policies, 1)
		assert.Equal(t, "accepted-policy", resp.Policies[0].Policy.GetName())

		labels, found, _ := unstructured.NestedMap(resp.PatchedResource.Object, "metadata", "labels")
		assert.True(t, found)
		assert.Equal(t, "true", labels["accepted"])
		assert.NotContains(t, labels, "rejected", "rejected policy mutation should not be present")
	})

	t.Run("resolves namespaceObject from the target, not the trigger request", func(t *testing.T) {
		mutateExisting := true
		mpol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "copy-namespace-team"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &mutateExisting},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups: []string{"apps"}, APIVersions: []string{"v1"}, Resources: []string{"deployments"},
							},
						},
					}},
				},
				TargetMatchConstraints: &policiesv1beta1.TargetMatchConstraints{
					MatchResources: admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
								Rule: admissionregistrationv1.Rule{
									APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"},
								},
							},
						}},
					},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{{
					PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
					ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
						Expression: `Object{metadata: Object.metadata{labels: {"team": namespaceObject.metadata.labels["team"]}}}`,
					},
				}},
			},
		}
		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		if !assert.NoError(t, err) {
			return
		}
		var resolved []string
		resolver := func(ns string) *corev1.Namespace {
			resolved = append(resolved, ns)
			return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{"team": ns}}}
		}
		// The trigger is in "platform", the target in "payments".
		target := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "target", "namespace": "payments"},
		}}
		attr := admission.NewAttributesRecord(
			target, nil, schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			"payments", "target", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			"", admission.Update, nil, false, &user.DefaultInfo{},
		)
		request := admissionv1.AdmissionRequest{Operation: admissionv1.Create, Name: "trigger", Namespace: "platform"}
		eng := NewEngine(provider, resolver, matcher, &fakeTypeConverter{}, &libs.FakeContextProvider{})

		response, err := eng.Evaluate(ctx, attr, request, predicate)

		assert.NoError(t, err)
		assert.Equal(t, []string{"payments"}, resolved)
		if assert.Len(t, response.Policies, 1) && assert.Len(t, response.Policies[0].Rules, 1) {
			rule := response.Policies[0].Rules[0]
			assert.Equal(t, engineapi.RuleStatusPass, rule.Status(), rule.Message())
		}
		if assert.NotNil(t, response.PatchedResource) {
			assert.Equal(t, "payments", response.PatchedResource.GetLabels()["team"])
		}
	})

	t.Run("leaves namespaceObject null for cluster-scoped targets", func(t *testing.T) {
		mutateExisting := true
		mpol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-scoped-target"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &mutateExisting},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
							Rule: admissionregistrationv1.Rule{
								APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"},
							},
						},
					}},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{{
					PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
					ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
						Expression: `Object{metadata: Object.metadata{labels: {"has-namespace-object": string(namespaceObject != null)}}}`,
					},
				}},
			},
		}
		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		if !assert.NoError(t, err) {
			return
		}
		var resolved []string
		resolver := func(ns string) *corev1.Namespace {
			resolved = append(resolved, ns)
			return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		}
		target := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]interface{}{"name": "payments"},
		}}
		attr := admission.NewAttributesRecord(
			target, nil, schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"},
			"", "payments", schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
			"", admission.Update, nil, false, &user.DefaultInfo{},
		)
		eng := NewEngine(provider, resolver, nil, &fakeTypeConverter{}, &libs.FakeContextProvider{})

		response, err := eng.Evaluate(ctx, attr, admissionv1.AdmissionRequest{Operation: admissionv1.Update}, predicate)

		assert.NoError(t, err)
		assert.Empty(t, resolved)
		if assert.NotNil(t, response.PatchedResource) {
			assert.Equal(t, "false", response.PatchedResource.GetLabels()["has-namespace-object"])
		}
	})
}

func TestHandle(t *testing.T) {
	tests := []struct {
		name           string
		policies       []policiesv1beta1.MutatingPolicyLike
		requestObject  string
		kind           string
		matchNamespace string
		predicate      Predicate
		expectPolicies int
		expectPatched  bool
		expectLabel    string
		expectLabels   map[string]string // for multiple label checks
	}{
		{
			name: "Successful match and mutation",
			policies: []policiesv1beta1.MutatingPolicyLike{
				&policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name: "add-label",
					},
					Spec: policiesv1beta1.MutatingPolicySpec{
						MatchConstraints: &admissionregistrationv1.MatchResources{
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{"CREATE"},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{"apps"},
											APIVersions: []string{"v1"},
											Resources:   []string{"deployments"},
										},
									},
								},
							},
						},
						Mutations: []admissionregistrationv1alpha1.Mutation{
							{
								PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
								ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
									Expression: `Object{metadata: Object.metadata{labels: {"env": "test"}}}`,
								},
							},
						},
					},
				},
			},
			requestObject:  `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"nginx","namespace":"default"}}`,
			kind:           "Deployment",
			matchNamespace: "default",
			predicate:      func(p policiesv1beta1.MutatingPolicyLike) bool { return true },
			expectPolicies: 1,
			expectPatched:  true,
			expectLabel:    "test",
		},
		{
			name: "predicate returns false",
			policies: []policiesv1beta1.MutatingPolicyLike{
				&policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "skip-policy"},
					Spec:       policiesv1beta1.MutatingPolicySpec{},
				},
			},
			requestObject:  `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"nginx","namespace":"default"}}`,
			kind:           "Deployment",
			matchNamespace: "default",
			predicate:      func(p policiesv1beta1.MutatingPolicyLike) bool { return false },
			expectPolicies: 0,
			expectPatched:  false,
		},
		{
			name: "no mutation specified",
			policies: []policiesv1beta1.MutatingPolicyLike{
				&policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "no-mutation"},
					Spec: policiesv1beta1.MutatingPolicySpec{
						MatchConstraints: &admissionregistrationv1.MatchResources{
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									ResourceNames: []string{"Deployment"},
								},
							},
						},
					},
				},
			},
			requestObject:  `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"nginx","namespace":"default"}}`,
			kind:           "Deployment",
			matchNamespace: "default",
			predicate:      func(p policiesv1beta1.MutatingPolicyLike) bool { return true },
			expectPolicies: 1,
			expectPatched:  false,
		},
		{
			name: "Multiple policies chain mutations correctly",
			policies: []policiesv1beta1.MutatingPolicyLike{
				&policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name: "add-label-env",
					},
					Spec: policiesv1beta1.MutatingPolicySpec{
						MatchConstraints: &admissionregistrationv1.MatchResources{
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{"CREATE"},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{"apps"},
											APIVersions: []string{"v1"},
											Resources:   []string{"deployments"},
										},
									},
								},
							},
						},
						Mutations: []admissionregistrationv1alpha1.Mutation{
							{
								PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
								ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
									Expression: `Object{metadata: Object.metadata{labels: {"env": "production"}}}`,
								},
							},
						},
					},
				},
				&policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name: "add-label-team",
					},
					Spec: policiesv1beta1.MutatingPolicySpec{
						MatchConstraints: &admissionregistrationv1.MatchResources{
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{"CREATE"},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{"apps"},
											APIVersions: []string{"v1"},
											Resources:   []string{"deployments"},
										},
									},
								},
							},
						},
						Mutations: []admissionregistrationv1alpha1.Mutation{
							{
								PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
								ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
									Expression: `Object{metadata: Object.metadata{labels: {"team": "platform"}}}`,
								},
							},
						},
					},
				},
				&policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name: "add-label-version",
					},
					Spec: policiesv1beta1.MutatingPolicySpec{
						MatchConstraints: &admissionregistrationv1.MatchResources{
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{"CREATE"},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{"apps"},
											APIVersions: []string{"v1"},
											Resources:   []string{"deployments"},
										},
									},
								},
							},
						},
						Mutations: []admissionregistrationv1alpha1.Mutation{
							{
								PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
								ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
									Expression: `Object{metadata: Object.metadata{labels: {"version": "v1"}}}`,
								},
							},
						},
					},
				},
			},
			requestObject:  `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"nginx","namespace":"default"}}`,
			kind:           "Deployment",
			matchNamespace: "default",
			predicate:      func(p policiesv1beta1.MutatingPolicyLike) bool { return true },
			expectPolicies: 3,
			expectPatched:  true,
			expectLabels: map[string]string{
				"env":     "production",
				"team":    "platform",
				"version": "v1",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Compile policies
			provider, err := NewProvider(
				compiler.NewCompiler(),
				tc.policies,
				nil,
				libs.NewFakeContextProvider(),
				engine.ExceptionScopeAll)
			assert.NoError(t, err)

			// Create engine
			eng := NewEngine(
				provider,
				func(ns string) *corev1.Namespace {
					return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
				},
				matching.NewMatcher(),
				&fakeTypeConverter{},
				&libs.FakeContextProvider{},
			)

			dryRun := true

			// Prepare admission request
			req := engine.EngineRequest{
				Request: admissionv1.AdmissionRequest{
					Kind:      metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: tc.kind},
					Resource:  metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
					Namespace: tc.matchNamespace,
					Name:      "nginx",
					Operation: admissionv1.Create,
					Object: runtime.RawExtension{
						Raw: []byte(tc.requestObject),
					},
					OldObject: runtime.RawExtension{
						Raw: []byte(tc.requestObject),
					},
					DryRun: &dryRun,
				},
			}

			// Run Handle
			resp, err := eng.Handle(context.Background(), req, tc.predicate)
			assert.NoError(t, err)

			// Assertions
			assert.Len(t, resp.Policies, tc.expectPolicies)

			if tc.expectPatched {
				assert.NotNil(t, resp.PatchedResource)

				if tc.expectLabel != "" {
					labels, found, _ := unstructured.NestedMap(resp.PatchedResource.Object, "metadata", "labels")
					assert.True(t, found)
					assert.Equal(t, tc.expectLabel, labels["env"])
				}
				if tc.expectLabels != nil {
					labels, found, _ := unstructured.NestedMap(resp.PatchedResource.Object, "metadata", "labels")
					assert.True(t, found, "expected labels to be present in patched resource")
					for key, expectedValue := range tc.expectLabels {
						assert.Equal(t, expectedValue, labels[key], "label %s should have value %s", key, expectedValue)
					}
				}
			} else {
				assert.Nil(t, resp.PatchedResource)
			}
		})
	}
}

func TestMatchedMutateExistingPolicies(t *testing.T) {
	t.Run("valid object raw", func(t *testing.T) {
		dryRun := true
		req := engine.EngineRequest{
			Request: admissionv1.AdmissionRequest{
				Kind:      metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
				Resource:  metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
				Namespace: "default",
				Name:      "test-deploy",
				Operation: admissionv1.Create,
				Object: runtime.RawExtension{
					Raw: []byte(`{"apiVersion":"apps/v1","kind":"Deployment"}`),
				},
				OldObject: runtime.RawExtension{
					Raw: []byte(`{"apiVersion":"apps/v1","kind":"Deployment"}`),
				},
				DryRun: &dryRun,
			},
		}

		pols := []policiesv1beta1.MutatingPolicyLike{}
		polexs := []*policiesv1beta1.PolicyException{}

		provider, _ := NewProvider(compiler.NewCompiler(), pols, polexs, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)

		eng := NewEngine(provider, nsResolver, matcher, typeConverter, &libs.FakeContextProvider{})

		resp := eng.MatchedMutateExistingPolicies(ctx, req)

		assert.NotNil(t, resp)
	})

	t.Run("invalid object raw", func(t *testing.T) {
		dryRun := true
		req := engine.EngineRequest{
			Request: admissionv1.AdmissionRequest{
				Kind:      metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
				Resource:  metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
				Namespace: "default",
				Name:      "test-deploy",
				Operation: admissionv1.Create,
				Object: runtime.RawExtension{
					Raw: []byte(`{invalid-json}`),
				},
				DryRun: &dryRun,
			},
		}

		pols := []policiesv1beta1.MutatingPolicyLike{}
		polexs := []*policiesv1beta1.PolicyException{}
		provider, _ := NewProvider(compiler.NewCompiler(), pols, polexs, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)

		eng := NewEngine(provider, nsResolver, matcher, typeConverter, &libs.FakeContextProvider{})

		resp := eng.MatchedMutateExistingPolicies(ctx, req)

		assert.Nil(t, resp)
	})

	t.Run("negative objectSelector excludes matching resource on CREATE", func(t *testing.T) {
		trueBool := true
		policy := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: "mutate-existing-policy",
			},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{
						Enabled: &trueBool,
					},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{"CREATE"},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{""},
									APIVersions: []string{"v1"},
									Resources:   []string{"configmaps"},
								},
							},
						},
					},
					ObjectSelector: &metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "skip",
								Operator: metav1.LabelSelectorOpNotIn,
								Values:   []string{"true"},
							},
						},
					},
				},
			},
		}

		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{policy}, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
		assert.NoError(t, err)

		eng := NewEngine(provider, nsResolver, matcher, typeConverter, &libs.FakeContextProvider{})

		// Request for opted-out configmap with skip="true"
		optedOutReq := engine.EngineRequest{
			Request: admissionv1.AdmissionRequest{
				Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
				Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
				Namespace: "default",
				Name:      "opted-out",
				Operation: admissionv1.Create,
				Object: runtime.RawExtension{
					Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"opted-out","namespace":"default","labels":{"skip":"true"}}}`),
				},
			},
		}
		matchedOptedOut := eng.MatchedMutateExistingPolicies(ctx, optedOutReq)
		assert.Empty(t, matchedOptedOut)

		// Request for selected configmap without skip label
		selectedReq := engine.EngineRequest{
			Request: admissionv1.AdmissionRequest{
				Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
				Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
				Namespace: "default",
				Name:      "selected",
				Operation: admissionv1.Create,
				Object: runtime.RawExtension{
					Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"selected","namespace":"default"}}`),
				},
			},
		}
		matchedSelected := eng.MatchedMutateExistingPolicies(ctx, selectedReq)
		assert.Contains(t, matchedSelected, "mutate-existing-policy")
	})
}

func TestHandle_NegativeObjectSelectorOnCreate(t *testing.T) {
	cases := []struct {
		name        string
		policyName  string
		requirement metav1.LabelSelectorRequirement
		objName     string
		rawObj      []byte
		wantRules   int
		wantPatched bool
	}{
		{
			name:       "resource with skip=true is excluded on CREATE",
			policyName: "skip-opted-out",
			requirement: metav1.LabelSelectorRequirement{
				Key:      "skip",
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"true"},
			},
			objName:     "opted-out",
			rawObj:      []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"opted-out","namespace":"default","labels":{"skip":"true"}}}`),
			wantRules:   0,
			wantPatched: false,
		},
		{
			name:       "resource without skip label is matched and mutated on CREATE",
			policyName: "skip-opted-out",
			requirement: metav1.LabelSelectorRequirement{
				Key:      "skip",
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"true"},
			},
			objName:     "selected",
			rawObj:      []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"selected","namespace":"default"}}`),
			wantRules:   1,
			wantPatched: true,
		},
		{
			name:       "resource with skip=true is excluded with DoesNotExist on CREATE",
			policyName: "skip-opted-out-dne",
			requirement: metav1.LabelSelectorRequirement{
				Key:      "skip",
				Operator: metav1.LabelSelectorOpDoesNotExist,
			},
			objName:     "opted-out",
			rawObj:      []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"opted-out","namespace":"default","labels":{"skip":"true"}}}`),
			wantRules:   0,
			wantPatched: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: tc.policyName,
				},
				Spec: policiesv1beta1.MutatingPolicySpec{
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
							{
								RuleWithOperations: admissionregistrationv1.RuleWithOperations{
									Operations: []admissionregistrationv1.OperationType{"CREATE"},
									Rule: admissionregistrationv1.Rule{
										APIGroups:   []string{""},
										APIVersions: []string{"v1"},
										Resources:   []string{"configmaps"},
									},
								},
							},
						},
						ObjectSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{tc.requirement},
						},
					},
					Mutations: []admissionregistrationv1alpha1.Mutation{
						{
							PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
								Expression: `Object{metadata: Object.metadata{labels: {"mutated": "true"}}}`,
							},
						},
					},
				},
			}

			provider, err := NewProvider(
				compiler.NewCompiler(),
				[]policiesv1beta1.MutatingPolicyLike{policy},
				nil,
				libs.NewFakeContextProvider(),
				engine.ExceptionScopeAll,
			)
			assert.NoError(t, err)

			eng := NewEngine(
				provider,
				func(ns string) *corev1.Namespace {
					return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
				},
				matching.NewMatcher(),
				&fakeTypeConverter{},
				&libs.FakeContextProvider{},
			)

			req := engine.EngineRequest{
				Request: admissionv1.AdmissionRequest{
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
					Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
					Namespace: "default",
					Name:      tc.objName,
					Operation: admissionv1.Create,
					Object: runtime.RawExtension{
						Raw: tc.rawObj,
					},
				},
			}

			resp, err := eng.Handle(context.Background(), req, nil)
			assert.NoError(t, err)
			assert.Len(t, resp.Policies, 1)
			assert.Len(t, resp.Policies[0].Rules, tc.wantRules)
			if tc.wantPatched {
				assert.Equal(t, engineapi.RuleStatusPass, resp.Policies[0].Rules[0].Status())
				assert.NotNil(t, resp.PatchedResource)
				labels, found, _ := unstructured.NestedMap(resp.PatchedResource.Object, "metadata", "labels")
				assert.True(t, found)
				assert.Equal(t, "true", labels["mutated"])
			} else {
				assert.Nil(t, resp.PatchedResource)
			}
		})
	}
}
