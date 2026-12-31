package admissionpolicy

import (
	"encoding/json"
	"testing"

	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"gotest.tools/v3/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func Test_Validate_ParamRefSelectorMatchesNoParams(t *testing.T) {
	rawPolicy := []byte(`{
  "apiVersion": "admissionregistration.k8s.io/v1",
  "kind": "ValidatingAdmissionPolicy",
  "metadata": {"name": "check-pods-with-params"},
  "spec": {
    "paramKind": {"apiVersion": "v1", "kind": "ConfigMap"},
    "matchConstraints": {
      "resourceRules": [{
        "apiGroups": [""],
        "apiVersions": ["v1"],
        "operations": ["CREATE"],
        "resources": ["pods"]
      }]
    },
    "failurePolicy": "Fail",
    "validations": [{
      "expression": "object.metadata.name == 'test-pod'"
    }]
  }
}`)
	rawResource := []byte(`{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {"name": "test-pod", "namespace": "default"}
}`)

	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	assert.NilError(t, json.Unmarshal(rawPolicy, &policy))

	allow := admissionregistrationv1.AllowAction
	binding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "binding"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: policy.Name,
			ParamRef: &admissionregistrationv1.ParamRef{
				Namespace: "default",
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"does-not-match": "true"},
				},
				ParameterNotFoundAction: &allow,
			},
		},
	}

	pod, err := kubeutils.BytesToUnstructured(rawResource)
	assert.NilError(t, err)
	gvk := pod.GroupVersionKind()
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	// param ConfigMap seeded into the fake dynamic client
	cmGVK := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "vap-params", "namespace": "default"},
		"data":       map[string]any{"key": "value"},
	}}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(cmGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{{Version: "v1", Resource: "configmaps"}: "ConfigMapList"},
		cm,
	)
	kube := kubefake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	client := dclient.NewFakeClientWithDisco(dyn, kube, namespacedDisco{dclient.NewFakeDiscoveryClient(nil)})

	data := engineapi.NewValidatingAdmissionPolicyData(&policy, binding)
	er, err := Validate(data, *pod, gvk, gvr, nil, client, nil, false)

	assert.NilError(t, err)
	assert.Equal(t, len(er.PolicyResponse.Rules), 0)
}
