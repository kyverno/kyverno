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
// A tag can move between the policies of one request, and policies can run
// concurrently. Each result is bound to the digest the image resolved to for
// that check. When checks of one image in a request see different digests, the
// image counts as checked and not verified, whatever order they finish in.
type ImageVerificationResults struct {
	mu        sync.RWMutex
	verified  map[string]bool
	platforms map[string]*platformResults
	resolved  map[string]string
	conflict  map[string]bool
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
	r.recordPlatforms(image, all, passed)
}

func (r *ImageVerificationResults) recordPlatforms(image string, all, passed []string) {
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

// RecordResolved records verified for image, like Record, when a check of
// image resolved it to the digest reference resolved.
func (r *ImageVerificationResults) RecordResolved(image, resolved string, verified bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bind(image, resolved)
	r.record(image, verified)
}

// RecordPlatformsResolved records platform passes for image, like
// RecordPlatforms, when a check of image resolved it to the digest reference
// resolved.
func (r *ImageVerificationResults) RecordPlatformsResolved(image, resolved string, all, passed []string) {
	if r == nil || len(all) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bind(image, resolved)
	r.recordPlatforms(image, all, passed)
}

// Resolve notes that a check of image resolved it to the digest reference
// resolved, without recording a result.
func (r *ImageVerificationResults) Resolve(image, resolved string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bind(image, resolved)
}

// bind notes that image resolved to resolved. When an earlier check resolved it
// to a different digest, image is marked as conflicting. An empty resolved is
// ignored. The caller holds r.mu.
func (r *ImageVerificationResults) bind(image, resolved string) {
	if resolved == "" {
		return
	}
	if r.resolved == nil {
		r.resolved = make(map[string]string)
	}
	if prev, ok := r.resolved[image]; ok && prev != resolved {
		if r.conflict == nil {
			r.conflict = make(map[string]bool)
		}
		r.conflict[image] = true
		return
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
	r.record(image, verified)
}

func (r *ImageVerificationResults) record(image string, verified bool) {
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
	if r.conflict[image] {
		return false, true
	}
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
	if p == nil || r.conflict[image] {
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
