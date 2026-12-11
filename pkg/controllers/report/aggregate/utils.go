package aggregate

import (
	"context"
	"errors"
	"time"

	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	openreportsclient "github.com/openreports/reports-api/pkg/client/clientset/versioned/typed/openreports.io/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

// Maps holds the set of currently-active policy keys per policy type, used to
// filter report results during aggregation (a result whose policy is no longer
// active is dropped). Fields are exported so callers outside this package (the
// integration test framework) can build a Maps and run the real merge via
// MergeReports / AggregateResults.
// Pol is retained for external callers but is no longer populated by this
// controller: legacy kyverno.io results are now dropped during merge instead
// of matched against active legacy policies.
type Maps struct {
	Pol    map[string]PolicyMapEntry
	Vap    sets.Set[string]
	Mappol sets.Set[string]
	Vpol   sets.Set[string]
	Ivpol  sets.Set[string]
	Gpol   sets.Set[string]
	Mpol   sets.Set[string]
}

// mergeLatestResult keeps the latest recorded (Seconds, Nanos) timestamp.
// Exact ties keep the first-seen value. Legacy timestamps with Nanos=0
// may have lost precision, so actual evaluation order may be unknowable.
func mergeLatestResult(accumulator map[string]openreportsv1alpha1.ReportResult, key string, result openreportsv1alpha1.ReportResult) {
	old, exists := accumulator[key]
	if !exists ||
		old.Timestamp.Seconds < result.Timestamp.Seconds ||
		(old.Timestamp.Seconds == result.Timestamp.Seconds && old.Timestamp.Nanos < result.Timestamp.Nanos) {
		accumulator[key] = result
	}
}

// MergeReports merges the results of the given reports into accumulator, keyed
// by (source, policy, [rule], uid). On a key collision it keeps the result
// with the later recorded (Seconds, Nanos) timestamp, dropping results whose
// policy is not present in maps.
//
// accumulator must be non-nil.
// Pure: no I/O, no clients, no clock.
func MergeReports(maps Maps, accumulator map[string]openreportsv1alpha1.ReportResult, uid types.UID, reports ...reportsv1.ReportInterface) {
	mergeReports(maps, accumulator, uid, reports...)
}

func mergeReports(maps Maps, accumulator map[string]openreportsv1alpha1.ReportResult, uid types.UID, reports ...reportsv1.ReportInterface) map[string]time.Time {
	for _, report := range reports {
		if report == nil {
			continue
		}
		for _, result := range report.GetResults() {
			switch result.Source {
			case reportutils.SourceValidatingPolicy:
				if maps.Vpol != nil && maps.Vpol.Has(result.Policy) {
					key := result.Source + "/" + result.Policy + "/" + string(uid)
					mergeLatestResult(accumulator, key, result)
				}
			case reportutils.SourceImageValidatingPolicy:
				if maps.Ivpol != nil && maps.Ivpol.Has(result.Policy) {
					key := result.Source + "/" + result.Policy + "/" + string(uid)
					mergeLatestResult(accumulator, key, result)
				}
			case reportutils.SourceGeneratingPolicy:
				if maps.Gpol != nil && maps.Gpol.Has(result.Policy) {
					key := result.Source + "/" + result.Policy + "/" + string(uid)
					mergeLatestResult(accumulator, key, result)
				}
			case reportutils.SourceValidatingAdmissionPolicy:
				if maps.Vap != nil && maps.Vap.Has(result.Policy) {
					key := result.Source + "/" + result.Policy + "/" + string(uid)
					mergeLatestResult(accumulator, key, result)
				}
			case reportutils.SourceMutatingAdmissionPolicy:
				if maps.Mappol != nil && maps.Mappol.Has(result.Policy) {
					key := result.Source + "/" + result.Policy + "/" + string(uid)
					mergeLatestResult(accumulator, key, result)
				}
			case reportutils.SourceMutatingPolicy:
				if maps.Mpol != nil && maps.Mpol.Has(result.Policy) {
					key := result.Source + "/" + result.Policy + "/" + string(uid)
					mergeLatestResult(accumulator, key, result)
				}
			default:
				currentPolicy := maps.Pol[result.Policy]
				if currentPolicy.Rules != nil && currentPolicy.Rules.Has(result.Rule) {
					key := result.Source + "/" + result.Policy + "/" + result.Rule + "/" + string(uid)
					mergeLatestResult(accumulator, key, result)
				}
			}
		}
	}
	watermarks := map[string]time.Time{}
	recordWatermark := func(policy string, scannedAt time.Time) {
		if policy == "" || scannedAt.IsZero() || maps.Mappol == nil || !maps.Mappol.Has(policy) {
			return
		}
		scannedAt = scannedAt.UTC()
		if prev, ok := watermarks[policy]; !ok || scannedAt.After(prev) {
			watermarks[policy] = scannedAt
		}
	}
	for _, report := range reports {
		if report == nil {
			continue
		}
		policies, scannedAt := reportutils.UnmatchedMutatingAdmissionPolicies(report)
		for _, policy := range policies {
			recordWatermark(policy, scannedAt)
		}
		for policy, watermark := range reportutils.UnmatchedMutatingAdmissionPolicyWatermarks(report) {
			recordWatermark(policy, watermark)
		}
	}
	for policy, watermark := range watermarks {
		key := reportutils.SourceMutatingAdmissionPolicy + "/" + policy + "/" + string(uid)
		if result, ok := accumulator[key]; ok {
			if !time.Unix(result.Timestamp.Seconds, int64(result.Timestamp.Nanos)).After(watermark) {
				delete(accumulator, key)
			} else {
				delete(watermarks, policy)
			}
		}
	}
	return watermarks
}

// AggregateResults runs MergeReports over the given reports and returns the
// merged results as a slice. This is the single-pass, stateless aggregation the
// reports controller performs inside backReconcile, exposed for reuse (for
// example by the integration test framework) without the controller's queues,
// caches, or timers.
func AggregateResults(maps Maps, uid types.UID, reports ...reportsv1.ReportInterface) []openreportsv1alpha1.ReportResult {
	accumulator := map[string]openreportsv1alpha1.ReportResult{}
	MergeReports(maps, accumulator, uid, reports...)
	results := make([]openreportsv1alpha1.ReportResult, 0, len(accumulator))
	for _, result := range accumulator {
		results = append(results, result)
	}
	return results
}

func deleteReport(ctx context.Context, report reportsv1.ReportInterface, client versioned.Interface, orClient openreportsclient.OpenreportsV1alpha1Interface) error {
	if !controllerutils.IsManagedByKyverno(report) {
		return errors.New("can't delete report because it is not managed by kyverno")
	}
	return reportutils.DeleteReport(ctx, report, client, orClient)
}

func updateReport(ctx context.Context, report reportsv1.ReportInterface, client versioned.Interface, orClient openreportsclient.OpenreportsV1alpha1Interface) (reportsv1.ReportInterface, error) {
	if !controllerutils.IsManagedByKyverno(report) {
		return nil, errors.New("can't update report because it is not managed by kyverno")
	}
	return reportutils.UpdateReport(ctx, report, client, orClient)
}

func isTooOld(reportMeta *metav1.PartialObjectMetadata) bool {
	return reportMeta.GetCreationTimestamp().Add(deletionGrace).Before(time.Now())
}
