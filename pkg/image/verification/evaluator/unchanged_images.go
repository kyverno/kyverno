package evaluator

import (
	"strconv"
	"strings"

	"github.com/kyverno/kyverno/pkg/config"
	apiutils "github.com/kyverno/kyverno/pkg/utils/api"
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

// imageFields returns the well-known image fields of object, keyed by category and the name of the
// container or volume, which unlike a list index survives reordering.
func imageFields(object runtime.Object) map[string]imageField {
	u, ok := object.(*unstructured.Unstructured)
	if !ok || u == nil || len(u.Object) == 0 {
		return nil
	}
	// the configuration only affects how references are normalized, and they are read raw here
	extracted, err := apiutils.ExtractImagesFromResource(*u, config.NewDefaultConfiguration(false))
	if err != nil {
		return nil
	}
	fields := map[string]imageField{}
	for category, infos := range extracted {
		for _, info := range infos {
			var value any = u.Object
			name := ""
			for _, part := range strings.Split(strings.TrimPrefix(info.Pointer, "/"), "/") {
				switch node := value.(type) {
				case map[string]any:
					value = node[part]
				case []any:
					i, err := strconv.Atoi(part)
					if err != nil || i >= len(node) {
						return nil
					}
					value = node[i]
					if item, ok := value.(map[string]any); ok {
						name, _ = item["name"].(string)
					}
				}
			}
			if image, ok := value.(string); ok {
				fields[category+"/"+name] = imageField{pointer: info.Pointer, image: image}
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
