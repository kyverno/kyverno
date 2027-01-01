package aggregate

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	policyreportv1alpha2 "github.com/kyverno/kyverno/api/policyreport/v1alpha2"
	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	metafake "k8s.io/client-go/metadata/fake"
	metadatainformers "k8s.io/client-go/metadata/metadatainformer"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func newEphemeralReportIndexer(t *testing.T, reports ...metav1.ObjectMeta) cache.Indexer {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{resourceUIDIndex: indexOwnedEphemeralReport})
	for _, report := range reports {
		require.NoError(t, indexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: report}))
	}
	return indexer
}

func TestFindOwnedEphemeralReports(t *testing.T) {
	t.Parallel()
	for _, namespace := range []string{"default", ""} {
		t.Run(namespace+"/reports", func(t *testing.T) {
			t.Parallel()
			newMeta := func(name, resourceUID string) metav1.ObjectMeta {
				return metav1.ObjectMeta{
					Name: name, Namespace: namespace, UID: types.UID(name),
					Labels:          map[string]string{reportutils.LabelResourceUid: resourceUID},
					OwnerReferences: []metav1.OwnerReference{{UID: types.UID(resourceUID)}},
				}
			}
			newReport := func(meta metav1.ObjectMeta) runtime.Object {
				if namespace == "" {
					return &reportsv1.ClusterEphemeralReport{ObjectMeta: meta}
				}
				return &reportsv1.EphemeralReport{ObjectMeta: meta}
			}
			match := newMeta("match", "resource")
			stale := newMeta("stale", "resource")
			changed := newMeta("changed", "resource")
			recreated := newMeta("recreated", "resource")
			newUID := *recreated.DeepCopy()
			newUID.UID = "new-uid"
			unowned := newMeta("unowned", "resource")
			unowned.OwnerReferences = nil
			cachedWithOwner := newMeta("owner-removed", "resource")
			fetchedWithoutOwner := *cachedWithOwner.DeepCopy()
			fetchedWithoutOwner.OwnerReferences = nil
			client := versionedfake.NewSimpleClientset(
				newReport(match),
				newReport(newMeta("changed", "other")),
				newReport(newUID),
				newReport(fetchedWithoutOwner),
			)
			metadata := metadatainformers.NewSharedInformerFactory(metafake.NewSimpleMetadataClient(metafake.NewTestScheme()), 0)
			c := NewController(client, nil, nil, metadata, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil).(*controller)
			defer c.frontQueue.ShutDown()
			defer c.backQueue.ShutDown()
			resource := "ephemeralreports"
			if namespace == "" {
				resource = "clusterephemeralreports"
			}
			indexer := metadata.ForResource(reportsv1.SchemeGroupVersion.WithResource(resource)).Informer().GetIndexer()
			require.Contains(t, indexer.GetIndexers(), resourceUIDIndex)
			for _, meta := range []metav1.ObjectMeta{match, stale, changed, recreated, unowned, cachedWithOwner, newMeta("other", "other")} {
				require.NoError(t, indexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: meta}))
			}
			if namespace != "" {
				other := newMeta("other-namespace", "resource")
				other.Namespace = "other"
				require.NoError(t, indexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: other}))
			}
			reports, err := c.findOwnedEphemeralReports(context.Background(), namespace, "missing")
			require.NoError(t, err)
			require.Empty(t, reports)
			require.Empty(t, client.Actions())

			reports, err = c.findOwnedEphemeralReports(context.Background(), namespace, "resource")
			require.NoError(t, err)
			require.Len(t, reports, 1)
			require.Equal(t, "match", reports[0].GetName())
			var gets []string
			for _, action := range client.Actions() {
				get, ok := action.(k8stesting.GetAction)
				require.True(t, ok, "expected only GET requests")
				gets = append(gets, get.GetName())
			}
			require.ElementsMatch(t, []string{"match", "stale", "changed", "recreated", "owner-removed"}, gets)
		})
	}
}

func TestFindOwnedEphemeralReports_GetError(t *testing.T) {
	t.Parallel()
	first := &reportsv1.EphemeralReport{ObjectMeta: metav1.ObjectMeta{
		Name: "first", Namespace: "default", UID: "first-uid",
		Labels:          map[string]string{reportutils.LabelResourceUid: "resource"},
		OwnerReferences: []metav1.OwnerReference{{UID: "resource"}},
	}}
	second := first.DeepCopy()
	second.Name, second.UID = "second", "second-uid"
	permanent := &policyreportv1alpha2.PolicyReport{ObjectMeta: metav1.ObjectMeta{
		Name: "resource", Namespace: "default", ResourceVersion: "1",
	}}
	client := versionedfake.NewSimpleClientset(first, second, permanent)
	c := &controller{client: client, ephrIndexer: newEphemeralReportIndexer(t, first.ObjectMeta, second.ObjectMeta)}
	getErr := apierrors.NewForbidden(reportsv1.SchemeGroupVersion.WithResource("ephemeralreports").GroupResource(), "", errors.New("access denied"))
	gets := 0
	// Fail the second GET regardless of the order returned by the indexer.
	client.PrependReactor("get", "ephemeralreports", func(k8stesting.Action) (bool, runtime.Object, error) {
		gets++
		if gets == 2 {
			return true, nil, getErr
		}
		return false, nil, nil
	})
	ctx := context.Background()
	reports, err := c.findOwnedEphemeralReports(ctx, "default", "resource")
	require.ErrorIs(t, err, getErr)
	require.Nil(t, reports)
	require.Equal(t, 2, gets)

	gets = 0
	client.ClearActions()
	err = c.backReconcile(ctx, logr.Discard(), "", "default", "resource")
	require.ErrorIs(t, err, getErr)
	require.Equal(t, 2, gets)
	require.Len(t, client.Actions(), 3)
	for _, action := range client.Actions() {
		require.Equal(t, "get", action.GetVerb(), "reconciliation must not write or delete reports after a GET error")
	}
}

type fixedOrderIndexer struct {
	cache.Indexer
	items []any
}

func (i fixedOrderIndexer) ByIndex(_, _ string) ([]any, error) {
	return slices.Clone(i.items), nil
}

// TestFindOwnedEphemeralReports_TiedTimestamps proves candidate ordering is deterministic.
// Two ephemeral reports for the same resource and policy can carry the same timestamp, and
// mergeReports keeps whichever candidate it sees first, so the order produced here decides the
// merged result. Without sorting, ByIndex returns cache-iteration order and the same inputs
// could produce either result.
func TestFindOwnedEphemeralReports_TiedTimestamps(t *testing.T) {
	t.Parallel()
	for _, namespace := range []string{"default", ""} {
		t.Run(namespace+"/reports", func(t *testing.T) {
			t.Parallel()
			newMeta := func(name string) metav1.ObjectMeta {
				return metav1.ObjectMeta{
					Name: name, Namespace: namespace, UID: types.UID(name),
					Labels:          map[string]string{reportutils.LabelResourceUid: "resource"},
					OwnerReferences: []metav1.OwnerReference{{UID: "resource"}},
				}
			}
			newReport := func(meta metav1.ObjectMeta, result openreportsv1alpha1.Result) runtime.Object {
				spec := reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{{
						Policy:    "pol",
						Source:    reportutils.SourceValidatingPolicy,
						Result:    result,
						Timestamp: metav1.Timestamp{Seconds: 100},
					}},
				}
				if namespace == "" {
					return &reportsv1.ClusterEphemeralReport{ObjectMeta: meta, Spec: spec}
				}
				return &reportsv1.EphemeralReport{ObjectMeta: meta, Spec: spec}
			}
			alpha := newMeta("alpha")
			beta := newMeta("beta")
			client := versionedfake.NewSimpleClientset(
				newReport(beta, openreportsv1alpha1.Result("fail")),
				newReport(alpha, openreportsv1alpha1.Result("pass")),
			)
			indexer := fixedOrderIndexer{
				items: []any{
					&metav1.PartialObjectMetadata{ObjectMeta: beta},
					&metav1.PartialObjectMetadata{ObjectMeta: alpha},
				},
			}
			c := &controller{client: client, ephrIndexer: indexer, cephrIndexer: indexer}

			reports, err := c.findOwnedEphemeralReports(context.Background(), namespace, "resource")
			require.NoError(t, err)
			require.Len(t, reports, 2)
			require.Equal(t, "alpha", reports[0].GetName(), "candidates must be ordered by name")
			require.Equal(t, "beta", reports[1].GetName())

			merged := map[string]openreportsv1alpha1.ReportResult{}
			MergeReports(Maps{Vpol: sets.New("pol")}, merged, types.UID("resource"), reports...)
			require.Len(t, merged, 1)
			for _, result := range merged {
				require.Equal(t, openreportsv1alpha1.Result("pass"), result.Result,
					"with tied timestamps the first candidate by name must win")
			}
		})
	}
}
