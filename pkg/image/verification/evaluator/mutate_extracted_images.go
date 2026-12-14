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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
)

// Digests that stand in for the real ones while locating fields. Each field gets its own, so that
// its presence in an extraction says that this field was read.
var probePrefix = "@sha256:" + strings.Repeat("0", 48)

func probeDigest(field int) string { return fmt.Sprintf("%s%016d", probePrefix, field) }

// withoutDigests returns the images, sorted, with their digests, real or stand-in, removed.
func withoutDigests(images []string) []string {
	out := make([]string, 0, len(images))
	for _, image := range images {
		image, _, _ = strings.Cut(image, "@")
		out = append(out, image)
	}
	slices.Sort(out)
	return out
}

// lists reports whether images holds each of want at least as often.
func lists(images, want []string) bool {
	count := map[string]int{}
	for _, image := range images {
		count[image]++
	}
	for _, image := range want {
		if count[image]--; count[image] < 0 {
			return false
		}
	}
	return true
}

// maxProbes bounds the fields pinned in one resource, and maxExtractions the search for them:
// each extraction runs over the whole resource.
const (
	maxProbes      = 100
	maxExtractions = 3 * maxProbes
)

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
// fields holding such an image are given stand-in digests in a copy of the resource, which is
// extracted again. Fields are tried in groups, halved until each is on its own, so that any number
// of copies the extractors do not read costs little. A field is pinned only if the extractors then
// read it, read every field pinned before it, and return the same images as before apart from
// digests, both with the stand-ins and with the digests that will be written. This leaves alone a
// field the extractors do not read, and one that pinning would take out of verification, alone or
// together with others. With the real digests, the policy must also still apply to the resource and
// matchImageReferences still select the image, or validation would skip it. An image an extractor computes has no field to patch. A field whose
// extraction fails is left alone too, as the digest it was given is made up and a library looking
// it up can fail for that reason only.
//
// keepPatched is false if the patches already made would take an image off an extractor's list, in
// which case no patch at all should be kept, as validation would no longer see that image.
// keepPinned is false if, with every digest written, an extractor would list an image more or less
// often than before, in which case none of the patches made here should be kept.
//
// patched holds the values of the fields pinned already, and handled the fields not to try. bind,
// if not nil, adds the variables to the data of each extraction.
func (c *compiledPolicy) pinExtractedImages(
	ctx context.Context,
	data map[string]any,
	bind func(map[string]any),
	extractors map[string]engine.ImageExtractor,
	resource unstructured.Unstructured,
	handled sets.Set[string],
	patched map[string]string,
	pin func(pointer, image string, safe func(pinned string) bool) bool,
) (keepPatched, keepPinned bool, _ error) {
	object := resource.DeepCopy().Object
	probed := maps.Clone(data)
	probed[engine.ObjectKey] = object
	// extractors can read the object through request.object too, which validation leaves as it came
	// in the request, so it gets a copy of its own that is given the same values field by field
	type mirrored struct {
		value string
		set   func(string)
	}
	mirror := map[string]mirrored{}
	if request, ok := data[engine.RequestKey].(map[string]any); ok && request["object"] != nil {
		raw := runtime.DeepCopyJSONValue(request["object"])
		request = maps.Clone(request)
		request["object"] = raw
		probed[engine.RequestKey] = request
		_ = walkStrings("", raw, nil, func(pointer, value string, set func(string)) error {
			mirror[pointer] = mirrored{value, set}
			return nil
		})
	}
	// walk visits the strings of object with a setter that keeps request.object in step
	walk := func(visit func(string, string, func(string)) error) {
		_ = walkStrings("", object, nil, func(pointer, value string, set func(string)) error {
			if other, ok := mirror[pointer]; ok && other.value == value {
				own := set
				set = func(s string) {
					own(s)
					other.set(s)
				}
			}
			return visit(pointer, value, set)
		})
	}
	extract := func() (map[string][]string, error) {
		// variables are cached once read, so each extraction needs its own
		if bind != nil {
			bind(probed)
		}
		return engine.ExtractImages(ctx, probed, extractors)
	}

	// what the extractors list without any patch; if they fail here there is nothing to lose
	var original map[string][]string
	if len(patched) != 0 {
		original, _ = extract()
	}
	// extract from the resource as the earlier patches leave it, which is what validation sees
	walk(func(pointer, _ string, set func(string)) error {
		if pinned, ok := patched[pointer]; ok {
			set(pinned)
		}
		return nil
	})

	baseline, err := extract()
	if err != nil {
		return true, true, fmt.Errorf("failed to extract images: %w", err)
	}
	for name, images := range original {
		if !lists(withoutDigests(baseline[name]), withoutDigests(images)) {
			logging.WithName("ivpol/mutate").V(2).Info("not pinning images, the extractor would no longer list one with its digest", "extractor", name)
			return false, false, nil
		}
	}
	wanted := sets.New[string]()
	expected := map[string][]string{}
	for name, images := range baseline {
		expected[name] = withoutDigests(images)
		for _, image := range images {
			if strings.Contains(image, "@") {
				continue
			}
			if apply, err := matching.MatchImage(ctx, image, c.matchImageReferences...); err != nil {
				return true, true, err
			} else if apply {
				wanted.Insert(image)
			}
		}
	}
	if wanted.Len() == 0 {
		return true, true, nil
	}
	sameImages := func(found map[string][]string) bool {
		for name, images := range found {
			if !sets.New(withoutDigests(images)...).Equal(sets.New(expected[name]...)) {
				return false
			}
		}
		return true
	}

	type field struct {
		pointer, image string
		set            func(string)
		// the stand-in and real values of a field that got a patch
		mark, pinned string
	}
	var candidates, done []field
	walk(func(pointer, value string, set func(string)) error {
		if wanted.Has(value) && !handled.Has(pointer) {
			candidates = append(candidates, field{pointer: pointer, image: value, set: set})
		}
		return nil
	})

	fields, extractions := 0, 0
	var locate func([]field) error
	locate = func(group []field) error {
		if len(group) == 0 {
			return nil
		}
		if extractions++; extractions > maxExtractions {
			return fmt.Errorf("locating the images to pin takes more than %d extractions", maxExtractions)
		}
		for i := range group {
			fields++
			group[i].mark = group[i].image + probeDigest(fields)
			group[i].set(group[i].mark)
		}
		found, err := extract()
		returned := sets.New[string]()
		for _, images := range found {
			returned.Insert(images...)
		}
		restore := func() {
			for _, f := range group {
				f.set(f.image)
			}
		}
		if len(group) > 1 {
			read := slices.ContainsFunc(group, func(f field) bool { return returned.Has(f.mark) })
			restore()
			if err == nil && !read && sameImages(found) {
				return nil
			}
			if err := locate(group[:len(group)/2]); err != nil {
				return err
			}
			return locate(group[len(group)/2:])
		}

		f := group[0]
		if err != nil {
			logging.WithName("ivpol/mutate").V(2).Info("not pinning image, extraction failed with a placeholder digest", "field", f.pointer, "error", err.Error())
			restore()
			return nil
		}
		keep := returned.Has(f.mark) && sameImages(found)
		for _, d := range done {
			keep = keep && returned.Has(d.mark)
		}
		if !keep {
			restore()
			return nil
		}
		if len(done) == maxProbes {
			return fmt.Errorf("more than %d fields hold images to pin", maxProbes)
		}
		// the stand-ins are not what gets written, so check the real values too
		safe := func(pinned string) bool {
			f.set(pinned)
			for _, d := range done {
				d.set(d.pinned)
			}
			found, err := extract()
			verified := err == nil && sameImages(found)
			if verified {
				verified, err = c.applies(ctx, probed)
			}
			if verified {
				verified, err = matching.MatchImage(ctx, pinned, c.matchImageReferences...)
			}
			for _, d := range done {
				d.set(d.mark)
			}
			f.set(f.mark)
			if err != nil || !verified {
				logging.WithName("ivpol/mutate").V(2).Info("not pinning image, it would not be verified with its digest", "field", f.pointer)
				return false
			}
			f.pinned = pinned
			return true
		}
		if !pin(f.pointer, f.image, safe) {
			restore()
			return nil
		}
		done = append(done, f)
		return nil
	}
	located := locate(candidates)
	if len(done) == 0 {
		return true, true, located
	}
	// counted only now: distinct() lists an image twice while just one of its fields is pinned
	for _, d := range done {
		d.set(d.pinned)
	}
	found, err := extract()
	if err != nil {
		return true, false, located
	}
	for name, images := range found {
		if !slices.Equal(withoutDigests(images), expected[name]) {
			logging.WithName("ivpol/mutate").V(2).Info("not pinning extracted images, the extractor would list them differently", "extractor", name)
			return true, false, located
		}
	}
	return true, true, located
}
