package imageverify

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	ggcrtypes "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"golang.org/x/sync/errgroup"
)

// maxIndexChildConcurrency bounds how many platform images of one index are
// verified at the same time, so a large index can't flood the registry.
const maxIndexChildConcurrency = 4

// unknownPlatform marks the attestation manifests BuildKit adds to an index.
const unknownPlatform = "unknown"

// platformImagePayloadKey marks a cached attestation entry whose payload was
// verified on a platform image rather than on the index itself. The NUL byte
// keeps it from colliding with a predicate or artifact type.
const platformImagePayloadKey = "\x00kyverno.io/platform-image"

// platformImages returns the platform images in img's image index, in index
// order. It returns nothing when img isn't an index. Attestation manifests and
// nested indexes are skipped: a node never runs them.
func platformImages(img *imagedataloader.ImageData) ([]gcrv1.Descriptor, error) {
	if img == nil || img.ImageIndex == nil {
		return nil, nil
	}
	raw, err := json.Marshal(img.ImageIndex)
	if err != nil {
		return nil, err
	}
	var index gcrv1.IndexManifest
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, err
	}
	var images []gcrv1.Descriptor
	for _, desc := range index.Manifests {
		if describesPlatformImage(desc) {
			images = append(images, desc)
		}
	}
	return images, nil
}

// imageIndexChildren returns the digests of the platform images in img's image index.
func imageIndexChildren(img *imagedataloader.ImageData) ([]string, error) {
	images, err := platformImages(img)
	if err != nil {
		return nil, err
	}
	digests := make([]string, 0, len(images))
	for _, desc := range images {
		digests = append(digests, desc.Digest.String())
	}
	return digests, nil
}

// matchesArch reports whether platform matches arch. arch is an architecture
// ("arm64"), an architecture and variant ("arm/v7"), or a full platform
// ("linux/arm64", "linux/arm/v7"). An architecture without a variant matches
// every variant of it.
func matchesArch(platform gcrv1.Platform, arch string) bool {
	candidates := []string{platform.Architecture, platform.OS + "/" + platform.Architecture}
	if platform.Variant != "" {
		candidates = append(candidates,
			platform.Architecture+"/"+platform.Variant,
			platform.OS+"/"+platform.Architecture+"/"+platform.Variant,
		)
	}
	return slices.Contains(candidates, arch)
}

// platformRefs returns digest references to the images of image that match arch.
// For an index, these are its matching platform images, in index order. For a
// single image, it is the image itself when its config matches arch.
func (f *IvFuncs) platformRefs(ctx context.Context, image, arch string) (refs []string, isIndex bool, err error) {
	img, err := f.imgCtx.Get(ctx, image, WithRequestContext(ctx, f.authOpts), f.nameOpts)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get imagedata: %v", err)
	}
	if img.ImageIndex == nil {
		if cfg := img.ConfigData; cfg != nil && matchesArch(gcrv1.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant}, arch) {
			return []string{image}, false, nil
		}
		return nil, false, nil
	}
	images, err := platformImages(img)
	if err != nil {
		return nil, true, fmt.Errorf("failed to read image index: %w", err)
	}
	repo := img.NameRef().Context()
	for _, desc := range images {
		if desc.Platform != nil && matchesArch(*desc.Platform, arch) {
			refs = append(refs, repo.Digest(desc.Digest.String()).String())
		}
	}
	return refs, true, nil
}

// verifyForArch returns how many of attestors verify image for the platforms
// matching arch. An attestor verifies when it verifies the index itself, which
// covers every platform, or every platform image matching arch. An image with
// no platform matching arch verifies with no attestor.
func (f *IvFuncs) verifyForArch(
	ctx context.Context,
	image, arch string,
	attestors []v1beta1.Attestor,
	verify func(ref string, attestors []v1beta1.Attestor) (int, error),
) (int, error) {
	refs, isIndex, err := f.platformRefs(ctx, image, arch)
	if err != nil {
		return 0, err
	}
	count := 0
	if len(refs) == 0 {
		f.diagnostics.record(image, "", "", fmt.Errorf("image has no platform matching %q", arch))
	} else {
		for _, attestor := range attestors {
			one := []v1beta1.Attestor{attestor}
			if isIndex {
				if n, err := verify(image, one); err != nil {
					return 0, err
				} else if n == 1 {
					count++
					continue
				}
			}
			verified := true
			for _, ref := range refs {
				if n, err := verify(ref, one); err != nil {
					return 0, err
				} else if n != 1 {
					verified = false
					break
				}
			}
			if verified {
				count++
			}
		}
	}
	if len(attestors) > 0 {
		f.verifications.Record(image, count == len(attestors))
	}
	return count, nil
}

// payloadForArch returns the payload of attestation for the first platform of
// image matching arch. When that platform image wasn't verified in this request,
// for example after a cache hit on the index, it verifies it with the attestors
// the policy used for image. It returns the index's payload only when the index
// itself carries the attestation, never a payload verified on another platform.
func (f *IvFuncs) payloadForArch(ctx context.Context, image, attestation, arch string) (any, error) {
	refs, isIndex, err := f.platformRefs(ctx, image, arch)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("image %s has no platform matching %q", image, arch)
	}
	if !isIndex {
		return f.payload(ctx, image, attestation)
	}
	child := refs[0]
	payload, err := f.payload(ctx, child, attestation)
	if err == nil {
		return payload, nil
	}
	key := pendingKey(image, attestation)
	if attestors, ok := f.verifiedAttestors[key]; ok {
		if n, verr := f.verifyAttestations(ctx, child, attestation, attestors, verifyMode{}); verr == nil && n > 0 {
			return f.payload(ctx, child, attestation)
		}
	}
	if f.platformImagePayload[key] {
		return nil, fmt.Errorf("platform image %s: %w", child, err)
	}
	return f.payload(ctx, image, attestation)
}

// describesPlatformImage reports whether desc is a runnable image. OCI 1.1
// registries can set an index entry's artifactType to its config media type,
// so those two values still count as images.
func describesPlatformImage(desc gcrv1.Descriptor) bool {
	if !desc.MediaType.IsImage() {
		return false
	}
	switch desc.ArtifactType {
	case "", string(ggcrtypes.DockerConfigJSON), string(ggcrtypes.OCIConfigJSON):
	default:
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
	digests, err := imageIndexChildren(img)
	if err != nil {
		return nil, true, fmt.Errorf("failed to read image index: %w", err)
	}
	if len(digests) == 0 {
		return nil, false, nil
	}

	repo := img.NameRef().Context()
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
			child, err := f.imgCtx.Get(ctx, repo.Digest(digest).String(), WithRequestContext(ctx, f.authOpts), f.nameOpts)
			if err != nil {
				return fmt.Errorf("platform image %s: failed to get imagedata: %w", digest, err)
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
