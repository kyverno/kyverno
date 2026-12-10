package resource

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	kyvernoinformer "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

var jobsetsGVR = schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"}

// reconcileCluster serves one pod and one jobset to a controller whose policy targets both kinds.
// Jobsets are unknown to discovery until addJobSets, their lists can be held and their watches rejected.
type reconcileCluster struct {
	kube *kubefake.Clientset
	dc   dclient.Interface
	c    *controller

	mu            sync.Mutex
	listGate      chan struct{}
	listing       chan struct{}
	rejectWatches int
}

func newReconcileCluster(t *testing.T, ctx context.Context) *reconcileCluster {
	t.Helper()
	listWatch := metav1.Verbs{"list", "watch"}
	r := &reconcileCluster{listing: make(chan struct{}, 1)}
	r.kube = kubefake.NewSimpleClientset()
	r.kube.Resources = []*metav1.APIResourceList{{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "pods", SingularName: "pod", Kind: "Pod", Namespaced: true, Verbs: listWatch}}}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "pods"}: "PodList",
		jobsetsGVR:                        "JobSetList",
	})
	dyn.PrependReactor("list", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "List"}}
		list.SetResourceVersion("1")
		item := unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": "existing", "namespace": "default", "uid": "pod-uid"},
		}}
		if action.GetResource() == jobsetsGVR {
			r.mu.Lock()
			gate := r.listGate
			r.mu.Unlock()
			if gate != nil {
				r.listing <- struct{}{}
				<-gate
			}
			item = unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "jobset.x-k8s.io/v1alpha2", "kind": "JobSet",
				"metadata": map[string]any{"name": "existing", "namespace": "default", "uid": "jobset-uid"},
			}}
		}
		list.Items = []unstructured.Unstructured{item}
		return true, list, nil
	})
	dyn.PrependWatchReactor("*", func(action clienttesting.Action) (bool, watch.Interface, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if action.GetResource() == jobsetsGVR && r.rejectWatches > 0 {
			r.rejectWatches--
			return true, nil, apierrors.NewForbidden(jobsetsGVR.GroupResource(), "", errors.New("watch is not allowed"))
		}
		return false, nil, nil
	})
	dc, err := dclient.NewClient(ctx, dyn, r.kube, time.Hour, false, nil)
	require.NoError(t, err)
	r.dc = dc

	client := versionedfake.NewSimpleClientset(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pods-and-jobsets", ResourceVersion: "1"},
		Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: matchResourcesFor("", "v1", "pods")},
		Status: policiesv1beta1.ValidatingPolicyStatus{Autogen: policiesv1beta1.ValidatingPolicyAutogenStatus{
			Configs: map[string]policiesv1beta1.ValidatingPolicyAutogen{"extract": {
				Spec: &policiesv1beta1.ValidatingPolicySpec{MatchConstraints: matchResourcesFor(jobsetsGVR.Group, jobsetsGVR.Version, jobsetsGVR.Resource)},
			}},
		}},
	})
	factory := kyvernoinformer.NewSharedInformerFactory(client, 0)
	r.c = NewController(dc, factory.Policies().V1beta1().ValidatingPolicies(), nil, nil, nil, nil, nil, nil, nil, nil, nil).(*controller)
	t.Cleanup(func() {
		r.c.restartQueue.ShutDown()
		r.c.stopDynamicWatchers()
	})
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())
	return r
}

func (r *reconcileCluster) addJobSets() {
	r.kube.Resources = append(r.kube.Resources, &metav1.APIResourceList{GroupVersion: "jobset.x-k8s.io/v1alpha2", APIResources: []metav1.APIResource{{Name: "jobsets", SingularName: "jobset", Kind: "JobSet", Namespaced: true, Verbs: metav1.Verbs{"list", "watch"}}}})
	meta.MaybeResetRESTMapper(r.dc.Discovery().RESTMapper())
}

func (r *reconcileCluster) holdJobSetLists() chan struct{} {
	gate := make(chan struct{})
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listGate = gate
	return gate
}

func (r *reconcileCluster) rejectNextJobSetWatches(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rejectWatches = n
}

func TestReconcileDoesNotBlockCacheWhileListingNewKind(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := newReconcileCluster(t, ctx)
	require.NoError(t, r.c.updateDynamicWatchers(ctx))
	require.Contains(t, r.c.GetAllResourceKeys(), "default/pod-uid")

	r.addJobSets()
	gate := r.holdJobSetLists()
	var release sync.Once
	releaseGate := func() { release.Do(func() { close(gate) }) }
	t.Cleanup(releaseGate)
	done := make(chan error, 1)
	go func() { done <- r.c.updateDynamicWatchers(ctx) }()
	select {
	case <-r.listing:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the jobset list")
	}

	cached := make(chan bool, 1)
	go func() {
		_, _, _, ok := r.c.GetResourceHash("pod-uid")
		cached <- ok
	}()
	select {
	case ok := <-cached:
		assert.True(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("cache read blocked while a new kind was listing")
	}

	releaseGate()
	require.NoError(t, <-done)
	assert.Contains(t, r.c.GetAllResourceKeys(), "default/jobset-uid")
	assert.Contains(t, r.c.GetAllResourceKeys(), "default/pod-uid")
}

func TestReconcileRetriesNewKindWhoseWatchWasRejected(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := newReconcileCluster(t, ctx)
	r.addJobSets()
	r.rejectNextJobSetWatches(1)

	// the reconcile succeeds for the kinds it could watch, nothing calls it again
	require.NoError(t, r.c.updateDynamicWatchers(ctx))
	assert.NotContains(t, r.c.GetAllResourceKeys(), "default/jobset-uid")

	for range restartWorkers {
		go r.c.processRestarts(ctx)
	}
	require.Eventually(t, func() bool {
		for _, key := range r.c.GetAllResourceKeys() {
			if key == "default/jobset-uid" {
				return true
			}
		}
		return false
	}, 10*time.Second, 10*time.Millisecond, "a rejected first watch is retried")
	r.c.lock.RLock()
	defer r.c.lock.RUnlock()
	assert.Empty(t, r.c.pendingWatchers)
}
