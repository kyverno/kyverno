package evaluator

import (
	"context"
	"maps"

	engine "github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/config"
	apiutils "github.com/kyverno/kyverno/pkg/utils/api"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/admission"
)

// An update that leaves an image as it was must not be made to change it: the field can be
// immutable, as a Job's pod template is, and elsewhere pinning it would roll out an image the
// request never asked for. Such images are neither pinned nor required to have a digest. They are
// still verified like any other.

// previousImages returns the standard image fields of the object an UPDATE replaces, keyed by
// category and container name like those of the new object. It is nil for other operations.
func previousImages(attr admission.Attributes, cfg config.Configuration) (map[string]map[string]apiutils.ImageInfo, error) {
	if attr == nil || attr.GetOperation() != admission.Update {
		return nil, nil
	}
	old, ok := attr.GetOldObject().(*unstructured.Unstructured)
	if !ok || old == nil || len(old.Object) == 0 {
		return nil, nil
	}
	return apiutils.ExtractImagesFromResource(*old, cfg)
}

// unchangedImages returns the images that extractors read from the object an UPDATE replaces. It
// is empty for other operations, and when they cannot be read from that object, so that every
// image then needs a digest.
func unchangedImages(ctx context.Context, attr admission.Attributes, data map[string]any, extractors map[string]engine.ImageExtractor) sets.Set[string] {
	unchanged := sets.New[string]()
	if attr == nil || attr.GetOperation() != admission.Update || data[engine.OldObjectKey] == nil {
		return unchanged
	}
	before := maps.Clone(data)
	before[engine.ObjectKey] = data[engine.OldObjectKey]
	// extractors can read the same object through request.object
	if request, ok := data[engine.RequestKey].(map[string]any); ok {
		request = maps.Clone(request)
		request["object"] = data[engine.OldObjectKey]
		before[engine.RequestKey] = request
	}
	images, err := engine.ExtractImages(ctx, before, extractors)
	if err != nil {
		return unchanged
	}
	for _, list := range images {
		unchanged.Insert(list...)
	}
	return unchanged
}
