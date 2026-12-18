package imageverify

import (
	"strings"
	"sync"
)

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
// A tag can move between the policies of one request, and policies can run
// concurrently. Each result is bound to the digest the image resolved to for
// that check. When checks of one image in a request see different digests, the
// image counts as checked and not verified, whatever order they finish in.
type ImageVerificationResults struct {
	mu       sync.RWMutex
	verified map[string]bool
	resolved map[string]string
	conflict map[string]bool
}

func NewImageVerificationResults() *ImageVerificationResults {
	return &ImageVerificationResults{verified: make(map[string]bool)}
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
// to a different digest, image is marked as conflicting. Only the digests are
// compared, since a cache hit and a fresh check can spell the same reference
// differently (nginx@sha256:... and index.docker.io/library/nginx@sha256:...).
// An empty resolved is ignored. The caller holds r.mu.
func (r *ImageVerificationResults) bind(image, resolved string) {
	if resolved == "" {
		return
	}
	if i := strings.LastIndex(resolved, "@"); i >= 0 {
		resolved = resolved[i+1:]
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
	return v, ok
}
