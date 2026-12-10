package evaluator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	engine "github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
)

// probeDigest stands in for the digest a field would be pinned to, to find out whether an image
// extractor reads the field.
var probeDigest = "@sha256:" + strings.Repeat("0", 64)

var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

// pinExtractedImages calls pin for every field of resource that one of extractors reads an
// unpinned, matching image from. An extractor returns images but not where they come from, so
// each field holding such an image is given a digest in a copy of the resource and extracted
// again, and is pinned only if that value comes back. This leaves alone a field the extractors do
// not read, and also one they stop returning once pinned, as pinning it would take the image out
// of verification. An image an extractor computes has no field to patch.
//
// bind, if not nil, adds the variables and libraries to the data of each extraction.
func (c *compiledPolicy) pinExtractedImages(
	ctx context.Context,
	data map[string]any,
	bind func(map[string]any),
	extractors map[string]engine.ImageExtractor,
	resource unstructured.Unstructured,
	handled sets.Set[string],
	pin func(pointer, image string),
) error {
	if bind != nil {
		bind(data)
	}
	extracted, err := engine.ExtractImages(ctx, data, extractors)
	if err != nil {
		return fmt.Errorf("failed to extract images: %w", err)
	}
	wanted := sets.New[string]()
	for _, images := range extracted {
		for _, image := range images {
			if strings.Contains(image, "@") {
				continue
			}
			if apply, err := matching.MatchImage(ctx, image, c.matchImageReferences...); err != nil {
				return err
			} else if apply {
				wanted.Insert(image)
			}
		}
	}
	if wanted.Len() == 0 {
		return nil
	}

	object := resource.DeepCopy().Object
	probed := maps.Clone(data)
	probed[engine.ObjectKey] = object
	// extractors can read the same object through request.object
	if request, ok := data[engine.RequestKey].(map[string]any); ok && request["object"] != nil {
		request = maps.Clone(request)
		request["object"] = object
		probed[engine.RequestKey] = request
	}
	reads := func(image string) (bool, error) {
		// variables are cached once read, so each extraction needs its own
		if bind != nil {
			bind(probed)
		}
		found, err := engine.ExtractImages(ctx, probed, extractors)
		if err != nil {
			return false, fmt.Errorf("failed to locate image %s: %w", image, err)
		}
		for _, images := range found {
			if slices.Contains(images, image+probeDigest) {
				return true, nil
			}
		}
		return false, nil
	}

	var walk func(pointer string, value any, set func(string)) error
	walk = func(pointer string, value any, set func(string)) error {
		switch value := value.(type) {
		case map[string]any:
			// sorted so that patches and errors come out in the same order every time
			for _, key := range slices.Sorted(maps.Keys(value)) {
				if err := walk(pointer+"/"+pointerEscaper.Replace(key), value[key], func(s string) { value[key] = s }); err != nil {
					return err
				}
			}
		case []any:
			for i := range value {
				if err := walk(pointer+"/"+strconv.Itoa(i), value[i], func(s string) { value[i] = s }); err != nil {
					return err
				}
			}
		case string:
			if !wanted.Has(value) || handled.Has(pointer) {
				return nil
			}
			set(value + probeDigest)
			found, err := reads(value)
			set(value)
			if err != nil {
				return err
			}
			if found {
				pin(pointer, value)
			}
		}
		return nil
	}
	return walk("", object, nil)
}
