package imageverify

import (
	"slices"
	"sync"

	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// ImageVerificationResults records, per image, whether a real cryptographic
// signature or attestation check succeeded. IVPOL analogue of CPOL's
// ImageVerificationMetadata (pkg/engine/api/imageverifymetadata.go).
//
// required can't trust a CEL expression's return value (that's exactly what it
// exists to distrust) so verification functions record the real outcome here
// instead, for EnforceRequired to read back.
//
// Each policy evaluates into its own ImageVerificationResults instance, and
// callers merge only passing contributions that satisfy the target policy's
// enforcement action and namespace scope before calling EnforceRequired.
// It is passed through the activation, never retained by compiled programs.
//
// Only verification functions write to it (not exposed to CEL), and Record is
// monotonic so a later no-op check can't clear an earlier genuine verification.
// Both success and failure are recorded, to tell "never checked" apart from
// "checked and failed".
type ImageVerificationResults struct {
	mu       sync.RWMutex
	verified map[string]bool
}

// VerificationContribution pairs one passing policy's verification outcomes
// with its namespace and enforcement level so callers can scope cross-policy
// visibility for validationConfigurations.required.
type VerificationContribution struct {
	Namespace string
	Enforcing bool
	Results   *ImageVerificationResults
}

func NewImageVerificationResults() *ImageVerificationResults {
	return &ImageVerificationResults{verified: make(map[string]bool)}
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
	return v, ok
}

// Merge copies verification outcomes from other into r, preserving the monotonic
// invariant that an already-verified image stays verified.
func (r *ImageVerificationResults) Merge(other *ImageVerificationResults) {
	if r == nil || other == nil || r == other {
		return
	}
	other.mu.RLock()
	snapshot := make(map[string]bool, len(other.verified))
	for img, verified := range other.verified {
		snapshot[img] = verified
	}
	other.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.verified == nil {
		r.verified = make(map[string]bool, len(snapshot))
	}
	for img, verified := range snapshot {
		r.verified[img] = r.verified[img] || verified
	}
}

// VisibleVerifications combines own verification outcomes with passing
// cross-policy contributions that are visible to a policy in targetNamespace
// with enforcement level targetEnforcing:
//   - cluster-scoped contributions (Namespace == "") are visible to both
//     cluster-scoped and namespaced policies; namespaced contributions are only
//     visible to policies in the same namespace
//   - enforcing (Deny) policies only accept contributions from enforcing (Deny)
//     policies; non-enforcing (Audit/Warn) policies accept both
func VisibleVerifications(
	own *ImageVerificationResults,
	contributions []VerificationContribution,
	targetNamespace string,
	targetEnforcing bool,
) *ImageVerificationResults {
	visible := NewImageVerificationResults()
	visible.Merge(own)
	for _, c := range contributions {
		if c.Results == nil {
			continue
		}
		if targetEnforcing && !c.Enforcing {
			continue
		}
		if c.Namespace != "" && c.Namespace != targetNamespace {
			continue
		}
		visible.Merge(c.Results)
	}
	return visible
}

// IsEnforcingPolicy reports whether the policy enforces admission with Deny.
// When actions is non-empty it is authoritative; otherwise the policy spec's
// ValidationActions() default is consulted.
func IsEnforcingPolicy(actions sets.Set[admissionregistrationv1.ValidationAction], policy v1beta1.ImageValidatingPolicyLike) bool {
	if len(actions) > 0 {
		return actions.Has(admissionregistrationv1.Deny)
	}
	if policy != nil && policy.GetSpec() != nil {
		return slices.Contains(policy.GetSpec().ValidationActions(), admissionregistrationv1.Deny)
	}
	return false
}
