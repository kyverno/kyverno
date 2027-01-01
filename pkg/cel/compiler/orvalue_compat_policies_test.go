package compiler_test

import (
	"context"
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	dpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/dpol/compiler"
	gpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/gpol/compiler"
	mpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	vpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apiserver/pkg/admission"
	auditinternal "k8s.io/apiserver/pkg/apis/audit"
	"k8s.io/apiserver/pkg/authentication/user"
)

type testAttr struct {
	obj *unstructured.Unstructured
}

func (a *testAttr) GetName() string      { return a.obj.GetName() }
func (a *testAttr) GetNamespace() string { return a.obj.GetNamespace() }
func (a *testAttr) GetResource() schema.GroupVersionResource {
	return corev1.SchemeGroupVersion.WithResource("pods")
}
func (a *testAttr) GetSubresource() string              { return "" }
func (a *testAttr) GetOperation() admission.Operation   { return admission.Create }
func (a *testAttr) GetOperationOptions() runtime.Object { return nil }
func (a *testAttr) IsDryRun() bool                      { return false }
func (a *testAttr) GetObject() runtime.Object           { return a.obj }
func (a *testAttr) GetOldObject() runtime.Object        { return nil }
func (a *testAttr) GetKind() schema.GroupVersionKind {
	return corev1.SchemeGroupVersion.WithKind("Pod")
}
func (a *testAttr) GetUserInfo() user.Info             { return &user.DefaultInfo{} }
func (a *testAttr) AddAnnotation(string, string) error { return nil }
func (a *testAttr) AddAnnotationWithLevel(string, string, auditinternal.Level) error {
	return nil
}
func (a *testAttr) GetReinvocationContext() admission.ReinvocationContext { return nil }

type fakeTypeConverterManager struct{}

func (f *fakeTypeConverterManager) GetTypeConverter(_ schema.GroupVersionKind) managedfields.TypeConverter {
	return managedfields.NewDeducedTypeConverter()
}

func TestOrValueCompat_AllPolicyCompilers(t *testing.T) {
	ctx := context.Background()
	pod := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "web-1",
				"namespace": "default",
				"labels":    map[string]any{"app": "web"},
				"count":     int64(7),
			},
			"spec": map[string]any{
				"securityContext": map[string]any{
					"runAsNonRoot": true,
				},
			},
		},
	}

	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "ValidatingPolicy compiles and evaluates top-level bool/string orValue and rejects mismatches",
			run: func(t *testing.T) {
				pol := &policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "vpol-orvalue"},
					Spec: policiesv1beta1.ValidatingPolicySpec{
						MatchConditions: []admissionregistrationv1.MatchCondition{{
							Name:       "has-name-or-gen",
							Expression: `object.metadata.?name.orValue(object.metadata.generateName) == "web-1"`,
						}},
						Validations: []admissionregistrationv1.Validation{
							{
								Expression:        `object.spec.?securityContext.?runAsNonRoot.orValue(false)`,
								MessageExpression: `object.metadata.?name.orValue("unnamed")`,
							},
							{
								Expression: `!request.?dryRun.orValue(false)`,
							},
							{
								Expression: `object.metadata.?count.orValue('missing') + 1 == 8`,
							},
						},
					},
				}
				compiled, errs := vpolcompiler.NewCompiler().Compile(pol, nil)
				require.Empty(t, errs)

				res, err := compiled.Evaluate(ctx, nil, &testAttr{obj: pod}, &admissionv1.AdmissionRequest{}, nil, nil, libs.NewFakeContextProvider())
				require.NoError(t, err)
				require.NotNil(t, res)
				assert.True(t, res.Result)

				fallbackPod := pod.DeepCopy()
				delete(fallbackPod.Object["metadata"].(map[string]any), "name")
				fallbackPod.Object["metadata"].(map[string]any)["generateName"] = "web-1"
				delete(fallbackPod.Object["spec"].(map[string]any), "securityContext")
				failRes, err := compiled.Evaluate(ctx, nil, &testAttr{obj: fallbackPod}, &admissionv1.AdmissionRequest{}, nil, nil, libs.NewFakeContextProvider())
				require.NoError(t, err)
				require.NotNil(t, failRes)
				assert.False(t, failRes.Result)
				assert.Equal(t, "unnamed", failRes.Message)

				badPol := &policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "vpol-bad-orvalue"},
					Spec: policiesv1beta1.ValidatingPolicySpec{
						Validations: []admissionregistrationv1.Validation{{
							Expression: `"hello".orValue(false)`,
						}},
					},
				}
				_, badErrs := vpolcompiler.NewCompiler().Compile(badPol, nil)
				require.NotEmpty(t, badErrs)
				assert.Contains(t, badErrs.ToAggregate().Error(), "found no matching overload for 'orValue'")

				badFallbackPol := &policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "vpol-bad-dyn-fallback"},
					Spec: policiesv1beta1.ValidatingPolicySpec{
						Validations: []admissionregistrationv1.Validation{{
							Expression: `object.spec.?securityContext.?runAsNonRoot.orValue(123)`,
						}},
					},
				}
				_, badFallbackErrs := vpolcompiler.NewCompiler().Compile(badFallbackPol, nil)
				require.NotEmpty(t, badFallbackErrs)
				assert.Contains(t, badFallbackErrs.ToAggregate().Error(), "output is expected to be of type bool")

				badDynPol := &policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "vpol-bad-plain-dyn"},
					Spec: policiesv1beta1.ValidatingPolicySpec{
						Validations: []admissionregistrationv1.Validation{{
							Expression: `object.metadata.name`,
						}},
					},
				}
				_, badDynErrs := vpolcompiler.NewCompiler().Compile(badDynPol, nil)
				require.NotEmpty(t, badDynErrs)
				assert.Contains(t, badDynErrs.ToAggregate().Error(), "output is expected to be of type bool")
			},
		},
		{
			name: "MutatingPolicy K8s and JSON modes compile and execute observable mutations with orValue",
			run: func(t *testing.T) {
				pol := &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "mpol-orvalue"},
					Spec: policiesv1beta1.MutatingPolicySpec{
						MatchConditions: []admissionregistrationv1.MatchCondition{{
							Name:       "name-or-gen",
							Expression: `object.metadata.?name.orValue(object.metadata.generateName) == "web-1"`,
						}},
						Mutations: []admissionregistrationv1alpha1.Mutation{{
							PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
							JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
								Expression: `[JSONPatch{op: "add", path: "/metadata/labels/resolved", value: object.metadata.?name.orValue(object.metadata.generateName)}]`,
							},
						}},
					},
				}
				compiled, errs := mpolcompiler.NewCompiler().Compile(pol, nil)
				require.Empty(t, errs)
				require.NotNil(t, compiled)
				assert.True(t, compiled.MatchesConditions(ctx, &testAttr{obj: pod}, &admissionv1.AdmissionRequest{}, nil, nil, libs.NewFakeContextProvider()))

				k8sRes := compiled.Evaluate(ctx, &testAttr{obj: pod}, &corev1.Namespace{}, admissionv1.AdmissionRequest{}, &fakeTypeConverterManager{}, nil, libs.NewFakeContextProvider())
				require.NotNil(t, k8sRes)
				require.NoError(t, k8sRes.Error)
				require.NotNil(t, k8sRes.PatchedResource)
				assert.Equal(t, "web-1", k8sRes.PatchedResource.GetLabels()["resolved"])

				fallbackK8sPod := pod.DeepCopy()
				delete(fallbackK8sPod.Object["metadata"].(map[string]any), "name")
				fallbackK8sPod.Object["metadata"].(map[string]any)["generateName"] = "gen-"
				assert.False(t, compiled.MatchesConditions(ctx, &testAttr{obj: fallbackK8sPod}, &admissionv1.AdmissionRequest{}, nil, nil, libs.NewFakeContextProvider()))
				noMatchK8sRes := compiled.Evaluate(ctx, &testAttr{obj: fallbackK8sPod}, &corev1.Namespace{}, admissionv1.AdmissionRequest{}, &fakeTypeConverterManager{}, nil, libs.NewFakeContextProvider())
				assert.Nil(t, noMatchK8sRes)

				fallbackK8sPol := pol.DeepCopy()
				fallbackK8sPol.Spec.MatchConditions[0].Expression = `object.metadata.?name.orValue(object.metadata.generateName) == "gen-"`
				fallbackK8sPol.Spec.Mutations[0].JSONPatch.Expression = `[JSONPatch{op: "add", path: "/metadata/labels/resolved", value: object.metadata.?name.orValue(object.metadata.generateName)}].orValue([])`
				compiledFallbackK8s, errs := mpolcompiler.NewCompiler().Compile(fallbackK8sPol, nil)
				require.Empty(t, errs)
				fallbackK8sRes := compiledFallbackK8s.Evaluate(ctx, &testAttr{obj: fallbackK8sPod}, &corev1.Namespace{}, admissionv1.AdmissionRequest{}, &fakeTypeConverterManager{}, nil, libs.NewFakeContextProvider())
				require.NotNil(t, fallbackK8sRes)
				require.NoError(t, fallbackK8sRes.Error)
				require.NotNil(t, fallbackK8sRes.PatchedResource)
				assert.Equal(t, "gen-", fallbackK8sRes.PatchedResource.GetLabels()["resolved"])

				jsonMode := policieskyvernoio.EvaluationModeJSON
				jsonPol := &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "mpol-json-orvalue"},
					Spec: policiesv1beta1.MutatingPolicySpec{
						EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
							Mode: jsonMode,
						},
						MatchConditions: []admissionregistrationv1.MatchCondition{{
							Name:       "has-flag",
							Expression: `object.?enabled.orValue(false)`,
						}},
						Mutations: []admissionregistrationv1alpha1.Mutation{{
							PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
							JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
								Expression: `[JSONPatch{op: "add", path: "/resolvedOwner", value: object.?owner.orValue(object.fallback)}]`,
							},
						}},
					},
				}
				compiledJSON, errs := mpolcompiler.NewCompiler().Compile(jsonPol, nil)
				require.Empty(t, errs)

				presentRes := compiledJSON.EvaluateJSON(ctx, &unstructured.Unstructured{
					Object: map[string]any{"enabled": true, "owner": "alice"},
				})
				require.NotNil(t, presentRes)
				require.NoError(t, presentRes.Error)
				require.NotNil(t, presentRes.PatchedResource)
				assert.Equal(t, "alice", presentRes.PatchedResource.Object["resolvedOwner"])

				fallbackRes := compiledJSON.EvaluateJSON(ctx, &unstructured.Unstructured{
					Object: map[string]any{"enabled": true, "fallback": "bob"},
				})
				require.NotNil(t, fallbackRes)
				require.NoError(t, fallbackRes.Error)
				require.NotNil(t, fallbackRes.PatchedResource)
				assert.Equal(t, "bob", fallbackRes.PatchedResource.Object["resolvedOwner"])

				assert.False(t, compiledJSON.MatchesConditions(ctx, &testAttr{obj: &unstructured.Unstructured{
					Object: map[string]any{"fallback": "bob"},
				}}, &admissionv1.AdmissionRequest{}, nil, nil, libs.NewFakeContextProvider()))

				badPatchPol := &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "mpol-bad-struct-orvalue"},
					Spec: policiesv1beta1.MutatingPolicySpec{
						Mutations: []admissionregistrationv1alpha1.Mutation{{
							PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
							JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
								Expression: `[JSONPatch{op: "add", path: optional.of(1).orValue(object.fallback), value: "v"}]`,
							},
						}},
					},
				}
				_, badPatchErrs := mpolcompiler.NewCompiler().Compile(badPatchPol, nil)
				require.NotEmpty(t, badPatchErrs)
				assert.Contains(t, badPatchErrs.ToAggregate().Error(), "expected type of field 'path'")
			},
		},
		{
			name: "GeneratingPolicy compiles and evaluates top-level bool orValue",
			run: func(t *testing.T) {
				pol := &policiesv1beta1.GeneratingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "gpol-orvalue"},
					Spec: policiesv1beta1.GeneratingPolicySpec{
						MatchConditions: []admissionregistrationv1.MatchCondition{{
							Name:       "nonroot",
							Expression: `object.spec.?securityContext.?runAsNonRoot.orValue(false)`,
						}},
						Generation: []policiesv1beta1.Generation{{
							Expression: `generator.Apply(object.metadata.?namespace.orValue(object.metadata.missingNs), [{"apiVersion": dyn("v1"), "kind": dyn("ConfigMap"), "metadata": dyn({"name": "gen-cm"})}])`,
						}},
					},
				}
				compiled, errs := gpolcompiler.NewCompiler().Compile(pol, nil)
				require.Empty(t, errs)
				require.NotNil(t, compiled)

				res, err := compiled.Evaluate(ctx, &testAttr{obj: pod}, &admissionv1.AdmissionRequest{}, nil, libs.NewFakeContextProvider())
				require.NoError(t, err)
				require.NotNil(t, res)
				require.Len(t, res.GeneratedResources, 1)
				assert.Equal(t, "default", res.GeneratedResources[0].GetNamespace())
				assert.Equal(t, "gen-cm", res.GeneratedResources[0].GetName())

				fallbackGenPod := pod.DeepCopy()
				delete(fallbackGenPod.Object["metadata"].(map[string]any), "namespace")
				fallbackGenPod.Object["metadata"].(map[string]any)["missingNs"] = "fallback-ns"
				fallbackGenRes, err := compiled.Evaluate(ctx, &testAttr{obj: fallbackGenPod}, &admissionv1.AdmissionRequest{}, nil, libs.NewFakeContextProvider())
				require.NoError(t, err)
				require.NotNil(t, fallbackGenRes)
				require.Len(t, fallbackGenRes.GeneratedResources, 1)
				assert.Equal(t, "fallback-ns", fallbackGenRes.GeneratedResources[0].GetNamespace())

				noMatchPod := pod.DeepCopy()
				delete(noMatchPod.Object["spec"].(map[string]any), "securityContext")
				noMatchRes, err := compiled.Evaluate(ctx, &testAttr{obj: noMatchPod}, &admissionv1.AdmissionRequest{}, nil, libs.NewFakeContextProvider())
				require.NoError(t, err)
				if noMatchRes != nil {
					assert.Empty(t, noMatchRes.GeneratedResources)
				}

				badPol := &policiesv1beta1.GeneratingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "gpol-bad-orvalue"},
					Spec: policiesv1beta1.GeneratingPolicySpec{
						MatchConditions: []admissionregistrationv1.MatchCondition{{
							Name:       "bad",
							Expression: `"hello".orValue(false)`,
						}},
					},
				}
				_, badErrs := gpolcompiler.NewCompiler().Compile(badPol, nil)
				require.NotEmpty(t, badErrs)
				assert.Contains(t, badErrs.ToAggregate().Error(), "found no matching overload for 'orValue'")
			},
		},
		{
			name: "DeletingPolicy compiles and evaluates top-level bool orValue",
			run: func(t *testing.T) {
				pol := &policiesv1beta1.DeletingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "dpol-orvalue"},
					Spec: policiesv1beta1.DeletingPolicySpec{
						Conditions: []admissionregistrationv1.MatchCondition{
							{
								Name:       "name-or-gen",
								Expression: `object.metadata.?name.orValue(object.metadata.generateName) == "web-1"`,
							},
							{
								Name:       "nonroot",
								Expression: `object.spec.?securityContext.?runAsNonRoot.orValue(false)`,
							},
						},
					},
				}
				compiled, errs := dpolcompiler.NewCompiler().Compile(pol, nil)
				require.Empty(t, errs)
				require.NotNil(t, compiled)

				res, err := compiled.Evaluate(ctx, *pod, nil, libs.NewFakeContextProvider())
				require.NoError(t, err)
				require.NotNil(t, res)
				assert.True(t, res.Result)

				fallbackPod := pod.DeepCopy()
				delete(fallbackPod.Object["metadata"].(map[string]any), "name")
				fallbackPod.Object["metadata"].(map[string]any)["generateName"] = "other-"
				fallbackRes, err := compiled.Evaluate(ctx, *fallbackPod, nil, libs.NewFakeContextProvider())
				require.NoError(t, err)
				require.NotNil(t, fallbackRes)
				assert.False(t, fallbackRes.Result)

				badPol := &policiesv1beta1.DeletingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "dpol-bad-orvalue"},
					Spec: policiesv1beta1.DeletingPolicySpec{
						Conditions: []admissionregistrationv1.MatchCondition{{
							Name:       "bad",
							Expression: `123.orValue("abc")`,
						}},
					},
				}
				_, badErrs := dpolcompiler.NewCompiler().Compile(badPol, nil)
				require.NotEmpty(t, badErrs)
				assert.Contains(t, badErrs.ToAggregate().Error(), "found no matching overload for 'orValue'")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}
