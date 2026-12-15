package imageverify

import "sync"

// ImageVerificationResults records, per image, whether a real cryptographic
// signature or attestation check succeeded. IVPOL analogue of CPOL's
// ImageVerificationMetadata (pkg/engine/api/imageverifymetadata.go).
//
// required can't trust a CEL expression's return value (that's exactly what it
// exists to distrust) so verification functions record the real outcome here
// instead, for EnforceRequired to read back.
//
// One instance is shared by every policy evaluated for the same admission
// request, so a wildcard required policy can see other policies' verifications.
// It is passed through the activation, never retained by compiled programs.
//
// Only verification functions write to it (not exposed to CEL), and Record is
// monotonic so a later no-op check can't clear an earlier genuine verification.
// Both success and failure are recorded, to tell "never checked" apart from
// "checked and failed".
//
// A check with an arch argument covers only some platform images of an index,
// so its passes are kept per platform image digest. Once checks pass for every
// platform image of the index, the image counts as verified.
//
// A tag can move between the policies of one request. Results are bound to the
// digest the image resolved to (see Resolve), and are dropped when a later check
// resolves it to a different digest, so a pass on the old image or index can't
// count for the new one.
type ImageVerificationResults struct {
	mu        sync.RWMutex
	verified  map[string]bool
	platforms map[string]*platformResults
	resolved  map[string]string
}

// platformResults tracks which platform images of one index passed.
type platformResults struct {
	all    []string
	passed map[string]bool
}

func NewImageVerificationResults() *ImageVerificationResults {
	return &ImageVerificationResults{verified: make(map[string]bool)}
}

// RecordPlatforms notes that every platform image in passed verified for image,
// an index whose platform images are all. Callers must only report platform
// images whose cryptographic checks genuinely passed for every attestor.
func (r *ImageVerificationResults) RecordPlatforms(image string, all, passed []string) {
	if r == nil || len(all) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.platforms == nil {
		r.platforms = make(map[string]*platformResults)
	}
	p := r.platforms[image]
	if p == nil {
		p = &platformResults{passed: make(map[string]bool)}
		r.platforms[image] = p
	}
	// The platform images of a tag can change between lookups. Keep the latest
	// list, so a pass on a platform image the index no longer has doesn't count.
	p.all = all
	for _, digest := range passed {
		p.passed[digest] = true
	}
}

// Resolve binds image's results to resolved, the digest reference it resolved
// to for the check about to be recorded. When image resolved to a different
// digest before, its earlier results are dropped. An empty resolved is ignored.
func (r *ImageVerificationResults) Resolve(image, resolved string) {
	if r == nil || resolved == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolved == nil {
		r.resolved = make(map[string]string)
	}
	if prev, ok := r.resolved[image]; ok && prev != resolved {
		delete(r.verified, image)
		delete(r.platforms, image)
	}
	r.resolved[image] = resolved
}

// Record notes the outcome of a verification attempt for image. Callers must only
// report success when a cryptographic check genuinely passed, not when a CEL
// expression evaluated to true.
func (r *ImageVerificationResults) Record(image string, verified bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.verified == nil {
		r.verified = make(map[string]bool)
	}
	r.verified[image] = r.verified[image] || verified
}

// Status reports whether image passed verification, and whether it was checked at
// all. The two are separate because an image no policy tried to verify is a
// different failure from one that was checked and rejected, and the caller
// reports them with different messages.
func (r *ImageVerificationResults) Status(image string) (verified bool, attempted bool) {
	if r == nil {
		return false, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.verified[image]
	if v {
		return true, true
	}
	if p := r.platforms[image]; p != nil {
		for _, digest := range p.all {
			if !p.passed[digest] {
				return false, true
			}
		}
		return true, true
	}
	return v, ok
}

// UnverifiedPlatforms returns the digests of image's platform images that no
// check with an arch argument verified, when such checks verified only some of
// them. It returns nothing otherwise.
func (r *ImageVerificationResults) UnverifiedPlatforms(image string) []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p := r.platforms[image]
	if p == nil {
		return nil
	}
	var missing []string
	for _, digest := range p.all {
		if !p.passed[digest] {
			missing = append(missing, digest)
		}
	}
	if len(missing) == len(p.all) {
		return nil
	}
	return missing
}
