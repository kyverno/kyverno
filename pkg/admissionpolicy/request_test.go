package admissionpolicy

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
)

func TestNamespaceAdmissionRequestNamespace(t *testing.T) {
	resource := unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]interface{}{"name": "team"}}}
	for _, tc := range []struct {
		name              string
		op                admission.Operation
		subresource, want string
	}{
		{"create", admission.Create, "", ""},
		{"update", admission.Update, "", "team"},
		{"delete", admission.Delete, "", "team"},
		{"subresource create", admission.Create, "status", "team"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAdmissionAttributes(resource, nil, schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}, tc.subresource, tc.op, nil)
			if a.GetNamespace() != tc.want {
				t.Fatalf("namespace = %q, want %q", a.GetNamespace(), tc.want)
			}
			if (a.GetObject() == nil) != (tc.op == admission.Delete) {
				t.Fatalf("incorrect object for %s", tc.op)
			}
			if (a.GetOldObject() != nil) != (tc.op == admission.Delete || tc.op == admission.Update) {
				t.Fatalf("incorrect oldObject for %s", tc.op)
			}
		})
	}
}

func TestSubresourceAdmissionRequestKeepsResponseAndEndpointIdentity(t *testing.T) {
	resource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "shared", "namespace": "default"},
	}}
	parent := schema.GroupVersionResource{Group: "alpha.example.com", Version: "v1", Resource: "widgets"}
	attributes := newAdmissionAttributes(resource, nil, parent, "status", admission.Update, nil)
	if attributes.GetKind() != (schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}) || attributes.GetResource() != parent || attributes.GetSubresource() != "status" {
		t.Fatalf("incorrect request identity: kind %v, resource %v, subresource %q", attributes.GetKind(), attributes.GetResource(), attributes.GetSubresource())
	}
	object := attributes.GetObject().(*unstructured.Unstructured)
	if object.GetAPIVersion() != "v1" {
		t.Fatalf("response apiVersion = %q, want v1", object.GetAPIVersion())
	}
}
