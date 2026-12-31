package compiler

import (
	"testing"

	v1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCompileGeneratorInMatchConditions(t *testing.T) {
	const (
		match        = `object.metadata.namespace == "tenant"`
		apply        = `generator.Apply([])`
		clusterApply = `generator.Apply("tenant", [])`
	)
	for _, tc := range []struct {
		name, condition, exception string
		cluster, reject            bool
	}{
		{"ordinary conditions and generation", match, match, false, false},
		{"namespaced policy condition", apply, match, false, true},
		{"namespaced exception condition", match, apply, false, true},
		{"cluster ordinary conditions and generation", match, match, true, false},
		{"cluster policy condition", clusterApply, match, true, true},
		{"cluster exception condition", match, clusterApply, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := v1beta1.GeneratingPolicySpec{
				MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "policy", Expression: tc.condition}},
				Generation:      []v1beta1.Generation{{Expression: apply}},
			}
			var policy v1beta1.GeneratingPolicyLike = &v1beta1.NamespacedGeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant"}, Spec: spec,
			}
			if tc.cluster {
				spec.Generation[0].Expression = clusterApply
				policy = &v1beta1.GeneratingPolicy{Spec: spec}
			}
			exception := &v1beta1.PolicyException{Spec: v1beta1.PolicyExceptionSpec{
				MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "exception", Expression: tc.exception}},
			}}
			result, errs := NewCompiler().Compile(policy, []*v1beta1.PolicyException{exception})
			if tc.reject {
				assert.Nil(t, result)
				assert.ErrorContains(t, errs.ToAggregate(), "spec.matchConditions")
				assert.ErrorContains(t, errs.ToAggregate(), "undeclared reference to 'generator'")
			} else {
				assert.NoError(t, errs.ToAggregate())
				assert.NotNil(t, result)
			}
		})
	}
}

func TestCompile(t *testing.T) {
	t.Run("should_compile_successfully_when_valid_match_condition_provided", func(t *testing.T) {
		pol := &v1beta1.GeneratingPolicy{
			Spec: v1beta1.GeneratingPolicySpec{
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "is-namespace",
						Expression: "object.metadata.namespace == 'isolated'",
					},
				},
			},
		}
		comp := NewCompiler()

		res, errs := comp.Compile(pol, nil)
		assert.NotNil(t, res)
		assert.Nil(t, errs)
	})

	t.Run("should_fail_when_match_condition_is_empty", func(t *testing.T) {
		pol := &v1beta1.GeneratingPolicy{
			Spec: v1beta1.GeneratingPolicySpec{
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "",
						Expression: "",
					},
				},
			},
		}
		comp := NewCompiler()

		res, errs := comp.Compile(pol, nil)
		assert.Nil(t, res)
		assert.NotNil(t, errs)
	})

	t.Run("should_fail_when_variable_expression_is_invalid", func(t *testing.T) {
		pol := &v1beta1.GeneratingPolicy{
			Spec: v1beta1.GeneratingPolicySpec{
				Variables: []admissionregistrationv1.Variable{
					{
						Name:       "invalid-name",
						Expression: "invalid-expression",
					},
				},
			},
		}
		comp := NewCompiler()
		res, errs := comp.Compile(pol, nil)
		assert.Nil(t, res)
		assert.NotNil(t, errs)
	})

	t.Run("should_fail_when_generation_expression_is_invalid", func(t *testing.T) {
		pol := &v1beta1.GeneratingPolicy{
			Spec: v1beta1.GeneratingPolicySpec{
				Generation: []v1beta1.Generation{
					{
						Expression: "invalid-generation",
					},
				},
			},
		}
		comp := NewCompiler()
		res, errs := comp.Compile(pol, nil)
		assert.Nil(t, res)
		assert.NotNil(t, errs)
	})

	t.Run("should_fail_when_match_condition_in_policy_exception_is_invalid", func(t *testing.T) {
		pol := &v1beta1.GeneratingPolicy{
			Spec: v1beta1.GeneratingPolicySpec{},
		}
		polexs := []*v1beta1.PolicyException{
			{
				Spec: v1beta1.PolicyExceptionSpec{
					MatchConditions: []admissionregistrationv1.MatchCondition{
						{
							Name:       "valid-exec",
							Expression: "object.metadata.namespace ==",
						},
					},
				},
			},
		}
		comp := NewCompiler()
		res, errs := comp.Compile(pol, polexs)
		assert.Nil(t, res)
		assert.NotNil(t, errs)
	})

	t.Run("should_compile_successfully_with_valid_policy_exception_conditions", func(t *testing.T) {
		pol := &v1beta1.GeneratingPolicy{
			Spec: v1beta1.GeneratingPolicySpec{},
		}
		polexs := []*v1beta1.PolicyException{
			{
				Spec: v1beta1.PolicyExceptionSpec{
					MatchConditions: []admissionregistrationv1.MatchCondition{
						{
							Name:       "valid-exec",
							Expression: "object.metadata.namespace == 'default'",
						},
					},
				},
			},
		}
		comp := NewCompiler()
		res, errs := comp.Compile(pol, polexs)
		assert.NotNil(t, res)
		assert.Nil(t, errs)
	})

	t.Run("should_compile_successfully_with_heterogeneous_object_literals", func(t *testing.T) {
		pol := &v1beta1.GeneratingPolicy{
			Spec: v1beta1.GeneratingPolicySpec{
				Variables: []admissionregistrationv1.Variable{
					{
						Name: "vpaConfig",
						Expression: `{
							"apiVersion": "autoscaling.k8s.io/v1",
							"kind": "VerticalPodAutoscaler",
							"metadata": {
								"name": "test-vpa",
								"namespace": "default"
							},
							"spec": {
								"startupBoost": {
									"cpu": {
										"type": "Quantity",
										"quantity": "500m",
										"durationSeconds": 20
									}
								}
							}
						}`,
					},
				},
				Generation: []v1beta1.Generation{
					{
						Expression: "generator.Apply(object.metadata.namespace, [variables.vpaConfig])",
					},
				},
			},
		}
		comp := NewCompiler()
		res, errs := comp.Compile(pol, nil)
		assert.NotNil(t, res)
		assert.Nil(t, errs)
	})

	t.Run("should_compile_successfully_with_valid_audit_annotation", func(t *testing.T) {
		pol := &v1beta1.GeneratingPolicy{
			Spec: v1beta1.GeneratingPolicySpec{
				AuditAnnotations: []admissionregistrationv1.AuditAnnotation{
					{
						Key:             "triggeredBy",
						ValueExpression: "'namespace/' + object.metadata.namespace",
					},
				},
			},
		}
		comp := NewCompiler()
		res, errs := comp.Compile(pol, nil)
		assert.NotNil(t, res)
		assert.Nil(t, errs)
	})

	t.Run("should_fail_when_audit_annotation_expression_is_invalid", func(t *testing.T) {
		pol := &v1beta1.GeneratingPolicy{
			Spec: v1beta1.GeneratingPolicySpec{
				AuditAnnotations: []admissionregistrationv1.AuditAnnotation{
					{
						Key:             "triggeredBy",
						ValueExpression: "invalid ++ expression",
					},
				},
			},
		}
		comp := NewCompiler()
		res, errs := comp.Compile(pol, nil)
		assert.Nil(t, res)
		assert.NotNil(t, errs)
	})
}
