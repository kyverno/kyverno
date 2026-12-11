package report

import (
	"testing"
	"time"

	"github.com/kyverno/kyverno/api/kyverno"
	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestUnmatchedMutatingAdmissionPolicies(t *testing.T) {
	t.Parallel()
	scannedAt := time.Date(2026, 12, 10, 12, 30, 0, 123456789, time.FixedZone("IST", 5*3600+30*60))

	newManagedBackgroundReport := func() *reportsv1.EphemeralReport {
		return NewBackgroundScanReport("default", "uid-1", schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, "cm", "uid-1").(*reportsv1.EphemeralReport)
	}

	t.Run("setter getter round trip sorts and deduplicates", func(t *testing.T) {
		t.Parallel()
		report := newManagedBackgroundReport()
		input := []string{"policy-b", "policy-a", "policy-b"}
		require.NoError(t, SetUnmatchedMutatingAdmissionPolicies(report, input, scannedAt))
		assert.Equal(t, []string{"policy-b", "policy-a", "policy-b"}, input)

		policies, gotTime := UnmatchedMutatingAdmissionPolicies(report)
		assert.Equal(t, []string{"policy-a", "policy-b"}, policies)
		assert.True(t, gotTime.Equal(scannedAt))
		assert.Equal(t, time.UTC, gotTime.Location())
	})

	t.Run("empty list removes annotation", func(t *testing.T) {
		t.Parallel()
		report := newManagedBackgroundReport()
		require.NoError(t, SetUnmatchedMutatingAdmissionPolicies(report, []string{"policy-a"}, scannedAt))
		require.Contains(t, report.GetAnnotations(), AnnotationUnmatchedMutatingAdmissionPolicies)

		require.NoError(t, SetUnmatchedMutatingAdmissionPolicies(report, nil, scannedAt))
		assert.NotContains(t, report.GetAnnotations(), AnnotationUnmatchedMutatingAdmissionPolicies)
		policies, gotTime := UnmatchedMutatingAdmissionPolicies(report)
		assert.Nil(t, policies)
		assert.True(t, gotTime.IsZero())
	})

	tests := []struct {
		name  string
		build func() metav1.Object
	}{
		{
			name:  "nil report",
			build: func() metav1.Object { return nil },
		},
		{
			name: "empty annotations",
			build: func() metav1.Object {
				return newManagedBackgroundReport()
			},
		},
		{
			name: "non-background source",
			build: func() metav1.Object {
				report := newManagedBackgroundReport()
				require.NoError(t, SetUnmatchedMutatingAdmissionPolicies(report, []string{"policy-a"}, scannedAt))
				SetSource(report, "admission")
				return report
			},
		},
		{
			name: "missing source label",
			build: func() metav1.Object {
				report := newManagedBackgroundReport()
				require.NoError(t, SetUnmatchedMutatingAdmissionPolicies(report, []string{"policy-a"}, scannedAt))
				delete(report.GetLabels(), LabelSource)
				return report
			},
		},
		{
			name: "unmanaged report",
			build: func() metav1.Object {
				report := newManagedBackgroundReport()
				require.NoError(t, SetUnmatchedMutatingAdmissionPolicies(report, []string{"policy-a"}, scannedAt))
				delete(report.GetLabels(), kyverno.LabelAppManagedBy)
				return report
			},
		},
		{
			name: "malformed json",
			build: func() metav1.Object {
				report := newManagedBackgroundReport()
				controllerutils.SetAnnotation(report, AnnotationUnmatchedMutatingAdmissionPolicies, "{invalid-json")
				return report
			},
		},
		{
			name: "zero scan timestamp",
			build: func() metav1.Object {
				report := newManagedBackgroundReport()
				require.NoError(t, SetUnmatchedMutatingAdmissionPolicies(report, []string{"policy-a"}, time.Time{}))
				return report
			},
		},
		{
			name: "empty policies array in annotation",
			build: func() metav1.Object {
				report := newManagedBackgroundReport()
				controllerutils.SetAnnotation(report, AnnotationUnmatchedMutatingAdmissionPolicies, `{"policies":[],"scannedAt":"2026-12-10T07:00:00Z"}`)
				return report
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			policies, gotTime := UnmatchedMutatingAdmissionPolicies(tc.build())
			assert.Nil(t, policies)
			assert.True(t, gotTime.IsZero())
		})
	}
}

func TestUnmatchedMutatingAdmissionPolicyWatermarks(t *testing.T) {
	t.Parallel()
	t1 := time.Date(2026, 12, 10, 12, 0, 0, 500, time.UTC)
	t2 := time.Date(2026, 12, 10, 13, 0, 0, 900, time.FixedZone("UTC+2", 2*3600))

	newPermanent := func() metav1.Object {
		return NewPolicyReport("default", "uid-1", &corev1.ObjectReference{}, false)
	}

	t.Run("setter getter round trip", func(t *testing.T) {
		t.Parallel()
		report := newPermanent()
		require.NoError(t, SetUnmatchedMutatingAdmissionPolicyWatermarks(report, map[string]time.Time{
			"policy-a": t1,
			"policy-b": t2,
			"":         t1,
			"zero":     {},
		}))
		got := UnmatchedMutatingAdmissionPolicyWatermarks(report)
		assert.Equal(t, map[string]time.Time{
			"policy-a": t1,
			"policy-b": t2.UTC(),
		}, got)
	})

	t.Run("empty map removes annotation", func(t *testing.T) {
		t.Parallel()
		report := newPermanent()
		require.NoError(t, SetUnmatchedMutatingAdmissionPolicyWatermarks(report, map[string]time.Time{"policy-a": t1}))
		require.Contains(t, report.GetAnnotations(), AnnotationUnmatchedMutatingAdmissionPolicyWatermarks)

		require.NoError(t, SetUnmatchedMutatingAdmissionPolicyWatermarks(report, nil))
		assert.NotContains(t, report.GetAnnotations(), AnnotationUnmatchedMutatingAdmissionPolicyWatermarks)
		assert.Nil(t, UnmatchedMutatingAdmissionPolicyWatermarks(report))
	})

	tests := []struct {
		name  string
		build func() metav1.Object
	}{
		{
			name:  "nil report",
			build: func() metav1.Object { return nil },
		},
		{
			name:  "empty annotations",
			build: newPermanent,
		},
		{
			name: "non-empty source label rejected",
			build: func() metav1.Object {
				report := newPermanent()
				require.NoError(t, SetUnmatchedMutatingAdmissionPolicyWatermarks(report, map[string]time.Time{"policy-a": t1}))
				SetSource(report, "background-scan")
				return report
			},
		},
		{
			name: "unmanaged report",
			build: func() metav1.Object {
				report := newPermanent()
				require.NoError(t, SetUnmatchedMutatingAdmissionPolicyWatermarks(report, map[string]time.Time{"policy-a": t1}))
				delete(report.GetLabels(), kyverno.LabelAppManagedBy)
				return report
			},
		},
		{
			name: "malformed json",
			build: func() metav1.Object {
				report := newPermanent()
				controllerutils.SetAnnotation(report, AnnotationUnmatchedMutatingAdmissionPolicyWatermarks, "{invalid-json")
				return report
			},
		},
		{
			name: "only zero timestamps",
			build: func() metav1.Object {
				report := newPermanent()
				controllerutils.SetAnnotation(report, AnnotationUnmatchedMutatingAdmissionPolicyWatermarks, `{"policy-a":"0001-01-01T00:00:00Z"}`)
				return report
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Nil(t, UnmatchedMutatingAdmissionPolicyWatermarks(tc.build()))
		})
	}
}
