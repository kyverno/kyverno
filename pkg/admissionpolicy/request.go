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
	metaSrc := &resource
	switch operation {
	case admission.Update:
		object, oldObject = resource.DeepCopyObject(), oldSrc.DeepCopyObject()
	case admission.Delete:
		oldObject = oldSrc.DeepCopyObject()
		metaSrc = oldSrc
	default:
		object = resource.DeepCopyObject()
	}
	attrNamespace := metaSrc.GetNamespace()
	if metaGVK := metaSrc.GroupVersionKind(); metaGVK.Kind == "Namespace" && metaGVK.Version == "v1" && metaGVK.Group == "" && (operation != admission.Create || subresource != "") {
		attrNamespace = metaSrc.GetName()
	}
	return admission.NewAttributesRecord(object, oldObject, metaSrc.GroupVersionKind(), attrNamespace, metaSrc.GetName(), gvr, subresource, operation, nil, false, ResolveUser(user))
}
