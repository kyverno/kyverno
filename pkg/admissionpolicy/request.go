package admissionpolicy

import (
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
)

func newAdmissionAttributes(resource unstructured.Unstructured, oldResource *unstructured.Unstructured, gvr schema.GroupVersionResource, subresource string, operation admission.Operation, user *authenticationv1.UserInfo) admission.Attributes {
	var object, oldObject runtime.Object
	oldSrc := &resource
	if oldResource != nil {
		oldSrc = oldResource
	}
	switch operation {
	case admission.Update:
		object, oldObject = resource.DeepCopyObject(), oldSrc.DeepCopyObject()
	case admission.Delete:
		oldObject = oldSrc.DeepCopyObject()
	default:
		object = resource.DeepCopyObject()
	}
	return admission.NewAttributesRecord(object, oldObject, resource.GroupVersionKind(), resource.GetNamespace(), resource.GetName(), gvr, subresource, operation, nil, false, ResolveUser(user))
}
