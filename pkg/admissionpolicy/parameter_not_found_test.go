package admissionpolicy

import (
	"testing"

	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
)

func TestOfflineParameterNotFound(t *testing.T) {
	for _, tc := range []struct {
		name          string
		action        admissionregistrationv1.ParameterNotFoundActionType
		failurePolicy *admissionregistrationv1.FailurePolicyType
		status        engineapi.RuleStatus
	}{
		{"allow_fail", admissionregistrationv1.AllowAction, ptr.To(admissionregistrationv1.Fail), engineapi.RuleStatusPass},
		{"allow_ignore", admissionregistrationv1.AllowAction, ptr.To(admissionregistrationv1.Ignore), engineapi.RuleStatusPass},
		{"deny_fail", admissionregistrationv1.DenyAction, ptr.To(admissionregistrationv1.Fail), engineapi.RuleStatusError},
		{"deny_default_failure_policy", admissionregistrationv1.DenyAction, nil, engineapi.RuleStatusError},
		{"deny_ignore", admissionregistrationv1.DenyAction, ptr.To(admissionregistrationv1.Ignore), engineapi.RuleStatusSkip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, selector := range []bool{false, true} {
				lookup := "name"
				if selector {
					lookup = "selector"
				}
				t.Run(lookup, func(t *testing.T) {
					for _, supplied := range []string{"foreign_namespace", "wrong_name_or_label", "no_parameters"} {
						t.Run(supplied, func(t *testing.T) {
							policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
								ObjectMeta: metav1.ObjectMeta{Name: "missing-parameters"},
								Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
									ParamKind:     &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
									FailurePolicy: tc.failurePolicy,
									Validations:   []admissionregistrationv1.Validation{{Expression: "params != null"}},
								},
							}
							ref := &admissionregistrationv1.ParamRef{
								Namespace: "trusted", Name: "limits", ParameterNotFoundAction: ptr.To(tc.action),
							}
							if selector {
								ref.Name = ""
								ref.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"purpose": "limits"}}
							}
							binding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
								ObjectMeta: metav1.ObjectMeta{Name: "missing-parameters"},
								Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
									PolicyName: policy.Name, ParamRef: ref,
									ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
								},
							}
							resource := unstructured.Unstructured{Object: map[string]interface{}{
								"apiVersion": "apps/v1", "kind": "Deployment",
								"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
								"spec":     map[string]interface{}{"replicas": int64(10)},
							}}
							gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
							var param *unstructured.Unstructured
							if supplied != "no_parameters" {
								param = &unstructured.Unstructured{Object: map[string]interface{}{
									"apiVersion": "v1", "kind": "ConfigMap",
									"metadata": map[string]interface{}{"name": "limits", "namespace": "foreign", "labels": map[string]interface{}{"purpose": "limits"}},
								}}
								if supplied == "wrong_name_or_label" {
									param.SetNamespace("trusted")
									param.SetName("other")
									param.SetLabels(map[string]string{"purpose": "other"})
								}
							}
							t.Run("validation", func(t *testing.T) {
								data := engineapi.NewValidatingAdmissionPolicyData(policy, binding)
								if param != nil {
									data.AddParam(param.DeepCopy())
								}
								response, err := Validate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true)
								require.NoError(t, err)
								require.Len(t, response.PolicyResponse.Rules, 1)
								require.Equal(t, tc.status, response.PolicyResponse.Rules[0].Status())
							})
							t.Run("mutation", func(t *testing.T) {
								mutatingPolicy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
									ObjectMeta: metav1.ObjectMeta{Name: policy.Name},
									Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
										ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
										FailurePolicy: (*admissionregistrationv1beta1.FailurePolicyType)(tc.failurePolicy),
										Mutations: []admissionregistrationv1beta1.Mutation{{
											PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
											ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
										}},
									},
								}
								mutatingBinding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
									ObjectMeta: metav1.ObjectMeta{Name: binding.Name},
									Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
										PolicyName: policy.Name, ParamRef: convertParamRefToBeta(ref),
									},
								}
								data := engineapi.NewMutatingAdmissionPolicyData(mutatingPolicy, mutatingBinding)
								if param != nil {
									data.AddParam(param.DeepCopy())
								}
								response, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
								require.NoError(t, err)
								require.Len(t, response.PolicyResponse.Rules, 1)
								require.Equal(t, tc.status, response.PolicyResponse.Rules[0].Status())
								require.Equal(t, resource.Object, response.PatchedResource.Object, "missing parameters must not execute a mutation")
							})
						})
					}
				})
			}
		})
	}
}

func TestOfflineParameterNotFoundAcrossBindings(t *testing.T) {
	const (
		pass      = engineapi.RuleStatusPass
		skip      = engineapi.RuleStatusSkip
		fail      = engineapi.RuleStatusFail
		ruleError = engineapi.RuleStatusError
	)
	resource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	param := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "limits", "namespace": "trusted"},
		"data":     map[string]interface{}{"maxReplicas": "5"},
	}}

	for _, tc := range []struct {
		name           string
		action         admissionregistrationv1.ParameterNotFoundActionType
		failurePolicy  admissionregistrationv1.FailurePolicyType
		matchingFirst  bool
		wantValidation []engineapi.RuleStatus
		wantMutation   []engineapi.RuleStatus
		wantReplicas   int64
	}{
		{"allow_then_match", admissionregistrationv1.AllowAction, admissionregistrationv1.Fail, false, []engineapi.RuleStatus{pass, fail}, []engineapi.RuleStatus{pass, pass}, 5},
		{"match_then_allow", admissionregistrationv1.AllowAction, admissionregistrationv1.Fail, true, []engineapi.RuleStatus{fail, pass}, []engineapi.RuleStatus{pass, pass}, 5},
		{"deny_ignore_then_match", admissionregistrationv1.DenyAction, admissionregistrationv1.Ignore, false, []engineapi.RuleStatus{skip, fail}, []engineapi.RuleStatus{skip, pass}, 5},
		{"match_then_deny_ignore", admissionregistrationv1.DenyAction, admissionregistrationv1.Ignore, true, []engineapi.RuleStatus{fail, skip}, []engineapi.RuleStatus{pass, skip}, 5},
		{"deny_fail_before_match", admissionregistrationv1.DenyAction, admissionregistrationv1.Fail, false, []engineapi.RuleStatus{ruleError}, []engineapi.RuleStatus{ruleError}, 10},
		{"deny_fail_after_match", admissionregistrationv1.DenyAction, admissionregistrationv1.Fail, true, []engineapi.RuleStatus{fail, ruleError}, []engineapi.RuleStatus{pass, ruleError}, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			missingRef := &admissionregistrationv1.ParamRef{
				Name: "limits", Namespace: "missing", ParameterNotFoundAction: ptr.To(tc.action),
			}
			matchingRef := &admissionregistrationv1.ParamRef{
				Name: "limits", Namespace: "trusted", ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction),
			}

			t.Run("validation", func(t *testing.T) {
				policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "replica-limit"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy: ptr.To(tc.failurePolicy),
						Validations: []admissionregistrationv1.Validation{{
							Expression: "object.spec.replicas <= int(params.data.maxReplicas)",
						}},
					},
				}
				missing := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName: policy.Name, ParamRef: missingRef,
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					},
				}
				matching := *missing.DeepCopy()
				matching.Name = "matching"
				matching.Spec.ParamRef = matchingRef

				bindings := []admissionregistrationv1.ValidatingAdmissionPolicyBinding{missing, matching}
				if tc.matchingFirst {
					bindings[0], bindings[1] = bindings[1], bindings[0]
				}
				data := engineapi.NewValidatingAdmissionPolicyData(policy, bindings...)
				data.AddParam(param.DeepCopy())
				response, err := Validate(data, *resource.DeepCopy(), resource.GroupVersionKind(), gvr, nil, nil, nil, true)
				require.NoError(t, err)
				rules := response.PolicyResponse.Rules
				require.Len(t, rules, len(tc.wantValidation))
				for i, rule := range rules {
					require.Equal(t, tc.wantValidation[i], rule.Status())
					require.NotNil(t, rule.ValidatingAdmissionPolicyBinding())
					require.Equal(t, bindings[i].Name, rule.ValidatingAdmissionPolicyBinding().Name)
				}
			})

			t.Run("mutation", func(t *testing.T) {
				policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "replica-limit"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy: ptr.To(admissionregistrationv1beta1.FailurePolicyType(tc.failurePolicy)),
						Mutations: []admissionregistrationv1beta1.Mutation{{
							PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: int(params.data.maxReplicas)}}"},
						}},
					},
				}
				missing := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
						PolicyName: policy.Name, ParamRef: convertParamRefToBeta(missingRef),
					},
				}
				matching := *missing.DeepCopy()
				matching.Name = "matching"
				matching.Spec.ParamRef = convertParamRefToBeta(matchingRef)

				bindings := []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{missing, matching}
				if tc.matchingFirst {
					bindings[0], bindings[1] = bindings[1], bindings[0]
				}
				data := engineapi.NewMutatingAdmissionPolicyData(policy, bindings...)
				data.AddParam(param.DeepCopy())
				response, err := Mutate(data, *resource.DeepCopy(), resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
				require.NoError(t, err)
				rules := response.PolicyResponse.Rules
				require.Len(t, rules, len(tc.wantMutation))
				for i, rule := range rules {
					require.Equal(t, tc.wantMutation[i], rule.Status())
					require.NotNil(t, rule.MutatingAdmissionPolicyBinding())
					require.Equal(t, bindings[i].Name, rule.MutatingAdmissionPolicyBinding().Name)
				}
				replicas, found, err := unstructured.NestedInt64(response.PatchedResource.Object, "spec", "replicas")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, tc.wantReplicas, replicas)
			})
		})
	}
}
