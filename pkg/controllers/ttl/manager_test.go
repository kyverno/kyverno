package ttl

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	metadatafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"
)

// snapshotDiscovery always returns the same resources, like a discovery result that was read
// before a CRD was deleted.
type snapshotDiscovery struct {
	discovery.DiscoveryInterface
	resources []schema.GroupVersionResource
}

func (d snapshotDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	var lists []*metav1.APIResourceList
	for _, gvr := range d.resources {
		lists = append(lists, &metav1.APIResourceList{
			GroupVersion: gvr.GroupVersion().String(),
			APIResources: []metav1.APIResource{{Name: gvr.Resource, Verbs: metav1.Verbs{"list", "watch", "delete"}}},
		})
	}
	return lists, nil
}

type permissiveChecker struct{}

func (permissiveChecker) Check(context.Context, string, string, string, string, string, string, string) (*checker.AuthResult, error) {
	return &checker.AuthResult{Allowed: true}, nil
}

// A resource whose CRD is deleted while the manager is reconciling must be skipped. It must not
// block reconcile, which holds the lock the metrics callback needs and starts every other resource.
func TestManagerReconcileSkipsDeletedResource(t *testing.T) {
	deleted := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
	served := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

	tests := []struct {
		name string
		// successfulLists is the number of list calls served before the CRD is deleted
		successfulLists int32
	}{
		{name: "deleted after discovery", successfulLists: 0},
		{name: "deleted after the preflight check", successfulLists: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			scheme := metadatafake.NewTestScheme()
			require.NoError(t, metav1.AddMetaToScheme(scheme))
			client := metadatafake.NewSimpleMetadataClient(scheme)
			var lists atomic.Int32
			client.PrependReactor("list", deleted.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				if lists.Add(1) <= tt.successfulLists {
					return true, &metav1.List{}, nil
				}
				return true, nil, apierrors.NewNotFound(deleted.GroupResource(), "")
			})
			m := &manager{
				metadataClient:  client,
				discoveryClient: snapshotDiscovery{resources: []schema.GroupVersionResource{deleted, served}},
				checker:         permissiveChecker{},
				resController:   map[schema.GroupVersionResource]stopFunc{},
				logger:          logr.Discard(),
				syncTimeout:     500 * time.Millisecond,
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- m.reconcile(ctx, 1) }()
			t.Cleanup(func() {
				cancel()
				for _, stop := range m.resController {
					stop()
				}
			})

			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				cancel()
				<-done
				t.Fatal("reconcile is blocked by a resource that is no longer served")
			}
			assert.Greater(t, lists.Load(), tt.successfulLists, "the deleted resource should have been listed")
			assert.Contains(t, m.resController, served)
			assert.NotContains(t, m.resController, deleted)
		})
	}
}

// Losing leadership while an informer syncs must still stop the manager instead of being
// treated as a sync timeout.
func TestManagerStartReturnsErrorWhenContextIsCancelled(t *testing.T) {
	t.Parallel()
	gvr := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
	scheme := metadatafake.NewTestScheme()
	require.NoError(t, metav1.AddMetaToScheme(scheme))
	client := metadatafake.NewSimpleMetadataClient(scheme)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var lists atomic.Int32
	client.PrependReactor("list", gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		if lists.Add(1) == 1 {
			return true, &metav1.List{}, nil
		}
		cancel()
		return true, nil, apierrors.NewServiceUnavailable("shutting down")
	})
	m := &manager{
		metadataClient: client,
		resController:  map[schema.GroupVersionResource]stopFunc{},
		logger:         logr.Discard(),
		syncTimeout:    time.Minute,
	}
	require.Error(t, m.start(ctx, gvr, 1))
	assert.Empty(t, m.resController)
}
