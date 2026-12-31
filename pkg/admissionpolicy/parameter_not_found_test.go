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
	t.Parallel()

	for _, tc := range []struct {
		name             string
		action           admissionregistrationv1.ParameterNotFoundActionType
		failurePolicy    *admissionregistrationv1.FailurePolicyType
		selector         bool
		bindExisting     bool
		validationStatus engineapi.RuleStatus
		mutationStatus   engineapi.RuleStatus
		wantReplicas     int64
	}{
		{"allow missing name", admissionregistrationv1.AllowAction, ptr.To(admissionregistrationv1.Fail), false, false, engineapi.RuleStatusPass, engineapi.RuleStatusPass, 10},
		{"allow empty selector match", admissionregistrationv1.AllowAction, ptr.To(admissionregistrationv1.Fail), true, false, engineapi.RuleStatusPass, engineapi.RuleStatusPass, 10},
		{"deny missing name", admissionregistrationv1.DenyAction, ptr.To(admissionregistrationv1.Fail), false, false, engineapi.RuleStatusError, engineapi.RuleStatusError, 10},
		{"deny with default failure policy", admissionregistrationv1.DenyAction, nil, true, false, engineapi.RuleStatusError, engineapi.RuleStatusError, 10},
		{"deny with ignore failure policy", admissionregistrationv1.DenyAction, ptr.To(admissionregistrationv1.Ignore), true, false, engineapi.RuleStatusSkip, engineapi.RuleStatusSkip, 10},
		{"allow preserves previous result", admissionregistrationv1.AllowAction, ptr.To(admissionregistrationv1.Fail), false, true, engineapi.RuleStatusFail, engineapi.RuleStatusPass, 99},
		{"deny discards previous mutation", admissionregistrationv1.DenyAction, ptr.To(admissionregistrationv1.Fail), true, true, engineapi.RuleStatusError, engineapi.RuleStatusError, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			resource := unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "apps/v1", "kind": "Deployment",
				"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
				"spec":     map[string]interface{}{"replicas": int64(10)},
			}}
			param := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]interface{}{"name": "limits", "namespace": "default"},
			}}
			gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
			ref := &admissionregistrationv1.ParamRef{
				Namespace: "default", Name: "missing", ParameterNotFoundAction: ptr.To(tc.action),
			}
			if tc.selector {
				ref.Name = ""
				ref.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"purpose": "limits"}}
			}
			existingRef := &admissionregistrationv1.ParamRef{Namespace: "default", Name: "limits"}

			t.Run("validation", func(t *testing.T) {
				policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "check-limits"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy: tc.failurePolicy,
						Validations:   []admissionregistrationv1.Validation{{Expression: "false"}},
					},
				}
				binding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName: policy.Name, ParamRef: ref,
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					},
				}
				data := engineapi.NewValidatingAdmissionPolicyData(policy)
				if tc.bindExisting {
					existing := *binding.DeepCopy()
					existing.Name = "existing"
					existing.Spec.ParamRef = existingRef
					data.AddBinding(existing)
				}
				data.AddBinding(binding)
				data.AddParam(param)
				response, err := Validate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true)
				require.NoError(t, err)
				require.Len(t, response.PolicyResponse.Rules, 1)
				require.Equal(t, tc.validationStatus, response.PolicyResponse.Rules[0].Status())
			})

			t.Run("mutation", func(t *testing.T) {
				policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "set-replicas"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy: (*admissionregistrationv1beta1.FailurePolicyType)(tc.failurePolicy),
						Mutations: []admissionregistrationv1beta1.Mutation{{
							PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
						}},
					},
				}
				binding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
						PolicyName: policy.Name, ParamRef: convertParamRefToBeta(ref),
					},
				}
				data := engineapi.NewMutatingAdmissionPolicyData(policy)
				if tc.bindExisting {
					existing := *binding.DeepCopy()
					existing.Name = "existing"
					existing.Spec.ParamRef = convertParamRefToBeta(existingRef)
					data.AddBinding(existing)
				}
				data.AddBinding(binding)
				data.AddParam(param)
				response, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
				require.NoError(t, err)
				require.Len(t, response.PolicyResponse.Rules, 1)
				require.Equal(t, tc.mutationStatus, response.PolicyResponse.Rules[0].Status())
				replicas, found, err := unstructured.NestedInt64(response.PatchedResource.Object, "spec", "replicas")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, tc.wantReplicas, replicas)
			})
		})
	}
}
