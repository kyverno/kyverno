package aggregate

import (
	"context"
	"testing"

	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
			indexer := newEphemeralReportIndexer(t, match, stale, changed, recreated, unowned, newMeta("other", "other"))
			if namespace != "" {
				other := newMeta("other-namespace", "resource")
				other.Namespace = "other"
				require.NoError(t, indexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: other}))
			}
			client := versionedfake.NewSimpleClientset(newReport(match), newReport(newMeta("changed", "other")), newReport(newUID))
			c := controller{client: client}
			if namespace == "" {
				c.cephrIndexer = indexer
			} else {
				c.ephrIndexer = indexer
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
