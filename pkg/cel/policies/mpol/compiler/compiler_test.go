package compiler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	mpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/mpol/autogen"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
)

type policyWithoutSpec struct {
	v1beta1.MutatingPolicyLike
}

func (policyWithoutSpec) GetSpec() *v1beta1.MutatingPolicySpec { return nil }

func TestCompileMissingPolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		policy v1beta1.MutatingPolicyLike
	}{
		{"nil", nil},
		{"typed nil", (*v1beta1.MutatingPolicy)(nil)},
		{"namespaced typed nil", (*v1beta1.NamespacedMutatingPolicy)(nil)},
		{"missing spec", policyWithoutSpec{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			compiled, errs := NewCompiler().Compile(tc.policy, nil)
			assert.Nil(t, compiled)
			if assert.Len(t, errs, 1) {
				assert.Equal(t, field.ErrorTypeRequired, errs[0].Type)
			}
		})
	}
}

func TestCompileJSONApplyConfigurationIsUnsupported(t *testing.T) {
	policy := &v1beta1.MutatingPolicy{
		Spec: v1beta1.MutatingPolicySpec{
			EvaluationConfiguration: &v1beta1.MutatingPolicyEvaluationConfiguration{Mode: policieskyvernoio.EvaluationModeJSON},
			Mutations: []admissionregistrationv1alpha1.Mutation{{
				PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
					Expression: `Object{}`,
				},
			}},
		},
	}
	compiled, errs := NewCompiler().Compile(policy, nil)
	assert.Nil(t, compiled)
	if assert.NotEmpty(t, errs) {
		assert.Contains(t, errs[0].Error(), "ApplyConfiguration mutations are not supported in JSON mode")
	}
}

func TestCompile(t *testing.T) {
	tests := []struct {
		name    string
		pol     *v1beta1.MutatingPolicy
		polex   []*v1beta1.PolicyException
		wantErr bool
	}{
		{
			name: "valid applyConfiguration mutation",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{spec: Object.spec{containers: [Object.spec.containers{name: "nginx"}]}}`,
						},
					}},
				},
			},
			polex:   nil,
			wantErr: false,
		},
		{
			name: "invalid-expression in exception",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{},
			},
			polex: []*v1beta1.PolicyException{{
				Spec: v1beta1.PolicyExceptionSpec{
					MatchConditions: []admissionregistrationv1.MatchCondition{{Expression: "invalid && expression"}},
				},
			}},
			wantErr: true,
		},
		{
			name: "valid jsonpatch mutation",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
						JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
							Expression: `[JSONPatch{op: "add", path: "/spec/restartPolicy", value: "Always"}]`,
						},
					}},
				},
			},
			polex:   nil,
			wantErr: false,
		},
		{
			name: "policy with variables",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Variables: []admissionregistrationv1.Variable{{
						Name:       "foo",
						Expression: "object.metadata.name",
					}},
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{}`,
						},
					}},
				},
			},
			polex:   nil,
			wantErr: false,
		},
		{
			name: "valid matchCondition expression",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					MatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "ns-is-test",
						Expression: `true`,
					}},
				},
			},
			polex:   nil,
			wantErr: false,
		},
		{
			name: "invalid matchCondition expression",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					MatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "ns-is-test",
						Expression: `this is not a cel`,
					}},
				},
			},
			polex:   nil,
			wantErr: true,
		},
		{
			name: "variables allowed in matchConditions when MAP autogen disabled",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					MatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "uses-variable",
						Expression: `variables.targetName == "test"`,
					}},
					Variables: []admissionregistrationv1.Variable{{
						Name:       "targetName",
						Expression: `"test"`,
					}},
				},
			},
			polex:   nil,
			wantErr: false,
		},
		{
			name: "variables forbidden in matchConditions when MAP autogen enabled",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Variables: []admissionregistrationv1.Variable{{
						Name:       "targetName",
						Expression: `"test"`,
					}},
					MatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "uses-variable",
						Expression: `variables.targetName == "test"`,
					}},
					AutogenConfiguration: &v1beta1.MutatingPolicyAutogenConfiguration{
						MutatingAdmissionPolicy: &v1beta1.MAPGenerationConfiguration{Enabled: ptr.To(true)},
					},
				},
			},
			polex:   nil,
			wantErr: true,
		},
		{
			name: "string literals mentioning variables are allowed when MAP autogen enabled",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					MatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "string-literal",
						Expression: `"variables.targetName" == "variables.targetName"`,
					}},
					AutogenConfiguration: &v1beta1.MutatingPolicyAutogenConfiguration{
						MutatingAdmissionPolicy: &v1beta1.MAPGenerationConfiguration{Enabled: ptr.To(true)},
					},
				},
			},
			polex:   nil,
			wantErr: false,
		},
		{
			name: "variables available in targetMatchConditions",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Variables: []admissionregistrationv1.Variable{{
						Name:       "targetName",
						Expression: `"test"`,
					}},
					TargetMatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "uses-variable",
						Expression: `variables.targetName == "test"`,
					}},
				},
			},
			wantErr: false,
		},
		{
			name: "variables available in target expression",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Variables: []admissionregistrationv1.Variable{{
						Name:       "target",
						Expression: `resource.get("v1", "configmaps", "default", "test")`,
					}},
					TargetMatchConstraints: &v1beta1.TargetMatchConstraints{
						Expression: `variables.target`,
					},
				},
			},
			wantErr: false,
		},
		{
			name: "invalid jsonPatch expression",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
						JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
							Expression: `contains(object.metadata.labels) ??
											[
												JSONPatch{
													op: "multiply",
													path: "/metadata/labels/managed",
													value: "true"
												}
											] : [
												JSONPatch{
													op: "add",
													path: "/metadata/labels",
													value: {"managed": "true"}
												}
											]`,
						},
					}},
				},
			},
			polex:   nil,
			wantErr: true,
		},
		{
			name: "invalid jsonPatch expression",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `invalid{spec: Object.spec{containers: [Object.spec.containers{name: "nginx"}]}}`,
						},
					}},
				},
			},
			polex:   nil,
			wantErr: true,
		},
		{
			name: "valid auditAnnotations",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{}`,
						},
					}},
					AuditAnnotations: []admissionregistrationv1.AuditAnnotation{{
						Key:             "resource-name",
						ValueExpression: `'name/' + object.metadata.name`,
					}},
				},
			},
			polex:   nil,
			wantErr: false,
		},
		{
			name: "auditAnnotations can reference variables",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Variables: []admissionregistrationv1.Variable{{
						Name:       "resourceName",
						Expression: `object.metadata.name`,
					}},
					AuditAnnotations: []admissionregistrationv1.AuditAnnotation{{
						Key:             "resource-name",
						ValueExpression: `'resource/' + string(variables.resourceName)`,
					}},
				},
			},
			polex:   nil,
			wantErr: false,
		},
		{
			name: "invalid auditAnnotation expression",
			pol: &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					AuditAnnotations: []admissionregistrationv1.AuditAnnotation{{
						Key:             "bad",
						ValueExpression: `this is not a cel`,
					}},
				},
			},
			polex:   nil,
			wantErr: true,
		},
	}

	compiler := NewCompiler()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compiled, errs := compiler.Compile(tt.pol, tt.polex)
			if tt.wantErr {
				assert.NotEmpty(t, errs, "expected error but got none")
			} else {
				assert.Empty(t, errs, "expected no error but got some: %v", errs)
				assert.NotNil(t, compiled, "expected compiled policy but got nil")
			}
		})
	}
}

func TestCompileAuditAnnotations(t *testing.T) {
	pol := &v1beta1.MutatingPolicy{
		Spec: v1beta1.MutatingPolicySpec{
			Mutations: []admissionregistrationv1alpha1.Mutation{{
				PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
					Expression: `Object{}`,
				},
			}},
			AuditAnnotations: []admissionregistrationv1.AuditAnnotation{
				{Key: "resource-name", ValueExpression: `'name/' + object.metadata.name`},
				{Key: "static", ValueExpression: `'value'`},
			},
		},
	}
	compiled, errs := NewCompiler().Compile(pol, nil)
	assert.Empty(t, errs)
	assert.NotNil(t, compiled)
	assert.Len(t, compiled.auditAnnotations, 2)
	assert.Contains(t, compiled.auditAnnotations, "resource-name")
	assert.Contains(t, compiled.auditAnnotations, "static")
}

// TestEvaluateApplyConfigurationMetadataUnderPodTemplate compiles the mutation
// autogen generates for a metadata change on a built-in workload and applies it
// to a Deployment. The ApplyConfiguration patcher checks that every nested
// constructor's type name matches its field path from the root object, so the
// wrapped metadata constructor must be named Object.spec.template.metadata: the
// pod-shaped Object.metadata is rejected once it sits under spec.template.
func TestEvaluateApplyConfigurationMetadataUnderPodTemplate(t *testing.T) {
	ctx := context.TODO()
	tests := []struct {
		name      string
		expr      string
		variables []admissionregistrationv1.Variable
		wantErr   bool
	}{
		{
			name: "template-qualified metadata constructor is accepted",
			expr: `Object{spec: Object.spec{template: Object.spec.template{metadata: Object.spec.template.metadata{labels: {'team': 'dev'}}}}}`,
		},
		{
			// The constructor comes from a variable, which autogen qualifies
			// the same way as the mutation's own constructors.
			name: "template-qualified constructor supplied through a variable is accepted",
			expr: `Object{spec: Object.spec{template: Object.spec.template{metadata: variables.podMetadata}}}`,
			variables: []admissionregistrationv1.Variable{{
				Name:       "podMetadata",
				Expression: `Object.spec.template.metadata{labels: {'team': 'dev'}}`,
			}},
		},
		{
			name: "pod-shaped constructor supplied through a variable is rejected",
			expr: `Object{spec: Object.spec{template: Object.spec.template{metadata: variables.podMetadata}}}`,
			variables: []admissionregistrationv1.Variable{{
				Name:       "podMetadata",
				Expression: `Object.metadata{labels: {'team': 'dev'}}`,
			}},
			wantErr: true,
		},
		{
			name:    "pod-shaped metadata constructor is rejected under spec.template",
			expr:    `Object{spec: Object.spec{template: Object.spec.template{metadata: Object.metadata{labels: {'team': 'dev'}}}}}`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pol := &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Variables: tt.variables,
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: tt.expr,
						},
					}},
				},
			}
			compiled, errs := NewCompiler().Compile(pol, nil)
			require.Empty(t, errs)

			res := compiled.Evaluate(ctx, &mockAttributes{}, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, admissionv1.AdmissionRequest{}, &fakeTCM{}, nil, &libs.FakeContextProvider{})
			require.NotNil(t, res)
			if tt.wantErr {
				require.Error(t, res.Error)
				assert.Contains(t, res.Error.Error(), "type mismatch")
				return
			}
			require.NoError(t, res.Error)

			patched := res.PatchedResource
			require.NotNil(t, patched)
			labels, found, err := unstructured.NestedStringMap(patched.Object, "spec", "template", "metadata", "labels")
			require.NoError(t, err)
			require.True(t, found, "expected the pod template labels to be patched: %v", patched.Object)
			assert.Equal(t, "dev", labels["team"])

			_, deploymentLabelled, _ := unstructured.NestedStringMap(patched.Object, "metadata", "labels")
			assert.False(t, deploymentLabelled, "the Deployment's own labels must not be patched")
		})
	}
}

// typedAttributes evaluates a policy against a typed workload instead of the
// Deployment that mockAttributes always returns.
type typedAttributes struct {
	mockAttributes
	obj  runtime.Object
	gvr  schema.GroupVersionResource
	kind schema.GroupVersionKind
}

func (a *typedAttributes) GetObject() runtime.Object                { return a.obj }
func (a *typedAttributes) GetResource() schema.GroupVersionResource { return a.gvr }
func (a *typedAttributes) GetKind() schema.GroupVersionKind         { return a.kind }

// TestEvaluateAutogenDescendantMetadataConstructor compiles the mutation autogen
// generates for a pod policy that builds metadata through a constructor split by
// a comment and a nested constructor, and applies it to a Deployment and a
// CronJob. The whole metadata type-name chain has to be qualified for the pod
// template, or the ApplyConfiguration patcher rejects the patch with a type
// mismatch.
func TestEvaluateAutogenDescendantMetadataConstructor(t *testing.T) {
	ctx := context.TODO()
	mutation := `Object{metadata: Object.metadata{
  // The pod template carries the labels and owner references of the pod.
  labels: {'team': 'dev'},
  ownerReferences: [Object.metadata.ownerReferences{
    apiVersion: 'apps/v1',
    kind: 'Deployment',
    name: 'nginx',
    uid: 'uid-1',
  }],
}}`

	tests := []struct {
		name         string
		controller   string
		ref          string
		obj          runtime.Object
		gvr          schema.GroupVersionResource
		kind         schema.GroupVersionKind
		metadataPath []string
	}{
		{
			name:         "deployments",
			controller:   "deployments.v1.apps",
			ref:          autogen.AutogenDefaults,
			obj:          &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nginx", Namespace: "default"}},
			gvr:          schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			kind:         schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
			metadataPath: []string{"spec", "template", "metadata"},
		},
		{
			name:         "cronjobs",
			controller:   "cronjobs.v1.batch",
			ref:          autogen.AutogenCronjobs,
			obj:          &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "nginx", Namespace: "default"}},
			gvr:          schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"},
			kind:         schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "CronJob"},
			metadataPath: []string{"spec", "jobTemplate", "spec", "template", "metadata"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{""},
									APIVersions: []string{"v1"},
									Resources:   []string{"pods"},
								},
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							},
						}},
					},
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: mutation},
					}},
					AutogenConfiguration: &v1beta1.MutatingPolicyAutogenConfiguration{
						PodControllers: &v1beta1.PodControllersGenerationConfiguration{Controllers: []string{tt.controller}},
					},
				},
			}

			generated, err := mpolautogen.Autogen(policy)
			require.NoError(t, err)
			rule, ok := generated[tt.ref]
			require.True(t, ok, "expected a %q rule", tt.ref)
			require.Len(t, rule.Spec.Mutations, 1)

			compiled, errs := NewCompiler().Compile(&v1beta1.MutatingPolicy{Spec: v1beta1.MutatingPolicySpec{
				Variables: rule.Spec.Variables,
				Mutations: rule.Spec.Mutations,
			}}, nil)
			require.Empty(t, errs)

			res := compiled.Evaluate(ctx, &typedAttributes{obj: tt.obj, gvr: tt.gvr, kind: tt.kind}, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, admissionv1.AdmissionRequest{}, &fakeTCM{}, nil, &libs.FakeContextProvider{})
			require.NotNil(t, res)
			require.NoError(t, res.Error)
			patched := res.PatchedResource
			require.NotNil(t, patched)

			refs, found, err := unstructured.NestedSlice(patched.Object, append(tt.metadataPath, "ownerReferences")...)
			require.NoError(t, err)
			require.True(t, found, "expected the pod template owner references to be patched: %v", patched.Object)
			require.Len(t, refs, 1)
			owner, ok := refs[0].(map[string]any)
			require.True(t, ok, "unexpected owner reference shape: %v", refs[0])
			assert.Equal(t, "nginx", owner["name"])

			labels, found, err := unstructured.NestedStringMap(patched.Object, append(tt.metadataPath, "labels")...)
			require.NoError(t, err)
			require.True(t, found, "expected the pod template labels to be patched: %v", patched.Object)
			assert.Equal(t, "dev", labels["team"])

			_, workloadRefs, _ := unstructured.NestedSlice(patched.Object, "metadata", "ownerReferences")
			assert.False(t, workloadRefs, "the workload's own metadata must not be patched")

			workloadLabels, _, err := unstructured.NestedStringMap(
				patched.Object,
				"metadata",
				"labels",
			)
			require.NoError(t, err)
			assert.NotContains(t, workloadLabels, "team")
		})
	}
}

// TestEvaluateAutogenKeepsJSONPatchBesideNoOpApplyConfiguration compiles and
// applies the rule autogen generates for a bare built-in Deployment whose
// mutations are a JSONPatch followed by a no-op ApplyConfiguration. The no-op
// must not push the target into extraction mode, where the engine skips
// mutations: the JSONPatch has to keep labelling the pod template.
func TestEvaluateAutogenKeepsJSONPatchBesideNoOpApplyConfiguration(t *testing.T) {
	ctx := context.TODO()
	jsonPatch := `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`
	emptyPatch := []admissionregistrationv1.Variable{{Name: "emptyPatch", Expression: `Object{}`}}

	for _, tt := range []struct {
		name       string
		expression string
		variables  []admissionregistrationv1.Variable
	}{
		{name: "empty constructor", expression: `Object{}`},
		{name: "whitespace only body", expression: `Object { }`},
		{name: "parenthesized empty constructor", expression: `(Object{})`},
		{name: "several redundant parentheses", expression: `((Object{}))`},
		{name: "leading line comment", expression: "// nothing to patch\nObject{}"},
		{name: "trailing line comment after redundant parentheses", expression: "(Object{}) // nothing to patch"},
		{name: "comment inside the body", expression: "Object{ // nothing to patch\n}"},
		{name: "variable", expression: `variables.emptyPatch`, variables: emptyPatch},
		{name: "commented parenthesized variable", expression: "// nothing to patch\n(variables.emptyPatch)", variables: emptyPatch},
		{name: "root-qualified variable", expression: `.variables.emptyPatch`, variables: emptyPatch},
		{name: "variable chain", expression: `variables.alias`, variables: []admissionregistrationv1.Variable{
			emptyPatch[0],
			{Name: "alias", Expression: `variables.emptyPatch`},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := &v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{""},
									APIVersions: []string{"v1"},
									Resources:   []string{"pods"},
								},
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							},
						}},
					},
					Mutations: []admissionregistrationv1alpha1.Mutation{
						{
							PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
							JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: jsonPatch},
						},
						{
							PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: tt.expression},
						},
					},
					Variables: tt.variables,
					AutogenConfiguration: &v1beta1.MutatingPolicyAutogenConfiguration{
						PodControllers: &v1beta1.PodControllersGenerationConfiguration{Controllers: []string{"deployments"}},
					},
				},
			}
			inputCopy := policy.DeepCopy()

			generated, err := mpolautogen.Autogen(policy)
			require.NoError(t, err)
			assert.Equal(t, inputCopy, policy, "original policy must not be mutated")
			require.NotContains(t, generated, autogen.ExtractionReplacementsRef,
				"a no-op mutation must not demote the target to extraction mode")
			rule, ok := generated[autogen.AutogenDefaults]
			require.True(t, ok)
			require.Len(t, rule.Spec.Mutations, 2)

			compiled, errs := NewCompiler().Compile(&v1beta1.MutatingPolicy{Spec: v1beta1.MutatingPolicySpec{
				Variables: rule.Spec.Variables,
				Mutations: rule.Spec.Mutations,
			}}, nil)
			require.Empty(t, errs)

			res := compiled.Evaluate(ctx, &typedAttributes{
				obj: &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "apps/v1",
					"kind":       "Deployment",
					"metadata": map[string]any{
						"name":      "nginx",
						"namespace": "default",
						"labels":    map[string]any{"app": "nginx"},
					},
					"spec": map[string]any{
						"template": map[string]any{
							"metadata": map[string]any{
								"labels": map[string]any{"app": "nginx"},
							},
							"spec": map[string]any{"containers": []any{}},
						},
					},
				}},
				gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
				kind: schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
			}, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, admissionv1.AdmissionRequest{}, &fakeTCM{}, nil, &libs.FakeContextProvider{})
			require.NotNil(t, res)
			require.NoError(t, res.Error)

			patched := res.PatchedResource
			require.NotNil(t, patched)
			templateLabels, found, err := unstructured.NestedStringMap(patched.Object, "spec", "template", "metadata", "labels")
			require.NoError(t, err)
			require.True(t, found, "expected the pod template labels to be patched: %v", patched.Object)
			assert.Equal(t, map[string]string{"app": "nginx", "checked": "true"}, templateLabels)

			labels, _, err := unstructured.NestedStringMap(patched.Object, "metadata", "labels")
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"app": "nginx"}, labels, "the Deployment's own labels must stay as they were")
		})
	}
}

// autogenDeploymentPolicy returns the pod policy these tests autogenerate a
// Deployment rule from.
func autogenDeploymentPolicy(mutations []admissionregistrationv1alpha1.Mutation, variables []admissionregistrationv1.Variable) *v1beta1.MutatingPolicy {
	return &v1beta1.MutatingPolicy{
		Spec: v1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
						},
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					},
				}},
			},
			Variables: variables,
			Mutations: mutations,
			AutogenConfiguration: &v1beta1.MutatingPolicyAutogenConfiguration{
				PodControllers: &v1beta1.PodControllersGenerationConfiguration{Controllers: []string{"deployments"}},
			},
		},
	}
}

// autogenDeploymentRule autogenerates policy and requires that the Deployment
// kept its built-in rule rather than falling back to extraction mode.
func autogenDeploymentRule(t *testing.T, policy *v1beta1.MutatingPolicy) v1beta1.MutatingPolicyAutogen {
	t.Helper()
	generated, err := mpolautogen.Autogen(policy)
	require.NoError(t, err)
	require.NotContains(t, generated, autogen.ExtractionReplacementsRef, "the target must keep its built-in rule")
	rule, ok := generated[autogen.AutogenDefaults]
	require.True(t, ok, "expected %q, got %v", autogen.AutogenDefaults, generated)
	return rule
}

// autogenDeploymentAttributes evaluates against an unstructured Deployment so a
// patch value of any JSON shape decodes back without a scheme.
func autogenDeploymentAttributes() *typedAttributes {
	return &typedAttributes{
		obj: &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]any{
				"name":      "nginx",
				"namespace": "default",
				"labels":    map[string]any{"app": "nginx"},
			},
			"spec": map[string]any{
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{"app": "nginx"},
					},
					"spec": map[string]any{"containers": []any{}},
				},
			},
		}},
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		kind: schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
	}
}

// evaluateAutogenRule compiles a generated rule and applies it to a Deployment.
func evaluateAutogenRule(t *testing.T, rule v1beta1.MutatingPolicyAutogen) *EvaluationResult {
	t.Helper()
	compiled, errs := NewCompiler().Compile(&v1beta1.MutatingPolicy{Spec: v1beta1.MutatingPolicySpec{
		Variables: rule.Spec.Variables,
		Mutations: rule.Spec.Mutations,
	}}, nil)
	require.Empty(t, errs)
	res := compiled.Evaluate(context.TODO(), autogenDeploymentAttributes(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, admissionv1.AdmissionRequest{}, &fakeTCM{}, nil, &libs.FakeContextProvider{})
	require.NotNil(t, res)
	return res
}

// TestEvaluateAutogenJSONPatchVariableConstructorTypes covers a JSONPatch-only
// policy that builds its value from a constructor variable. The patch reaches
// the pod template through its pointer, not by nesting its value, so the
// variable keeps the constructor type names the author wrote: qualifying them
// for the pod template makes the compiler's type-path check reject a patch that
// was valid.
func TestEvaluateAutogenJSONPatchVariableConstructorTypes(t *testing.T) {
	expression := `Object{metadata: Object.metadata{labels: {'team': 'dev'}}}`
	for _, reference := range []string{
		`variables.patch`,
		`.variables.patch`,
		`dyn(.variables)['patch']`,
	} {
		t.Run(reference, func(t *testing.T) {
			policy := autogenDeploymentPolicy(
				[]admissionregistrationv1alpha1.Mutation{{
					PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
					JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
						Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: ` + reference + `}]`,
					},
				}},
				[]admissionregistrationv1.Variable{{Name: "patch", Expression: expression}},
			)

			rule := autogenDeploymentRule(t, policy)
			require.Len(t, rule.Spec.Variables, 1)
			assert.Equal(t, expression, rule.Spec.Variables[0].Expression,
				"a JSONPatch value keeps the constructor types it was written with")

			res := evaluateAutogenRule(t, rule)
			require.NoError(t, res.Error)
			require.NotNil(t, res.PatchedResource)
			labels, found, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
			require.NoError(t, err)
			require.True(t, found, "expected the JSONPatch value to be applied to the pod template: %v", res.PatchedResource.Object)
			assert.Equal(t, map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"team": "dev"}},
			}, labels)
		})
	}
}

// TestEvaluateAutogenApplyConfigurationVariableQualifiesForTemplate covers the
// other consumer of the same constructor shape: a converted ApplyConfiguration
// places the variable under the pod template, so its type names have to be
// qualified or the patch is rejected with a type mismatch.
func TestEvaluateAutogenApplyConfigurationVariableQualifiesForTemplate(t *testing.T) {
	policy := autogenDeploymentPolicy(
		[]admissionregistrationv1alpha1.Mutation{{
			PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
			ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.podMetadata}`},
		}},
		[]admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}},
	)

	rule := autogenDeploymentRule(t, policy)
	require.Len(t, rule.Spec.Variables, 1)
	assert.Equal(t, `Object.spec.template.metadata{labels: {'team': 'dev'}}`, rule.Spec.Variables[0].Expression)
	require.Len(t, rule.Spec.Mutations, 1)
	generated := rule.Spec.Mutations[0].ApplyConfiguration.Expression
	assert.Contains(t, generated, "template: Object.spec.template{")
	assert.Contains(t, generated, "metadata: variables.podMetadata")

	res := evaluateAutogenRule(t, rule)
	require.NoError(t, res.Error)
	labels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found, "expected the pod template labels to be patched: %v", res.PatchedResource.Object)
	assert.Equal(t, "dev", labels["team"])
}

// TestEvaluateAutogenSharedVariableServesBothConsumers covers a variable read by
// a JSONPatch and by a converted ApplyConfiguration mutation. Both have to work
// from one generated spec: the JSONPatch keeps reading the pod-shaped variable,
// the converted mutation reads the template-qualified copy autogen adds.
func TestEvaluateAutogenSharedVariableServesBothConsumers(t *testing.T) {
	policy := autogenDeploymentPolicy(
		[]admissionregistrationv1alpha1.Mutation{
			{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
					Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.podMetadata}}]`,
				},
			},
			{
				PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.podMetadata}`},
			},
		},
		[]admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}},
	)

	rule := autogenDeploymentRule(t, policy)
	require.Len(t, rule.Spec.Variables, 2)
	assert.Equal(t, "podMetadata", rule.Spec.Variables[0].Name)
	assert.Equal(t, `Object.metadata{labels: {'team': 'dev'}}`, rule.Spec.Variables[0].Expression)
	assert.Equal(t, "podMetadata__template", rule.Spec.Variables[1].Name)
	assert.Equal(t, `Object.spec.template.metadata{labels: {'team': 'dev'}}`, rule.Spec.Variables[1].Expression)

	require.Len(t, rule.Spec.Mutations, 2)
	assert.NotContains(t, rule.Spec.Mutations[0].JSONPatch.Expression, "__template",
		"a JSONPatch expression keeps reading the variable it was written with")
	assert.Contains(t, rule.Spec.Mutations[1].ApplyConfiguration.Expression, "variables.podMetadata__template")

	res := evaluateAutogenRule(t, rule)
	require.NoError(t, res.Error)
	require.NotNil(t, res.PatchedResource)
	// The JSONPatch applied the object the pod-shaped variable built.
	patchedLabels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found, "expected the JSONPatch to apply its value: %v", res.PatchedResource.Object)
	assert.Equal(t, "dev", patchedLabels["team"])
	// The converted mutation applied the template-qualified copy.
	templateLabels, found, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found, "expected the pod template labels to be patched: %v", res.PatchedResource.Object)
	assert.Equal(t, "dev", templateLabels["team"])
}

// TestEvaluateAutogenCommentBeforeMetadataSelector compiles and applies a pod
// mutation whose nested metadata constructor is commented before its dot. The
// comment is trivia to CEL, so the type name still has to be qualified for the
// template; leaving it unqualified makes the whole patch fail with a type
// mismatch.
func TestEvaluateAutogenCommentBeforeMetadataSelector(t *testing.T) {
	policy := autogenDeploymentPolicy(
		[]admissionregistrationv1alpha1.Mutation{{
			PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
			ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
				Expression: "Object{metadata: Object // the pod template metadata type\n" +
					".metadata{labels: {'team': 'dev'}}}",
			},
		}},
		nil,
	)

	rule := autogenDeploymentRule(t, policy)
	require.Len(t, rule.Spec.Mutations, 1)
	generated := rule.Spec.Mutations[0].ApplyConfiguration.Expression
	assert.Contains(t, generated, ".spec.template.metadata", "the commented constructor is still qualified")
	assert.Contains(t, generated, "// the pod template metadata type", "the author's comment must survive the conversion")

	res := evaluateAutogenRule(t, rule)
	require.NoError(t, res.Error)
	labels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found, "expected the pod template labels to be patched: %v", res.PatchedResource.Object)
	assert.Equal(t, "dev", labels["team"])
}

// TestEvaluateJSONPatchConstructorTypeMismatchStillRejected guards the compiler
// type-path check this change relies on: a patch value whose constructor type
// names do not match their field path from the root is still rejected. The fix
// keeps JSONPatch and ApplyConfiguration expressions apart instead of making this
// validation accept either type.
func TestEvaluateJSONPatchConstructorTypeMismatchStillRejected(t *testing.T) {
	compiled, errs := NewCompiler().Compile(&v1beta1.MutatingPolicy{Spec: v1beta1.MutatingPolicySpec{
		Mutations: []admissionregistrationv1alpha1.Mutation{{
			PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
			JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
				Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: Object.spec.template.metadata{labels: {'team': 'dev'}}}}]`,
			},
		}},
	}}, nil)
	require.Empty(t, errs)

	res := compiled.Evaluate(context.TODO(), autogenDeploymentAttributes(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, admissionv1.AdmissionRequest{}, &fakeTCM{}, nil, &libs.FakeContextProvider{})
	require.NotNil(t, res)
	require.Error(t, res.Error)
	assert.Contains(t, res.Error.Error(), "unexpected type name")
}

// TestEvaluateAutogenOptionalSelectorSharedVariable verifies that optional
// variable selectors (variables.?podMetadata) are renamed for the template-qualified
// consumer while JSONPatch keeps reading the pod-shaped original.
func TestEvaluateAutogenOptionalSelectorSharedVariable(t *testing.T) {
	policy := autogenDeploymentPolicy(
		[]admissionregistrationv1alpha1.Mutation{
			{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
					Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.?podMetadata.value()}}]`,
				},
			},
			{
				PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.?podMetadata.value()}`},
			},
		},
		[]admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}},
	)

	rule := autogenDeploymentRule(t, policy)
	require.Len(t, rule.Spec.Variables, 2)
	assert.Contains(t, rule.Spec.Mutations[0].JSONPatch.Expression, "variables.?podMetadata.value()")
	assert.Contains(t, rule.Spec.Mutations[1].ApplyConfiguration.Expression, "variables.?podMetadata__template.value()")

	res := evaluateAutogenRule(t, rule)
	require.NoError(t, res.Error)
	require.NotNil(t, res.PatchedResource)
	patchedLabels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "dev", patchedLabels["team"])
	templateLabels, found, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "dev", templateLabels["team"])
}

// TestEvaluateAutogenSharedDependencyChain verifies that shared variable
// chains (meta -> alias1 -> alias2) are duplicated consistently so JSONPatch
// keeps pod-shaped types and ApplyConfiguration gets template-qualified types.
func TestEvaluateAutogenSharedDependencyChain(t *testing.T) {
	policy := autogenDeploymentPolicy(
		[]admissionregistrationv1alpha1.Mutation{
			{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
					Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.alias2}}]`,
				},
			},
			{
				PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.alias2}`},
			},
		},
		[]admissionregistrationv1.Variable{
			{Name: "meta", Expression: `Object.metadata{labels: {'team': 'dev'}}`},
			{Name: "alias1", Expression: `variables.meta`},
			{Name: "alias2", Expression: `variables.alias1`},
		},
	)

	rule := autogenDeploymentRule(t, policy)
	res := evaluateAutogenRule(t, rule)
	require.NoError(t, res.Error)
	require.NotNil(t, res.PatchedResource)
	patchedLabels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "dev", patchedLabels["team"])
	templateLabels, found, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "dev", templateLabels["team"])
}

// TestEvaluateAutogenChainedVariableDeclarationOrder verifies that when a
// template-only alias depends on a shared variable, the qualified copy is
// declared before the alias so sequential variable compilation succeeds.
func TestEvaluateAutogenChainedVariableDeclarationOrder(t *testing.T) {
	policy := autogenDeploymentPolicy(
		[]admissionregistrationv1alpha1.Mutation{
			{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
					Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.meta}}]`,
				},
			},
			{
				PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.alias}`},
			},
		},
		[]admissionregistrationv1.Variable{
			{Name: "meta", Expression: `Object.metadata{labels: {'team': 'dev'}}`},
			{Name: "alias", Expression: `variables.meta`},
		},
	)

	rule := autogenDeploymentRule(t, policy)
	res := evaluateAutogenRule(t, rule)
	require.NoError(t, res.Error)
	require.NotNil(t, res.PatchedResource)
	patchedLabels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "dev", patchedLabels["team"])
	templateLabels, found, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "dev", templateLabels["team"])
}

// TestEvaluateAutogenIndirectVariableAccess verifies that indirect variable
// accesses (dyn(variables).podMetadata, grouped (variables).podMetadata, and
// opaque cel.bind(v, variables, ...)) preserve pod-shaped constructor types for
// JSONPatch while qualifying or splitting for ApplyConfiguration.
func TestEvaluateAutogenIndirectVariableAccess(t *testing.T) {
	t.Run("JSONPatch-only dyn(variables).podMetadata keeps pod-shaped type", func(t *testing.T) {
		policy := autogenDeploymentPolicy(
			[]admissionregistrationv1alpha1.Mutation{{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
					Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: dyn(variables).podMetadata}}]`,
				},
			}},
			[]admissionregistrationv1.Variable{{
				Name:       "podMetadata",
				Expression: `Object.metadata{labels: {'team': 'dev'}}`,
			}},
		)

		rule := autogenDeploymentRule(t, policy)
		require.Len(t, rule.Spec.Variables, 1)
		assert.Equal(t, `Object.metadata{labels: {'team': 'dev'}}`, rule.Spec.Variables[0].Expression)

		res := evaluateAutogenRule(t, rule)
		require.NoError(t, res.Error)
		patchedLabels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "metadata", "labels")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "dev", patchedLabels["team"])
	})

	t.Run("shared dyn(variables).podMetadata and ApplyConfiguration", func(t *testing.T) {
		policy := autogenDeploymentPolicy(
			[]admissionregistrationv1alpha1.Mutation{
				{
					PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
					JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
						Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: dyn(variables).podMetadata}}]`,
					},
				},
				{
					PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
					ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: (variables).podMetadata}`},
				},
			},
			[]admissionregistrationv1.Variable{{
				Name:       "podMetadata",
				Expression: `Object.metadata{labels: {'team': 'dev'}}`,
			}},
		)

		rule := autogenDeploymentRule(t, policy)
		res := evaluateAutogenRule(t, rule)
		require.NoError(t, res.Error)
		patchedLabels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "metadata", "labels")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "dev", patchedLabels["team"])
		templateLabels, found, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "dev", templateLabels["team"])
	})

	t.Run("shared dyn(variables) raw and escaped index access", func(t *testing.T) {
		policy := autogenDeploymentPolicy(
			[]admissionregistrationv1alpha1.Mutation{
				{
					PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
					JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
						Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: dyn(variables)[r'podMetadata']}}]`,
					},
				},
				{
					PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
					ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: dyn(variables)['pod\u004detadata']}`},
				},
			},
			[]admissionregistrationv1.Variable{{
				Name:       "podMetadata",
				Expression: `Object.metadata{labels: {'team': 'dev'}}`,
			}},
		)

		rule := autogenDeploymentRule(t, policy)
		res := evaluateAutogenRule(t, rule)
		require.NoError(t, res.Error)
		patchedLabels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "metadata", "labels")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "dev", patchedLabels["team"])
		templateLabels, found, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "dev", templateLabels["team"])
	})

	t.Run("opaque cel.bind JSONPatch consumer preserves pod-shaped type", func(t *testing.T) {
		policy := autogenDeploymentPolicy(
			[]admissionregistrationv1alpha1.Mutation{
				{
					PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
					JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
						Expression: `cel.bind(v, variables, [JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: v.podMetadata}}])`,
					},
				},
				{
					PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
					ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.podMetadata}`},
				},
			},
			[]admissionregistrationv1.Variable{{
				Name:       "podMetadata",
				Expression: `Object.metadata{labels: {'team': 'dev'}}`,
			}},
		)

		rule := autogenDeploymentRule(t, policy)
		res := evaluateAutogenRule(t, rule)
		require.NoError(t, res.Error)
		patchedLabels, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "metadata", "labels")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "dev", patchedLabels["team"])
		templateLabels, found, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "dev", templateLabels["team"])
	})
}

// TestEvaluateAutogenScopedVariablesComprehension verifies that a local
// comprehension iterator named `variables` is not treated as a policy-level
// variable reference, while policy-level direct and optional selectors in the
// same expression still compile and evaluate correctly.
func TestEvaluateAutogenScopedVariablesComprehension(t *testing.T) {
	policy := autogenDeploymentPolicy(
		[]admissionregistrationv1alpha1.Mutation{
			{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
					Expression: `[JSONPatch{op: "add", path: "/metadata/labels/local", value: [{'meta': 'local-ok'}].map(variables, variables.meta)[0]}, JSONPatch{op: "add", path: "/metadata/labels/pod", value: Object{metadata: variables.?meta.value()}}]`,
				},
			},
			{
				PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: Object.metadata{annotations: {'local': [{'meta': 'local-ok'}].map(variables, variables.meta)[0]}, labels: variables.?meta.value().labels}}`},
			},
		},
		[]admissionregistrationv1.Variable{{
			Name:       "meta",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}},
	)

	rule := autogenDeploymentRule(t, policy)
	res := evaluateAutogenRule(t, rule)
	require.NoError(t, res.Error)
	localVal, found, err := unstructured.NestedString(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "local")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "local-ok", localVal)
	templateLabels, found, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "dev", templateLabels["team"])
	templateAnns, found, err := unstructured.NestedStringMap(res.PatchedResource.Object, "spec", "template", "metadata", "annotations")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "local-ok", templateAnns["local"])
}

// TestEvaluateAutogenSharedLeafReadEvaluatesOnce: reading a label out of a
// shared metadata variable needs no template-typed copy, so a variable with a
// side effect runs once and both mutations see the same value.
func TestEvaluateAutogenSharedLeafReadEvaluatesOnce(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"id": "id-%d"}`, posts.Add(1))
	}))
	defer server.Close()
	// the default blocklist rejects the loopback test server
	blocked := strings.Join(toggle.HTTPBlocklist.Values(), ",")
	require.NoError(t, toggle.HTTPBlocklist.Parse("169.254.169.254/32"))
	defer func() { require.NoError(t, toggle.HTTPBlocklist.Parse(blocked)) }()

	policy := autogenDeploymentPolicy(
		[]admissionregistrationv1alpha1.Mutation{
			{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
					Expression: `[JSONPatch{op: "add", path: "/metadata/labels/team", value: variables.meta.labels.team}]`,
				},
			},
			{
				PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
					Expression: `Object{spec: Object.spec{nodeSelector: {'team': variables.meta.labels.team}}}`,
				},
			},
		},
		[]admissionregistrationv1.Variable{{
			Name:       "meta",
			Expression: `Object.metadata{labels: {'team': string(http.Post("` + server.URL + `", {}).id)}}`,
		}},
	)

	rule := autogenDeploymentRule(t, policy)
	require.Len(t, rule.Spec.Variables, 1)

	res := evaluateAutogenRule(t, rule)
	require.NoError(t, res.Error)
	assert.Equal(t, int32(1), posts.Load())
	label, _, err := unstructured.NestedString(res.PatchedResource.Object, "spec", "template", "metadata", "labels", "team")
	require.NoError(t, err)
	selector, _, err := unstructured.NestedString(res.PatchedResource.Object, "spec", "template", "spec", "nodeSelector", "team")
	require.NoError(t, err)
	assert.Equal(t, "id-1", label)
	assert.Equal(t, "id-1", selector)
}

// TestEvaluateAutogenLabelsKeyHoldingConstructor: a field named labels can hold
// a constructor, so reading it still needs the template-typed copy.
func TestEvaluateAutogenLabelsKeyHoldingConstructor(t *testing.T) {
	expression := `Object{metadata: variables.holder.labels}`
	policy := autogenDeploymentPolicy(
		[]admissionregistrationv1alpha1.Mutation{
			{
				PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
					Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: ` + expression + `}]`,
				},
			},
			{
				PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: expression},
			},
		},
		[]admissionregistrationv1.Variable{{
			Name:       "holder",
			Expression: `{'labels': Object.metadata{labels: {'team': 'dev'}}}`,
		}},
	)

	rule := autogenDeploymentRule(t, policy)
	require.Len(t, rule.Spec.Variables, 2)

	res := evaluateAutogenRule(t, rule)
	require.NoError(t, res.Error)
	labels, _, err := unstructured.NestedMap(res.PatchedResource.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	assert.Equal(t, "dev", labels["team"])
}
