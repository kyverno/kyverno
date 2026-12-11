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
	"github.com/kyverno/kyverno/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
)

// Digests that stand in for the real ones while locating fields. Each field gets its own, so that
// its presence in an extraction says that this field was read.
var probePrefix = "@sha256:" + strings.Repeat("0", 48)

func probeDigest(field int) string { return fmt.Sprintf("%s%016d", probePrefix, field) }

// withoutProbes returns the set of images with the stand-in digests removed.
func withoutProbes(images []string) sets.Set[string] {
	out := sets.New[string]()
	for _, image := range images {
		image, _, _ = strings.Cut(image, probePrefix)
		out.Insert(image)
	}
	return out
}

// maxProbes bounds the fields located in one resource: each costs an extraction over all of it.
const maxProbes = 100

var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

// walkStrings calls visit for every string in value, in a stable order, with its JSON pointer and
// a function that replaces it.
func walkStrings(pointer string, value any, set func(string), visit func(string, string, func(string)) error) error {
	switch value := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(value)) {
			if err := walkStrings(pointer+"/"+pointerEscaper.Replace(key), value[key], func(s string) { value[key] = s }, visit); err != nil {
				return err
			}
		}
	case []any:
		for i := range value {
			if err := walkStrings(pointer+"/"+strconv.Itoa(i), value[i], func(s string) { value[i] = s }, visit); err != nil {
				return err
			}
		}
	case string:
		return visit(pointer, value, set)
	}
	return nil
}

// pinExtractedImages calls pin for every field of resource that one of extractors reads an
// unpinned, matching image from. An extractor returns images but not where they come from, so
// each field holding such an image is given a digest in a copy of the resource and extracted
// again. The copy keeps the digests of the fields already pinned, and a field is pinned only if
// the extractors then read it, read every field pinned before it, and return the same images as
// before apart from digests. This leaves alone a field the extractors do not read, and one that
// pinning would take out of verification, alone or together with others. An image an extractor
// computes has no field to patch. A field whose extraction fails is left alone too, as the digest
// it was given is made up and a library looking it up can fail for that reason only.
//
// patched holds the fields pinned already, and handled those not to try. bind, if not nil, adds
// the variables to the data of each extraction.
func (c *compiledPolicy) pinExtractedImages(
	ctx context.Context,
	data map[string]any,
	bind func(map[string]any),
	extractors map[string]engine.ImageExtractor,
	resource unstructured.Unstructured,
	handled, patched sets.Set[string],
	pin func(pointer, image string) bool,
) error {
	object := resource.DeepCopy().Object
	probed := maps.Clone(data)
	probed[engine.ObjectKey] = object
	// extractors can read the same object through request.object
	if request, ok := data[engine.RequestKey].(map[string]any); ok && request["object"] != nil {
		request = maps.Clone(request)
		request["object"] = object
		probed[engine.RequestKey] = request
	}
	extract := func() (map[string][]string, error) {
		// variables are cached once read, so each extraction needs its own
		if bind != nil {
			bind(probed)
		}
		return engine.ExtractImages(ctx, probed, extractors)
	}

	baseline, err := extract()
	if err != nil {
		return fmt.Errorf("failed to extract images: %w", err)
	}
	wanted := sets.New[string]()
	expected := map[string]sets.Set[string]{}
	for name, images := range baseline {
		expected[name] = withoutProbes(images)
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

	// start the probes from the resource as the earlier patches leave it
	fields := 0
	_ = walkStrings("", object, nil, func(pointer, value string, set func(string)) error {
		if patched.Has(pointer) {
			fields++
			set(value + probeDigest(fields))
		}
		return nil
	})

	var marked []string
	probes := 0
	return walkStrings("", object, nil, func(pointer, value string, set func(string)) error {
		if !wanted.Has(value) || handled.Has(pointer) {
			return nil
		}
		if probes++; probes > maxProbes {
			return fmt.Errorf("more than %d fields hold images to pin", maxProbes)
		}
		fields++
		mark := value + probeDigest(fields)
		set(mark)
		found, err := extract()
		if err != nil {
			logging.WithName("ivpol/mutate").V(2).Info("not pinning image, extraction failed with a placeholder digest", "field", pointer, "error", err.Error())
			set(value)
			return nil
		}
		returned := sets.New[string]()
		keep := true
		for name, images := range found {
			returned.Insert(images...)
			keep = keep && withoutProbes(images).Equal(expected[name])
		}
		if keep && returned.HasAll(append(marked, mark)...) && pin(pointer, value) {
			marked = append(marked, mark)
			return nil
		}
		set(value)
		return nil
	})
}
