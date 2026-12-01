package aggregate

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	policyreportv1alpha2 "github.com/kyverno/kyverno/api/policyreport/v1alpha2"
	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
			client := versionedfake.NewSimpleClientset(newReport(match), newReport(newMeta("changed", "other")), newReport(newUID))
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
			for _, meta := range []metav1.ObjectMeta{match, stale, changed, recreated, unowned, newMeta("other", "other")} {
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
			require.ElementsMatch(t, []string{"match", "stale", "changed", "recreated"}, gets)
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
