package admissionpolicy

import (
	"encoding/json"
	"testing"

	"k8s.io/apiserver/pkg/admission"

	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"gotest.tools/v3/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
)

// TestAdmissionPoliciesPreserveSubresource verifies native admission policies match the endpoint rather than its response kind.
func TestAdmissionPoliciesPreserveSubresource(t *testing.T) {
	resource, err := kubeutils.BytesToUnstructured([]byte(`{"apiVersion":"autoscaling/v1","kind":"Scale","metadata":{"name":"shared","namespace":"default"},"spec":{"replicas":1}}`))
	assert.NilError(t, err)
	gvr := schema.GroupVersionResource{Group: "alpha.example.com", Version: "v1", Resource: "widgets"}
	const constraints = `"matchConstraints":{"resourceRules":[{"apiGroups":["alpha.example.com"],"apiVersions":["v1"],"operations":["CREATE"],"resources":["widgets/scale"]}]}`
	const identity = `request.resource.group == 'alpha.example.com' && request.resource.resource == 'widgets' && request.subResource == 'scale' && request.kind.group == 'autoscaling' && request.kind.kind == 'Scale'`
	var validating admissionregistrationv1.ValidatingAdmissionPolicy
	assert.NilError(t, json.Unmarshal([]byte(`{"metadata":{"name":"check-scale"},"spec":{`+constraints+`,"validations":[{"expression":"`+identity+`"}]}}`), &validating))
	var mutating admissionregistrationv1beta1.MutatingAdmissionPolicy
	assert.NilError(t, json.Unmarshal([]byte(`{"metadata":{"name":"mutate-scale"},"spec":{`+constraints+`,"failurePolicy":"Fail","mutations":[{"patchType":"JSONPatch","jsonPatch":{"expression":"`+identity+` ? [JSONPatch{op: 'replace', path: '/spec/replicas', value: 2}] : []"}}]}}`), &mutating))
	for _, subresource := range []string{"", "scale"} {
		t.Run("subresource="+subresource, func(t *testing.T) {
			validation, err := Validate(engineapi.NewValidatingAdmissionPolicyData(&validating), *resource, nil, gvr, nil, nil, nil, true, subresource, admission.Create)
			assert.NilError(t, err)
			mutation, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(&mutating), *resource, nil, gvr, nil, nil, nil, true, false, subresource, admission.Create)
			assert.NilError(t, err)
			if subresource == "" {
				assert.Equal(t, len(validation.PolicyResponse.Rules), 0)
				assert.Equal(t, len(mutation.PolicyResponse.Rules), 0)
				return
			}
			assert.Equal(t, len(validation.PolicyResponse.Rules), 1)
			assert.Equal(t, validation.PolicyResponse.Rules[0].Status(), engineapi.RuleStatusPass)
			replicas, found, err := unstructured.NestedInt64(mutation.PatchedResource.Object, "spec", "replicas")
			assert.NilError(t, err)
			assert.Assert(t, found)
			assert.Equal(t, replicas, int64(2))
		})
	}
}

// TestAdmissionPoliciesSeparateOldObjectOnUpdate verifies Validate and Mutate preserve a distinct pre-mutation oldResource for oldObject.
func TestAdmissionPoliciesSeparateOldObjectOnUpdate(t *testing.T) {
	oldResource, err := kubeutils.BytesToUnstructured([]byte(`{"apiVersion":"autoscaling/v1","kind":"Scale","metadata":{"name":"shared","namespace":"default"},"spec":{"replicas":1}}`))
	assert.NilError(t, err)
	mutatedResource, err := kubeutils.BytesToUnstructured([]byte(`{"apiVersion":"autoscaling/v1","kind":"Scale","metadata":{"name":"shared","namespace":"default"},"spec":{"replicas":2}}`))
	assert.NilError(t, err)
	gvr := schema.GroupVersionResource{Group: "alpha.example.com", Version: "v1", Resource: "widgets"}
	const constraints = `"matchConstraints":{"resourceRules":[{"apiGroups":["alpha.example.com"],"apiVersions":["v1"],"operations":["UPDATE","DELETE"],"resources":["widgets/scale"]}]}`

	for _, tc := range []struct {
		name      string
		operation admission.Operation
		expr      string
		resource  unstructured.Unstructured
		wantFail  bool
	}{
		{
			name:      "update sees distinct oldObject and fails",
			operation: admission.Update,
			expr:      "object.spec.replicas == oldObject.spec.replicas",
			resource:  *mutatedResource,
			wantFail:  true,
		},
		{
			name:      "delete sees null object and pre-mutation oldObject",
			operation: admission.Delete,
			expr:      "object == null && oldObject.spec.replicas == 1",
			resource:  *mutatedResource,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var policy admissionregistrationv1.ValidatingAdmissionPolicy
			assert.NilError(t, json.Unmarshal([]byte(`{"metadata":{"name":"check-old-scale"},"spec":{`+constraints+`,"validations":[{"expression":"`+tc.expr+`","message":"validation failed"}]}}`), &policy))
			resp, err := Validate(engineapi.NewValidatingAdmissionPolicyData(&policy), tc.resource, oldResource, gvr, nil, nil, nil, true, "scale", tc.operation)
			assert.NilError(t, err)
			assert.Equal(t, len(resp.PolicyResponse.Rules), 1)
			wantStatus := engineapi.RuleStatusPass
			if tc.wantFail {
				wantStatus = engineapi.RuleStatusFail
			}
			assert.Equal(t, resp.PolicyResponse.Rules[0].Status(), wantStatus)
		})
	}

	t.Run("mutate on update sees pre-mutation oldObject", func(t *testing.T) {
		var mapPolicy admissionregistrationv1beta1.MutatingAdmissionPolicy
		assert.NilError(t, json.Unmarshal([]byte(`{"metadata":{"name":"mutate-on-old-replicas"},"spec":{`+constraints+`,"failurePolicy":"Fail","mutations":[{"patchType":"JSONPatch","jsonPatch":{"expression":"oldObject.spec.replicas == 1 && object.spec.replicas == 2 ? [JSONPatch{op: 'replace', path: '/spec/replicas', value: 3}] : []"}}]}}`), &mapPolicy))
		mutation, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(&mapPolicy), *mutatedResource, oldResource, gvr, nil, nil, nil, true, false, "scale", admission.Update)
		assert.NilError(t, err)
		replicas, found, err := unstructured.NestedInt64(mutation.PatchedResource.Object, "spec", "replicas")
		assert.NilError(t, err)
		assert.Assert(t, found)
		assert.Equal(t, replicas, int64(3))
	})

	t.Run("delete of labeled Namespace matches namespaceSelector", func(t *testing.T) {
		nsResource, err := kubeutils.BytesToUnstructured([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"protected-ns","labels":{"env":"prod"}}}`))
		assert.NilError(t, err)
		nsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"}
		var policy admissionregistrationv1.ValidatingAdmissionPolicy
		assert.NilError(t, json.Unmarshal([]byte(`{"metadata":{"name":"deny-prod-ns-delete"},"spec":{"matchConstraints":{"namespaceSelector":{"matchLabels":{"env":"prod"}},"resourceRules":[{"apiGroups":[""],"apiVersions":["v1"],"operations":["DELETE"],"resources":["namespaces"]}]},"validations":[{"expression":"false","message":"protected namespace cannot be deleted"}]}}`), &policy))
		clusterClient := &mockDClient{kubeClient: fake.NewClientset(&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: "protected-ns", Labels: map[string]string{"env": "prod"}},
		})}
		binding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "deny-prod-ns-delete-binding"},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        policy.Name,
				ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			},
		}

		for _, tc := range []struct {
			name    string
			isFake  bool
			binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
		}{
			{name: "offline mode", isFake: true},
			{name: "cluster mode without bindings", isFake: false},
			{name: "cluster mode with binding", isFake: false, binding: &binding},
		} {
			t.Run(tc.name, func(t *testing.T) {
				policyData := engineapi.NewValidatingAdmissionPolicyData(&policy)
				if tc.binding != nil {
					policyData.AddBinding(*tc.binding)
				}
				resp, err := Validate(policyData, unstructured.Unstructured{}, nsResource, nsGVR, nil, clusterClient, nil, tc.isFake, "", admission.Delete)
				assert.NilError(t, err)
				assert.Equal(t, resp.Resource.GetName(), "protected-ns")
				assert.Equal(t, len(resp.PolicyResponse.Rules), 1)
				assert.Equal(t, resp.PolicyResponse.Rules[0].Status(), engineapi.RuleStatusFail)
			})
		}
	})
}
