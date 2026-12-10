package report

import (
	"encoding/json"
	"sort"
	"time"

	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AnnotationUnmatchedMutatingAdmissionPolicies carries successful background
// evaluations that produced no result, so aggregation can discard stale results.
const AnnotationUnmatchedMutatingAdmissionPolicies = "audit.kyverno.io/unmatched-mutating-admission-policies"

type unmatchedMutatingAdmissionPolicies struct {
	Policies  []string  `json:"policies"`
	ScannedAt time.Time `json:"scannedAt"`
}

func SetUnmatchedMutatingAdmissionPolicies(report metav1.Object, policies []string, scannedAt time.Time) error {
	if len(policies) == 0 {
		delete(report.GetAnnotations(), AnnotationUnmatchedMutatingAdmissionPolicies)
		return nil
	}
	sort.Strings(policies)
	data, err := json.Marshal(unmatchedMutatingAdmissionPolicies{Policies: policies, ScannedAt: scannedAt.UTC()})
	if err != nil {
		return err
	}
	controllerutils.SetAnnotation(report, AnnotationUnmatchedMutatingAdmissionPolicies, string(data))
	return nil
}

func UnmatchedMutatingAdmissionPolicies(report metav1.Object) ([]string, time.Time) {
	raw := report.GetAnnotations()[AnnotationUnmatchedMutatingAdmissionPolicies]
	if raw == "" || GetSource(report) != "background-scan" || !controllerutils.IsManagedByKyverno(report) {
		return nil, time.Time{}
	}
	var scan unmatchedMutatingAdmissionPolicies
	if err := json.Unmarshal([]byte(raw), &scan); err != nil || scan.ScannedAt.IsZero() {
		return nil, time.Time{}
	}
	return scan.Policies, scan.ScannedAt
}
