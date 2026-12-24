package ttl

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/api/kyverno"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	metafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"
)

// flakyDiscovery fails the first discovery call and succeeds afterwards.
type flakyDiscovery struct {
	discovery.DiscoveryInterface
	calls atomic.Int32
}

func (d *flakyDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	if d.calls.Add(1) == 1 {
		return nil, errors.New("the server is currently unable to handle the request")
	}
	return []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{{
			Name:       "configmaps",
			Kind:       "ConfigMap",
			Namespaced: true,
			Verbs:      metav1.Verbs{"list", "watch", "delete"},
		}},
	}}, nil
}

type allowAllChecker struct{}

func (allowAllChecker) Check(context.Context, string, string, string, string, string, string, string) (*checker.AuthResult, error) {
	return &checker.AuthResult{Allowed: true}, nil
}

func TestManagerRunRetriesAfterDiscoveryError(t *testing.T) {
	t.Parallel()
	scheme := metafake.NewTestScheme()
	assert.NoError(t, metav1.AddMetaToScheme(scheme))
	client := metafake.NewSimpleMetadataClient(scheme, &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "expired",
			Namespace:         "default",
			UID:               "expired-uid",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour)),
			Labels:            map[string]string{kyverno.LabelCleanupTtl: "1m"},
		},
	})
	deleted := make(chan string, 1)
	client.PrependReactor("delete", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		select {
		case deleted <- action.(k8stesting.DeleteAction).GetName():
		default:
		}
		return true, nil, nil
	})
	mgr := &manager{
		metadataClient:  client,
		discoveryClient: &flakyDiscovery{},
		checker:         allowAllChecker{},
		resController:   map[schema.GroupVersionResource]stopFunc{},
		logger:          logr.Discard(),
		interval:        10 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.Run(ctx, 1)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case name := <-deleted:
		assert.Equal(t, "expired", name)
	case <-done:
		t.Fatal("manager stopped after a transient discovery error")
	case <-time.After(30 * time.Second):
		t.Fatal("expired resource was not deleted after discovery recovered")
	}
}

func TestManagerRunHoldsLockWhileStoppingControllers(t *testing.T) {
	t.Parallel()
	mgr := &manager{logger: logr.Discard(), interval: time.Hour}
	stopped, locked := false, false
	mgr.resController = map[schema.GroupVersionResource]stopFunc{
		{Version: "v1", Resource: "configmaps"}: func() {
			stopped = true
			// the metrics callback reads resController under this lock
			locked = !mgr.lock.TryLock()
			if !locked {
				mgr.lock.Unlock()
			}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mgr.Run(ctx, 1)
	assert.True(t, stopped)
	assert.True(t, locked)
	assert.Empty(t, mgr.resController)
}
