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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
			validation, err := Validate(engineapi.NewValidatingAdmissionPolicyData(&validating), *resource, gvr, nil, nil, nil, true, subresource, admission.Create)
			assert.NilError(t, err)
			mutation, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(&mutating), *resource, gvr, nil, nil, nil, true, false, subresource, admission.Create)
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
