package imageverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"golang.org/x/sync/errgroup"
)

// maxIndexChildConcurrency bounds how many platform images of one index are
// verified at the same time, so a large index can't flood the registry.
const maxIndexChildConcurrency = 4

// maxPlatformImages bounds how many platform images of one index Kyverno
// verifies. An index with more fails verification, so an index from an
// untrusted registry can't make admission verify an unbounded number of images.
const maxPlatformImages = 32

// maxIndexEntries bounds how many entries of an index Kyverno reads, counting
// the attestation manifests and other entries that aren't platform images, so
// Kyverno doesn't copy a very large index from an untrusted registry.
const maxIndexEntries = 4 * maxPlatformImages

// errNestedIndex is returned for an index that nests another index. Only the
// platform-image fallback rejects such an index: evidence on the outer index
// digest still verifies it.
var errNestedIndex = errors.New("image index nests image index")

// unknownPlatform marks the attestation manifests BuildKit adds to an index.
const unknownPlatform = "unknown"

// multiArchFallbackKey marks a cached success that an attestor reached only
// through the platform images of an index. Such an entry counts only while the
// multi-arch fallback is on. The NUL byte keeps it from colliding with a
// predicate or artifact type.
const multiArchFallbackKey = "\x00kyverno.io/multi-arch-fallback"

// fallbackEntryUnusable reports whether a cached success needs the multi-arch
// fallback, which is off for this request.
func (f *IvFuncs) fallbackEntryUnusable(ctx context.Context, payloads map[string][]byte) bool {
	if _, ok := payloads[multiArchFallbackKey]; !ok {
		return false
	}
	return !toggle.FromContext(ctx).EnableMultiArchImageVerification()
}

// platformImagePayloadKey marks a cached attestation entry whose payload was
// verified on a platform image rather than on the index itself. The NUL byte
// keeps it from colliding with a predicate or artifact type.
const platformImagePayloadKey = "\x00kyverno.io/platform-image"

// platformImages returns the platform images in img's image index, in index
// order. It returns nothing when img isn't an index. Attestation manifests are
// skipped: a node never runs them. An index that nests another index fails: a
// runtime can pull a platform image from the nested index, and Kyverno doesn't
// verify those.
func platformImages(img *imagedataloader.ImageData) ([]gcrv1.Descriptor, error) {
	if img == nil || img.ImageIndex == nil {
		return nil, nil
	}
	// The loader keeps the index as decoded JSON. Count its entries before
	// copying them into descriptors.
	if parsed, ok := img.ImageIndex.(map[string]any); ok {
		if entries, ok := parsed["manifests"].([]any); ok && len(entries) > maxIndexEntries {
			return nil, fmt.Errorf("image index has %d entries, more than the %d Kyverno reads", len(entries), maxIndexEntries)
		}
	}
	raw, err := json.Marshal(img.ImageIndex)
	if err != nil {
		return nil, err
	}
	var index gcrv1.IndexManifest
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, err
	}
	if len(index.Manifests) > maxIndexEntries {
		return nil, fmt.Errorf("image index has %d entries, more than the %d Kyverno reads", len(index.Manifests), maxIndexEntries)
	}
	var images []gcrv1.Descriptor
	for _, desc := range index.Manifests {
		if desc.MediaType.IsIndex() {
			return nil, fmt.Errorf("%w %s, whose platform images Kyverno doesn't verify", errNestedIndex, desc.Digest)
		}
		if describesPlatformImage(desc) {
			images = append(images, desc)
		}
	}
	if len(images) > maxPlatformImages {
		return nil, fmt.Errorf("image index has %d platform images, more than the %d Kyverno verifies", len(images), maxPlatformImages)
	}
	return images, nil
}

// describesPlatformImage reports whether desc is a runnable image. Only an
// image manifest with an unknown platform, such as a BuildKit attestation
// manifest, is skipped. The artifactType of an entry doesn't count: containerd
// and CRI-O pick an entry by platform alone, and anyone who can push to the
// repository can set artifactType on an unsigned image.
func describesPlatformImage(desc gcrv1.Descriptor) bool {
	if !desc.MediaType.IsImage() {
		return false
	}
	if desc.Platform == nil {
		return true
	}
	return desc.Platform.OS != unknownPlatform && desc.Platform.Architecture != unknownPlatform
}

// verifyIndexChildren verifies every platform image of img's index with verify,
// in parallel, and returns their ImageData in index order. It returns
// attempted=false when the fallback is disabled or img isn't an index with
// platform images, so the caller keeps the index result. Every platform image
// must verify: the scheduler picks the node, and so the platform, after
// admission, so any of them can be pulled.
func (f *IvFuncs) verifyIndexChildren(
	ctx context.Context,
	img *imagedataloader.ImageData,
	verify func(context.Context, *imagedataloader.ImageData) error,
) (children []*imagedataloader.ImageData, attempted bool, err error) {
	if !toggle.FromContext(ctx).EnableMultiArchImageVerification() {
		return nil, false, nil
	}
	images, err := platformImages(img)
	if err != nil {
		return nil, true, fmt.Errorf("failed to read image index: %w", err)
	}
	if len(images) == 0 {
		return nil, false, nil
	}

	repo := img.NameRef().Context()
	digests := make([]string, len(images))
	for i, desc := range images {
		digests[i] = desc.Digest.String()
	}
	children = make([]*imagedataloader.ImageData, len(digests))
	// gctx only signals the remaining children to stop after the first
	// failure. Fetches use ctx, because the ImageData they produce is kept in
	// the request's ImageContext and errgroup cancels gctx when Wait returns.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxIndexChildConcurrency)
	for i, digest := range digests {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			child, err := f.getImage(ctx, repo.Digest(digest).String())
			if err != nil {
				return fmt.Errorf("platform image %s: failed to get imagedata: %w", digest, err)
			}
			// The parent descriptor's media type isn't trusted: an index can
			// advertise a nested index as an image manifest.
			if child.ImageIndex != nil {
				return fmt.Errorf("platform image %s: %w, whose platform images Kyverno doesn't verify", digest, errNestedIndex)
			}
			if err := verify(ctx, child); err != nil {
				return fmt.Errorf("platform image %s: %w", digest, err)
			}
			children[i] = child
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, true, err
	}
	return children, true, nil
}
