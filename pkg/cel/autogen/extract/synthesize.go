package extract

import (
	"maps"

	celcompiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
)

var (
	podGVK = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	podGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
)

// SynthesizePodAttributes builds a v1/Pod-shaped admission.Attributes from an
// extracted pod template, reusing the real parent admission.Attributes for
// everything that isn't part of the template itself (operation, dry-run,
// user info, subresource). Either newTpl or oldTpl may be nil (e.g. CREATE
// has no old template, DELETE has no new template, and an UPDATE where the
// old and new parent objects don't have a matching number of templates can
// leave either side unmatched) - the corresponding object/oldObject is left
// as a genuine nil runtime.Object rather than an empty {apiVersion,kind} Pod
// stub, so CEL expressions like `oldObject == null` behave the same as they
// would for a real Pod on the same request.
func SynthesizePodAttributes(newTpl, oldTpl *Extracted, parent admission.Attributes) admission.Attributes {
	var newObj, oldObj runtime.Object
	var newPod, oldPod *unstructured.Unstructured
	if newTpl != nil {
		newPod = buildPod(*newTpl, parent)
		newObj = newPod
	}
	if oldTpl != nil {
		oldPod = buildPod(*oldTpl, parent)
		oldObj = oldPod
	}
	name, namespace := parent.GetName(), parent.GetNamespace()
	switch {
	case newPod != nil:
		name, namespace = newPod.GetName(), newPod.GetNamespace()
	case oldPod != nil:
		name, namespace = oldPod.GetName(), oldPod.GetNamespace()
	}
	return admission.NewAttributesRecord(
		newObj,
		oldObj,
		podGVK,
		namespace,
		name,
		podGVR,
		parent.GetSubresource(),
		parent.GetOperation(),
		parent.GetOperationOptions(),
		parent.IsDryRun(),
		parent.GetUserInfo(),
	)
}

// SynthesizePodAdmissionRequest builds an AdmissionRequest matching a
// synthesized Pod's admission.Attributes (as returned by
// SynthesizePodAttributes), so CEL expressions reading
// request.object/request.oldObject/request.kind/request.resource see the
// synthesized Pod rather than the original parent resource - mirroring what
// the object/oldObject CEL variables already get from attr. Everything else
// on the request (operation, dry-run, user info, options) is carried over
// unchanged from the real request, since none of that differs between the
// parent resource and its extracted Pod template. Returns nil if original
// is nil.
func SynthesizePodAdmissionRequest(original *admissionv1.AdmissionRequest, attr admission.Attributes) *admissionv1.AdmissionRequest {
	if original == nil {
		return nil
	}
	req := original.DeepCopy()
	gvk := metav1.GroupVersionKind(attr.GetKind())
	gvr := metav1.GroupVersionResource(attr.GetResource())
	req.Kind = gvk
	req.RequestKind = &gvk
	req.Resource = gvr
	req.RequestResource = &gvr
	req.SubResource = attr.GetSubresource()
	req.RequestSubResource = attr.GetSubresource()
	req.Name = attr.GetName()
	req.Namespace = attr.GetNamespace()
	req.Object = runtime.RawExtension{Object: attr.GetObject()}
	req.OldObject = runtime.RawExtension{Object: attr.GetOldObject()}
	return req
}

// WorkloadView is what a PolicyException sees for one extracted pod template: the workload
// itself (apiVersion, kind, metadata, status, ...) with its spec replaced by the template's pod
// spec. It mirrors what an exception sees for a built-in pod controller, where autogen rewrites
// object.spec to the pod template's spec but leaves object.metadata on the controller. The
// template's own metadata is not part of it, so a template cannot claim a name or labels its
// workload does not have. Returns nil when tpl or workload is nil or empty.
//
// The result shares its values with workload and tpl; it is only meant to be read.
func WorkloadView(tpl *Extracted, workload *unstructured.Unstructured) map[string]any {
	if tpl == nil || workload == nil || len(workload.Object) == 0 {
		return nil
	}
	view := maps.Clone(workload.Object)
	if spec, ok := tpl.Template["spec"].(map[string]any); ok {
		view["spec"] = spec
	} else {
		delete(view, "spec")
	}
	return view
}

// ExceptionTarget builds what PolicyExceptions are matched against while a policy evaluates the
// Pod synthesized from newTpl/oldTpl (the same pair given to SynthesizePodAttributes): the
// WorkloadView of each side, and the workload's own admission request with its object and
// oldObject replaced by those same views. newObj and oldObj are the admitted workload's object
// and oldObject; request builds the request variable from the workload's admission request, and
// may be nil.
//
// request.object and request.oldObject get the views too because autogen rewrites an exception's
// request.object.spec the same way as its object.spec for the built-in pod controllers: there
// both read the pod template's spec, while metadata stays the controller's.
func ExceptionTarget(newTpl, oldTpl *Extracted, newObj, oldObj *unstructured.Unstructured, request func() (map[string]any, error)) celcompiler.ExceptionTarget {
	object := WorkloadView(newTpl, newObj)
	oldObject := WorkloadView(oldTpl, oldObj)
	target := celcompiler.ExceptionTarget{
		Object:    object,
		OldObject: oldObject,
	}
	if request != nil {
		target.Request = func() (map[string]any, error) {
			base, err := request()
			if err != nil || base == nil {
				return base, err
			}
			// request may be shared by several templates: never modify what it returns
			out := maps.Clone(base)
			out["object"] = nilIfAbsent(object)
			out["oldObject"] = nilIfAbsent(oldObject)
			return out, nil
		}
	}
	return target
}

// nilIfAbsent returns object, or an untyped nil when there is none: BuildRawRequestMap keeps an
// absent side as a present null key, so has(request.object) holds on a DELETE, and a typed nil
// map would not reach CEL as null.
func nilIfAbsent(object map[string]any) any {
	if object == nil {
		return nil
	}
	return object
}

func buildPod(tpl Extracted, parent admission.Attributes) *unstructured.Unstructured {
	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
	}}
	var metadata map[string]any
	if m, ok := tpl.Template["metadata"].(map[string]any); ok {
		metadata = runtime.DeepCopyJSON(m)
	} else {
		metadata = map[string]any{}
	}
	if name, _ := metadata["name"].(string); name == "" {
		// Best-effort placeholder: the real name (if any) is derived from
		// the parent's naming convention, which is CRD-specific and out of
		// scope for this pass - see the deferred multi-template naming work.
		metadata["name"] = parent.GetName()
	}
	// A namespaced parent's controller always creates its pods in the
	// parent's own namespace, whatever the template says, so the template
	// must not be able to make the synthesized Pod look like it lives
	// somewhere else and slip past namespace-based conditions. Only a
	// cluster-scoped parent falls back to the template's namespace.
	if ns := parent.GetNamespace(); ns != "" {
		metadata["namespace"] = ns
	}
	pod.Object["metadata"] = metadata
	if spec, ok := tpl.Template["spec"].(map[string]any); ok {
		pod.Object["spec"] = runtime.DeepCopyJSON(spec)
	}
	return pod
}
