package imageverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/trace"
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

// noPlatformLabel names an index entry without a platform in traces.
const noPlatformLabel = "(no platform)"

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
// single image, it is the image itself when its config matches arch. An index
// entry without a platform matches every arch, since a runtime may pull it on
// any node; it comes after the entries whose platform matches. For an index,
// digests lists every platform image, and matchedDigests the matching ones. It
// traces which platforms matched.
func (f *IvFuncs) platformRefs(ctx context.Context, image, arch string) (refs, digests, matchedDigests []string, isIndex bool, err error) {
	img, err := f.pinnedImage(ctx, image)
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("failed to get imagedata: %v", err)
	}
	var matched, seen []string
	if img.ImageIndex == nil {
		if cfg := img.ConfigData; cfg != nil {
			platform := gcrv1.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant}
			seen = append(seen, platform.String())
			if matchesArch(platform, arch) {
				refs, matched = []string{image}, []string{platform.String()}
			}
		}
	} else {
		isIndex = true
		images, err := platformImages(img)
		if err != nil {
			return nil, nil, nil, true, fmt.Errorf("failed to read image index: %w", err)
		}
		repo := img.NameRef().Context()
		var anyPlatform []gcrv1.Descriptor
		for _, desc := range images {
			digests = append(digests, desc.Digest.String())
			if desc.Platform == nil {
				seen = append(seen, noPlatformLabel)
				anyPlatform = append(anyPlatform, desc)
				continue
			}
			seen = append(seen, desc.Platform.String())
			if matchesArch(*desc.Platform, arch) {
				refs = append(refs, repo.Digest(desc.Digest.String()).String())
				matchedDigests = append(matchedDigests, desc.Digest.String())
				matched = append(matched, desc.Platform.String()+" "+desc.Digest.String())
			}
		}
		for _, desc := range anyPlatform {
			refs = append(refs, repo.Digest(desc.Digest.String()).String())
			matchedDigests = append(matchedDigests, desc.Digest.String())
			matched = append(matched, noPlatformLabel+" "+desc.Digest.String())
		}
	}
	if f.tracing() {
		if len(refs) == 0 {
			f.traceStep(trace.VerificationStep{Path: trace.VerifyPathNoPlatform, Detail: fmt.Sprintf("no platform matches %q; the image has %s", arch, joinOrNone(seen))})
		} else {
			detail := fmt.Sprintf("%q matches %s", arch, strings.Join(matched, ", "))
			if isIndex {
				detail += "; the index digest is checked first, since an attestation on it covers every platform"
			}
			f.traceStep(trace.VerificationStep{Path: trace.VerifyPathArch, Detail: detail})
		}
	}
	return refs, digests, matchedDigests, isIndex, nil
}

func joinOrNone(s []string) string {
	if len(s) == 0 {
		return "no platform"
	}
	return strings.Join(s, ", ")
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
	refs, digests, matchedDigests, isIndex, err := f.platformRefs(ctx, image, arch)
	// An index that nests an index can still verify by evidence on the index
	// digest; only its platform images aren't checked.
	var nested error
	if err != nil {
		if !isIndex || !errors.Is(err, errNestedIndex) {
			return 0, err
		}
		nested = err
	}
	// Bind the results to the digest the image resolves to now, even when
	// nothing is recorded, so results for a digest the tag no longer points to
	// don't count.
	if img, err := f.pinnedImage(ctx, image); err == nil {
		f.verifications.Resolve(image, resolvedRef(image, img))
	}
	count, viaIndex := 0, 0
	if len(refs) == 0 && nested == nil {
		f.diagnostics.record(image, "", "", fmt.Errorf("image has no platform matching %q", arch))
	} else {
		for _, attestor := range attestors {
			one := []v1beta1.Attestor{attestor}
			if isIndex {
				if n, err := verify(image, one); err != nil {
					return 0, err
				} else if n == 1 {
					count++
					viaIndex++
					continue
				}
			}
			if nested != nil {
				f.diagnostics.record(image, attestor.Name, "", nested)
				continue
			}
			verified := true
			for _, ref := range refs {
				// The parent descriptor's media type isn't trusted: an index can
				// advertise a nested index as an image manifest. Evidence on a
				// nested index doesn't cover the images a runtime pulls from it.
				child, err := f.getImage(ctx, ref)
				if err != nil {
					return 0, fmt.Errorf("platform image %s: failed to get imagedata: %w", ref, err)
				}
				if child.ImageIndex != nil {
					nestedErr := fmt.Errorf("platform image %s: %w, whose platform images Kyverno doesn't verify", ref, errNestedIndex)
					f.diagnostics.record(image, attestor.Name, "", nestedErr)
					f.traceStep(trace.VerificationStep{Path: trace.VerifyPathPlatformImage, Image: ref, Attestor: attestor.Name, Result: trace.StepFail, Detail: nestedErr.Error()})
					verified = false
					break
				}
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
	// For EnforceRequired, a pass covers only the platforms matching arch. It
	// counts for the whole image when it came from the image itself: the index
	// digest for every attestor, or a single image matching arch. Otherwise it
	// is recorded per platform image digest, and the image counts as verified
	// once checks pass for all of them.
	if len(attestors) == 0 || (len(refs) == 0 && nested == nil) {
		return count, nil
	}
	switch {
	case count != len(attestors):
		f.verifications.Record(image, false)
	case !isIndex || viaIndex == len(attestors):
		f.verifications.Record(image, true)
	default:
		f.verifications.RecordPlatforms(image, digests, matchedDigests)
	}
	return count, nil
}

// payloadForArch returns the payload of attestation for the first platform of
// image matching arch, preferring an entry whose platform matches over one
// without a platform. When that platform image wasn't verified in this request,
// for example after a cache hit on the index, it verifies it with the attestors
// the policy used for image. It returns the index's payload only when the index
// itself carries the attestation, never a payload verified on another platform.
func (f *IvFuncs) payloadForArch(ctx context.Context, image, attestation, arch string) (any, error) {
	refs, _, _, isIndex, err := f.platformRefs(ctx, image, arch)
	if err != nil {
		if isIndex && errors.Is(err, errNestedIndex) {
			// Only a payload verified on the index digest itself can be returned.
			return f.verifiedPayload(ctx, image, attestation)
		}
		return nil, err
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("image %s has no platform matching %q", image, arch)
	}
	if !isIndex {
		return f.verifiedPayload(ctx, image, attestation)
	}
	key := pendingKey(image, attestation)
	if len(refs) > 1 {
		// The matching platform images can carry different payloads, so returning
		// one of them could let a content check pass on another's document. Only a
		// payload verified on the index itself covers all of them.
		if !f.platformImagePayload[key] {
			if payload, err := f.verifiedPayload(ctx, image, attestation); err == nil {
				f.traceStep(trace.VerificationStep{Path: trace.VerifyPathPayload, Image: image, Detail: "from the index, which covers every platform"})
				return payload, nil
			}
		}
		return nil, fmt.Errorf("%q matches %d platform images of image %s, which can carry different payloads: pass an arch that matches one platform, such as linux/arm/v7", arch, len(refs), image)
	}
	child := refs[0]
	childImg, err := f.getImage(ctx, child)
	if err != nil {
		// The index payload, when this attestation verified on the index, still
		// covers the platform.
		err = fmt.Errorf("failed to get imagedata: %w", err)
	} else if childImg.ImageIndex != nil {
		// The parent descriptor's media type isn't trusted: an index can advertise
		// a nested index as an image manifest. Its payload doesn't describe the
		// images a runtime pulls from it, so only the index payload can be used.
		err = fmt.Errorf("%w, whose platform images Kyverno doesn't verify", errNestedIndex)
	} else {
		// The platform image stores payloads by type, so its payload is read only
		// when this attestation verified on it. Otherwise it may be the document
		// of another attestation of the same type.
		err = fmt.Errorf("attestation %s was not verified on platform image %s", attestation, child)
		if f.attestationVerified[pendingKey(child, attestation)] {
			var payload any
			if payload, err = f.payload(ctx, child, attestation); err == nil {
				f.traceStep(trace.VerificationStep{Path: trace.VerifyPathPayload, Image: child, Detail: "verified on this platform image earlier in the request"})
				return payload, nil
			}
		}
		if attestors, ok := f.verifiedAttestors[key]; ok {
			if n, verr := f.verifyAttestations(ctx, child, attestation, attestors, verifyMode{}); verr == nil && n > 0 {
				f.traceStep(trace.VerificationStep{Path: trace.VerifyPathPayload, Image: child, Detail: "verified on this platform image now"})
				return f.payload(ctx, child, attestation)
			}
		}
	}
	if f.platformImagePayload[key] {
		return nil, fmt.Errorf("platform image %s: %w", child, err)
	}
	f.traceStep(trace.VerificationStep{Path: trace.VerifyPathPayload, Image: image, Detail: "from the index, which covers every platform"})
	return f.verifiedPayload(ctx, image, attestation)
}

// verifiedPayload returns the payload of attestation verified on image itself.
// image stores payloads by type, so it returns one only when this attestation
// verified on image in the request, never a document another attestation of the
// same type verified there.
func (f *IvFuncs) verifiedPayload(ctx context.Context, image, attestation string) (any, error) {
	if !f.attestationVerified[pendingKey(image, attestation)] {
		return nil, fmt.Errorf("attestation %s was not verified on image %s", attestation, image)
	}
	return f.payload(ctx, image, attestation)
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
//
// attestor names the attestor verify uses, for the trace.
func (f *IvFuncs) verifyIndexChildren(
	ctx context.Context,
	img *imagedataloader.ImageData,
	attestor string,
	verify func(context.Context, *imagedataloader.ImageData) error,
) (children []*imagedataloader.ImageData, attempted bool, err error) {
	if !toggle.FromContext(ctx).EnableMultiArchImageVerification() {
		if img != nil && img.ImageIndex != nil {
			f.traceStep(trace.VerificationStep{
				Path:     trace.VerifyPathFallbackDisabled,
				Attestor: attestor,
				Detail:   "the platform images are not checked: --" + toggle.EnableMultiArchImageVerificationFlagName + "=false",
			})
		}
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
	// results and checked hold each platform image's outcome for the trace;
	// each goroutine writes only its own entries, and they are read after Wait.
	results := make([]error, len(digests))
	checked := make([]bool, len(digests))
	defer func() {
		if !f.tracing() {
			return
		}
		for i, desc := range images {
			step := trace.VerificationStep{Path: trace.VerifyPathPlatformImage, Platform: platformString(desc.Platform), Image: desc.Digest.String(), Attestor: attestor}
			if checked[i] {
				step.Result, step.Detail = stepResult(results[i])
			} else {
				step.Result, step.Detail = trace.StepNotChecked, "stopped after another platform image failed"
			}
			f.traceStep(step)
		}
	}()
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
			checked[i] = true
			child, err := f.getImage(ctx, repo.Digest(digest).String())
			if err != nil {
				results[i] = fmt.Errorf("failed to get imagedata: %w", err)
				return fmt.Errorf("platform image %s: %w", digest, results[i])
			}
			// The parent descriptor's media type isn't trusted: an index can
			// advertise a nested index as an image manifest.
			if child.ImageIndex != nil {
				results[i] = fmt.Errorf("%w, whose platform images Kyverno doesn't verify", errNestedIndex)
				return fmt.Errorf("platform image %s: %w", digest, results[i])
			}
			if err := verify(ctx, child); err != nil {
				results[i] = err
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
