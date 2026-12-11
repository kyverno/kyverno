package aggregate_test

import (
	"testing"
	"time"

	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	"github.com/kyverno/kyverno/pkg/controllers/report/aggregate"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

// TestMergeReports_DropsLegacyKyvernoSource proves legacy kyverno.io
// (ClusterPolicy/Policy) report results are no longer aggregated: since this
// controller no longer populates Maps.Pol, a SourceKyverno result falls
// through the default branch and is dropped regardless of Maps' other fields.
func TestMergeReports_DropsLegacyKyvernoSource(t *testing.T) {
	const uid = "test-uid"
	report := &reportsv1.EphemeralReport{
		Spec: reportsv1.EphemeralReportSpec{
			Results: []openreportsv1alpha1.ReportResult{
				{
					Source: reportutils.SourceKyverno,
					Policy: "default/require-app-label",
					Rule:   "check-app-label",
				},
			},
		},
	}

	for _, maps := range []aggregate.Maps{
		{},
		{Vpol: sets.New[string]("x")},
	} {
		accumulator := map[string]openreportsv1alpha1.ReportResult{}
		aggregate.MergeReports(maps, accumulator, uid, report)
		assert.Empty(t, accumulator, "expected legacy kyverno.io result to be dropped, got keys %v", keys(accumulator))
	}
}

// TestMergeReports_LegacyDroppedCELKept proves that, in a report carrying both
// a legacy kyverno.io result and a CEL (ValidatingPolicy) result, the legacy
// result is dropped while the CEL result is kept.
func TestMergeReports_LegacyDroppedCELKept(t *testing.T) {
	const uid = "test-uid"
	report := &reportsv1.EphemeralReport{
		Spec: reportsv1.EphemeralReportSpec{
			Results: []openreportsv1alpha1.ReportResult{
				{
					Source: reportutils.SourceKyverno,
					Policy: "default/require-app-label",
					Rule:   "check-app-label",
				},
				{
					Source: reportutils.SourceValidatingPolicy,
					Policy: "check-deployment-replicas",
				},
			},
		},
	}
	maps := aggregate.Maps{
		Vpol: sets.New[string]("check-deployment-replicas"),
	}

	accumulator := map[string]openreportsv1alpha1.ReportResult{}
	aggregate.MergeReports(maps, accumulator, uid, report)

	celKey := reportutils.SourceValidatingPolicy + "/check-deployment-replicas/" + uid
	_, celOK := accumulator[celKey]
	assert.True(t, celOK, "expected CEL ValidatingPolicy result under key %q, got keys %v", celKey, keys(accumulator))
	assert.Len(t, accumulator, 1)
}

func keys(m map[string]openreportsv1alpha1.ReportResult) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

func TestAggregateResults_RemovesPreviouslyMatchingNativeMutation(t *testing.T) {
	t.Parallel()
	const uid types.UID = "resource"
	const policy = "previously-matching"
	scannedAt := time.Unix(100, 500)
	newResult := func(name string, timestamp time.Time) openreportsv1alpha1.ReportResult {
		return openreportsv1alpha1.ReportResult{
			Policy: name, Source: reportutils.SourceMutatingAdmissionPolicy,
			Timestamp: metav1.Timestamp{Seconds: timestamp.Unix(), Nanos: int32(timestamp.Nanosecond())}, //nolint:gosec // Nanoseconds fit in int32.
		}
	}
	stale := newResult(policy, scannedAt.Add(-time.Nanosecond))
	unrelated := newResult("still-matching", scannedAt.Add(-time.Nanosecond))
	permanent := reportutils.NewPolicyReport("default", string(uid), &corev1.ObjectReference{}, false, stale, unrelated)
	noMatch := reportutils.NewBackgroundScanReport("default", string(uid), schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, "config", uid)
	require.NoError(t, reportutils.SetUnmatchedMutatingAdmissionPolicies(noMatch, []string{policy}, scannedAt))
	maps := aggregate.Maps{Mappol: sets.New(policy, unrelated.Policy)}

	assert.Equal(t, []openreportsv1alpha1.ReportResult{unrelated}, aggregate.AggregateResults(maps, uid, permanent, noMatch))
	assert.Equal(t, []openreportsv1alpha1.ReportResult{unrelated}, aggregate.AggregateResults(maps, uid, noMatch, permanent))

	require.NoError(t, reportutils.SetUnmatchedMutatingAdmissionPolicyWatermarks(permanent, map[string]time.Time{policy: scannedAt}))
	oldMatch := reportutils.NewBackgroundScanReport("default", string(uid), schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, "config", uid)
	reportutils.SetResults(oldMatch, stale)
	assert.Equal(t, []openreportsv1alpha1.ReportResult{unrelated}, aggregate.AggregateResults(maps, uid, permanent, oldMatch))

	matchedAgain := reportutils.DeepCopy(noMatch)
	require.NoError(t, reportutils.SetUnmatchedMutatingAdmissionPolicies(matchedAgain, nil, scannedAt))
	fresh := newResult(policy, scannedAt.Add(time.Nanosecond))
	reportutils.SetResults(matchedAgain, fresh)
	assert.ElementsMatch(t, []openreportsv1alpha1.ReportResult{unrelated, fresh}, aggregate.AggregateResults(maps, uid, permanent, matchedAgain, noMatch))
}
