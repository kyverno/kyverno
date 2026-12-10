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

// extractorProbe marks a field to find out whether an image extractor reads it. It is short and
// valid in a tag or a repository name, so the marked value still parses as an image reference.
const extractorProbe = "-kvp"

var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

// pinExtractedImages calls pin for every field of resource that one of extractors reads an
// unpinned, matching image from. An extractor returns images but not where they come from, so
// each field holding such an image is marked in a copy of the resource and extracted again: the
// field is read if the marked value comes back. An image an extractor computes, rather than
// reads as it is, has no field to patch.
func (c *compiledPolicy) pinExtractedImages(
	ctx context.Context,
	data map[string]any,
	extractors map[string]engine.ImageExtractor,
	resource unstructured.Unstructured,
	handled sets.Set[string],
	pin func(pointer, image string),
) error {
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
	reads := func(image string) (bool, error) {
		found, err := engine.ExtractImages(ctx, probed, extractors)
		if err != nil {
			return false, fmt.Errorf("failed to locate image %s: %w", image, err)
		}
		for _, images := range found {
			if slices.Contains(images, image+extractorProbe) {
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
			set(value + extractorProbe)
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
