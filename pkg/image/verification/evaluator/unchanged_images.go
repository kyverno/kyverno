package evaluator

import (
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/admission"
)

// An update that leaves an image as it was must not be made to change it: the field can be
// immutable, as a Job's pod template is, and elsewhere pinning it would roll out an image the
// request never asked for. Such images are neither pinned nor required to have a digest. They are
// still verified like any other.

// imageField is one of the well-known image fields of an object.
type imageField struct {
	pointer string
	image   string
}

// podSpecPaths is where each kind with well-known image fields keeps its pod spec, as
// pkg/utils/api has it.
var podSpecPaths = map[string][]string{
	"Pod":                   {"spec"},
	"DaemonSet":             {"spec", "template", "spec"},
	"Deployment":            {"spec", "template", "spec"},
	"Job":                   {"spec", "template", "spec"},
	"ReplicaSet":            {"spec", "template", "spec"},
	"ReplicationController": {"spec", "template", "spec"},
	"StatefulSet":           {"spec", "template", "spec"},
	"CronJob":               {"spec", "jobTemplate", "spec", "template", "spec"},
}

// imageFields returns the well-known image fields of object, keyed by list and the name of the
// container or volume, which unlike a list index survives reordering. The images are not parsed,
// so one that is malformed does not hide the others.
func imageFields(object runtime.Object) map[string]imageField {
	u, ok := object.(*unstructured.Unstructured)
	if !ok || u == nil {
		return nil
	}
	path, ok := podSpecPaths[u.GetKind()]
	if !ok {
		return nil
	}
	fields := map[string]imageField{}
	for list, imagePath := range map[string][]string{
		"initContainers":      {"image"},
		"containers":          {"image"},
		"ephemeralContainers": {"image"},
		"volumes":             {"image", "reference"},
	} {
		value, _, _ := unstructured.NestedFieldNoCopy(u.Object, append(slices.Clone(path), list)...)
		items, _ := value.([]any)
		for i, item := range items {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			image, ok, _ := unstructured.NestedString(entry, imagePath...)
			if !ok {
				continue
			}
			name, _ := entry["name"].(string)
			fields[list+"/"+name] = imageField{
				pointer: "/" + strings.Join(path, "/") + "/" + list + "/" + strconv.Itoa(i) + "/" + strings.Join(imagePath, "/"),
				image:   image,
			}
		}
	}
	return fields
}

// unchangedImages compares the well-known image fields of an UPDATE with those of the object it
// replaces. It returns the pointers of the fields still holding the image they held, and the images
// that only such fields hold: one also held by a new or changed field is not exempt from anything.
// Both are empty for other operations.
func unchangedImages(attr admission.Attributes) (pointers, images sets.Set[string]) {
	pointers, images = sets.New[string](), sets.New[string]()
	if attr == nil || attr.GetOperation() != admission.Update {
		return pointers, images
	}
	before := imageFields(attr.GetOldObject())
	changed := sets.New[string]()
	for key, field := range imageFields(attr.GetObject()) {
		if old, ok := before[key]; ok && old.image == field.image {
			pointers.Insert(field.pointer)
			images.Insert(field.image)
		} else {
			changed.Insert(field.image)
		}
	}
	return pointers, images.Difference(changed)
}
