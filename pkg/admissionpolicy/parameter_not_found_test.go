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
		name               string
		action             *admissionregistrationv1.ParameterNotFoundActionType
		failurePolicy      *admissionregistrationv1.FailurePolicyType
		selector           bool
		bindExisting       bool
		bindExistingAfter  bool
		validationStatuses []engineapi.RuleStatus
		mutationStatuses   []engineapi.RuleStatus
		wantReplicas       int64
	}{
		{"allow missing name", ptr.To(admissionregistrationv1.AllowAction), ptr.To(admissionregistrationv1.Fail), false, false, false, []engineapi.RuleStatus{engineapi.RuleStatusPass}, []engineapi.RuleStatus{engineapi.RuleStatusPass}, 10},
		{"allow empty selector match", ptr.To(admissionregistrationv1.AllowAction), ptr.To(admissionregistrationv1.Fail), true, false, false, []engineapi.RuleStatus{engineapi.RuleStatusPass}, []engineapi.RuleStatus{engineapi.RuleStatusPass}, 10},
		{"deny missing name", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Fail), false, false, false, []engineapi.RuleStatus{engineapi.RuleStatusError}, []engineapi.RuleStatus{engineapi.RuleStatusError}, 10},
		{"omitted action defaults to deny", nil, ptr.To(admissionregistrationv1.Fail), false, false, false, []engineapi.RuleStatus{engineapi.RuleStatusError}, []engineapi.RuleStatus{engineapi.RuleStatusError}, 10},
		{"omitted action with ignore failure policy", nil, ptr.To(admissionregistrationv1.Ignore), false, false, false, []engineapi.RuleStatus{engineapi.RuleStatusSkip}, []engineapi.RuleStatus{engineapi.RuleStatusSkip}, 10},
		{"deny with default failure policy", ptr.To(admissionregistrationv1.DenyAction), nil, true, false, false, []engineapi.RuleStatus{engineapi.RuleStatusError}, []engineapi.RuleStatus{engineapi.RuleStatusError}, 10},
		{"deny with ignore failure policy", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Ignore), true, false, false, []engineapi.RuleStatus{engineapi.RuleStatusSkip}, []engineapi.RuleStatus{engineapi.RuleStatusSkip}, 10},
		{"allow preserves previous result", ptr.To(admissionregistrationv1.AllowAction), ptr.To(admissionregistrationv1.Fail), false, true, false, []engineapi.RuleStatus{engineapi.RuleStatusFail}, []engineapi.RuleStatus{engineapi.RuleStatusPass}, 99},
		{"allow continues to later matching binding", ptr.To(admissionregistrationv1.AllowAction), ptr.To(admissionregistrationv1.Fail), false, false, true, []engineapi.RuleStatus{engineapi.RuleStatusFail}, []engineapi.RuleStatus{engineapi.RuleStatusPass}, 99},
		{"deny with ignore continues to later matching binding", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Ignore), false, false, true, []engineapi.RuleStatus{engineapi.RuleStatusFail}, []engineapi.RuleStatus{engineapi.RuleStatusPass}, 99},
		{"deny discards previous mutation and preserves prior rule response", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Fail), true, true, false, []engineapi.RuleStatus{engineapi.RuleStatusFail, engineapi.RuleStatusError}, []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusError}, 10},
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
				Namespace: "default", Name: "missing", ParameterNotFoundAction: tc.action,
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
				if tc.bindExistingAfter {
					existing := *binding.DeepCopy()
					existing.Name = "existing"
					existing.Spec.ParamRef = existingRef
					data.AddBinding(existing)
				}
				data.AddParam(param)
				response, err := Validate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true)
				require.NoError(t, err)
				require.Len(t, response.PolicyResponse.Rules, len(tc.validationStatuses))
				for i, wantStatus := range tc.validationStatuses {
					require.Equal(t, wantStatus, response.PolicyResponse.Rules[i].Status())
				}
				if len(tc.validationStatuses) == 2 {
					require.Equal(t, "existing", response.PolicyResponse.Rules[0].ValidatingAdmissionPolicyBinding().Name)
					require.Equal(t, "missing", response.PolicyResponse.Rules[1].ValidatingAdmissionPolicyBinding().Name)
				}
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
				if tc.bindExistingAfter {
					existing := *binding.DeepCopy()
					existing.Name = "existing"
					existing.Spec.ParamRef = convertParamRefToBeta(existingRef)
					data.AddBinding(existing)
				}
				data.AddParam(param)
				response, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
				require.NoError(t, err)
				require.Len(t, response.PolicyResponse.Rules, len(tc.mutationStatuses))
				for i, wantStatus := range tc.mutationStatuses {
					require.Equal(t, wantStatus, response.PolicyResponse.Rules[i].Status())
				}
				if len(tc.mutationStatuses) == 2 {
					require.Equal(t, "existing", response.PolicyResponse.Rules[0].MutatingAdmissionPolicyBinding().Name)
					require.Equal(t, "missing", response.PolicyResponse.Rules[1].MutatingAdmissionPolicyBinding().Name)
				}
				replicas, found, err := unstructured.NestedInt64(response.PatchedResource.Object, "spec", "replicas")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, tc.wantReplicas, replicas)
			})
		})
	}
}

func TestOfflineParameterNotFoundSkipsUnmatchedPolicyConstraints(t *testing.T) {
	t.Parallel()

	resource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	podOnlyConstraints := &admissionregistrationv1.MatchResources{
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
	}
	deploymentBindingMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{"apps"},
					APIVersions: []string{"v1"},
					Resources:   []string{"deployments"},
				},
			},
		}},
	}

	for _, action := range []*admissionregistrationv1.ParameterNotFoundActionType{
		ptr.To(admissionregistrationv1.DenyAction),
		ptr.To(admissionregistrationv1.AllowAction),
		nil,
	} {
		name := "omitted"
		if action != nil {
			name = string(*action)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ref := &admissionregistrationv1.ParamRef{
				Namespace:               "default",
				Name:                    "missing",
				ParameterNotFoundAction: action,
			}

			t.Run("validation", func(t *testing.T) {
				t.Parallel()

				policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "check-pods"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
						MatchConstraints: podOnlyConstraints,
						ParamKind:        &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy:    ptr.To(admissionregistrationv1.Fail),
						Validations:      []admissionregistrationv1.Validation{{Expression: "false"}},
					},
				}
				binding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName:        policy.Name,
						MatchResources:    deploymentBindingMatch,
						ParamRef:          ref,
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					},
				}
				data := engineapi.NewValidatingAdmissionPolicyData(policy, binding)
				response, err := Validate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true)
				require.NoError(t, err)
				require.True(t, response.IsEmpty())
			})

			t.Run("mutation", func(t *testing.T) {
				t.Parallel()

				policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "mutate-pods"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
						MatchConstraints: ConvertMatchResourcesToBeta(podOnlyConstraints),
						ParamKind:        &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy:    ptr.To(admissionregistrationv1beta1.Fail),
						Mutations: []admissionregistrationv1beta1.Mutation{{
							PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
						}},
					},
				}
				binding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
						PolicyName:     policy.Name,
						MatchResources: ConvertMatchResourcesToBeta(deploymentBindingMatch),
						ParamRef:       convertParamRefToBeta(ref),
					},
				}
				data := engineapi.NewMutatingAdmissionPolicyData(policy, binding)
				response, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
				require.NoError(t, err)
				require.True(t, response.IsEmpty())
			})
		})
	}
}
