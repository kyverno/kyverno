package report

import (
	"encoding/json"
	"slices"
	"time"

	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// AnnotationUnmatchedMutatingAdmissionPolicies carries successful background
	// evaluations that produced no result, so aggregation can discard stale results.
	AnnotationUnmatchedMutatingAdmissionPolicies = "audit.kyverno.io/unmatched-mutating-admission-policies"
	// AnnotationUnmatchedMutatingAdmissionPolicyWatermarks persists per-policy
	// no-match timestamps on permanent reports so stale results from undeleted
	// ephemeral reports cannot reappear on subsequent aggregations.
	AnnotationUnmatchedMutatingAdmissionPolicyWatermarks = "audit.kyverno.io/unmatched-mutating-admission-policy-watermarks"
)

type unmatchedMutatingAdmissionPolicies struct {
	Policies  []string  `json:"policies"`
	ScannedAt time.Time `json:"scannedAt"`
}

func clearAnnotation(report metav1.Object, key string) {
	annotations := report.GetAnnotations()
	if len(annotations) == 0 {
		return
	}
	if _, exists := annotations[key]; !exists {
		return
	}
	delete(annotations, key)
	if len(annotations) == 0 {
		report.SetAnnotations(nil)
		return
	}
	report.SetAnnotations(annotations)
}

func SetUnmatchedMutatingAdmissionPolicies(report metav1.Object, policies []string, scannedAt time.Time) error {
	if report == nil {
		return nil
	}
	cleaned := make([]string, 0, len(policies))
	for _, policy := range policies {
		if policy != "" {
			cleaned = append(cleaned, policy)
		}
	}
	slices.Sort(cleaned)
	cleaned = slices.Compact(cleaned)
	if len(cleaned) == 0 {
		clearAnnotation(report, AnnotationUnmatchedMutatingAdmissionPolicies)
		return nil
	}
	data, err := json.Marshal(unmatchedMutatingAdmissionPolicies{Policies: cleaned, ScannedAt: scannedAt.UTC()})
	if err != nil {
		return err
	}
	controllerutils.SetAnnotation(report, AnnotationUnmatchedMutatingAdmissionPolicies, string(data))
	return nil
}

func UnmatchedMutatingAdmissionPolicies(report metav1.Object) ([]string, time.Time) {
	if report == nil {
		return nil, time.Time{}
	}
	raw := report.GetAnnotations()[AnnotationUnmatchedMutatingAdmissionPolicies]
	if raw == "" || GetSource(report) != "background-scan" || !controllerutils.IsManagedByKyverno(report) {
		return nil, time.Time{}
	}
	var scan unmatchedMutatingAdmissionPolicies
	if err := json.Unmarshal([]byte(raw), &scan); err != nil || scan.ScannedAt.IsZero() {
		return nil, time.Time{}
	}
	cleaned := make([]string, 0, len(scan.Policies))
	for _, policy := range scan.Policies {
		if policy != "" {
			cleaned = append(cleaned, policy)
		}
	}
	if len(cleaned) == 0 {
		return nil, time.Time{}
	}
	return cleaned, scan.ScannedAt
}

func SetUnmatchedMutatingAdmissionPolicyWatermarks(report metav1.Object, watermarks map[string]time.Time) error {
	if report == nil {
		return nil
	}
	cleaned := make(map[string]time.Time, len(watermarks))
	for policy, scannedAt := range watermarks {
		if policy != "" && !scannedAt.IsZero() {
			cleaned[policy] = scannedAt.UTC()
		}
	}
	if len(cleaned) == 0 {
		clearAnnotation(report, AnnotationUnmatchedMutatingAdmissionPolicyWatermarks)
		return nil
	}
	data, err := json.Marshal(cleaned)
	if err != nil {
		return err
	}
	controllerutils.SetAnnotation(report, AnnotationUnmatchedMutatingAdmissionPolicyWatermarks, string(data))
	return nil
}

func UnmatchedMutatingAdmissionPolicyWatermarks(report metav1.Object) map[string]time.Time {
	if report == nil || GetSource(report) != "" || !controllerutils.IsManagedByKyverno(report) {
		return nil
	}
	raw := report.GetAnnotations()[AnnotationUnmatchedMutatingAdmissionPolicyWatermarks]
	if raw == "" {
		return nil
	}
	var parsed map[string]time.Time
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	cleaned := make(map[string]time.Time, len(parsed))
	for policy, scannedAt := range parsed {
		if policy != "" && !scannedAt.IsZero() {
			cleaned[policy] = scannedAt.UTC()
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	return cleaned
}
