package imageverify

import (
	"context"
	"encoding/json"
	"fmt"

	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	ggcrtypes "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"golang.org/x/sync/errgroup"
)

// maxIndexChildConcurrency bounds how many platform images of one index are
// verified at the same time, so a large index can't flood the registry.
const maxIndexChildConcurrency = 4

// unknownPlatform marks the attestation manifests BuildKit adds to an index.
const unknownPlatform = "unknown"

// imageIndexChildren returns the digests of the platform images in img's image
// index, in index order. It returns nothing when img isn't an index. Attestation
// manifests and nested indexes are skipped: a node never runs them.
func imageIndexChildren(img *imagedataloader.ImageData) ([]string, error) {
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
	var digests []string
	for _, desc := range index.Manifests {
		if describesPlatformImage(desc) {
			digests = append(digests, desc.Digest.String())
		}
	}
	return digests, nil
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
