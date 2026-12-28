package resource

import (
	"context"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	kyvernoinformer "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// An existing resource of a CRD registered after the policy must be picked up for background reports
// without anyone editing the policy or restarting the controller.
func TestWatchers_CRDRegisteredAfterPolicy(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	listWatch := metav1.Verbs{"list", "watch"}
	kube := kubefake.NewSimpleClientset()
	kube.Resources = []*metav1.APIResourceList{{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "pods", SingularName: "pod", Kind: "Pod", Namespaced: true, Verbs: listWatch}}}}
	jobsets := schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "pods"}: "PodList",
		jobsets:                           "JobSetList",
	})
	// the watcher needs a resourceVersion to start from, which the fake client does not set
	dyn.PrependReactor("list", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "List"}}
		list.SetResourceVersion("1")
		if action.GetResource() == jobsets {
			list.Items = []unstructured.Unstructured{{Object: map[string]any{
				"apiVersion": "jobset.x-k8s.io/v1alpha2", "kind": "JobSet",
				"metadata": map[string]any{"name": "existing", "namespace": "default", "uid": "jobset-uid"},
			}}}
		}
		return true, list, nil
	})
	dc, err := dclient.NewClient(ctx, dyn, kube, time.Hour, false, nil)
	require.NoError(t, err)

	// the status controller lists the target once discovery knows it; the report side has to follow
	client := versionedfake.NewSimpleClientset(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "jobsets-policy", ResourceVersion: "1"},
		Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: matchResourcesFor("", "v1", "pods")},
		Status: policiesv1beta1.ValidatingPolicyStatus{Autogen: policiesv1beta1.ValidatingPolicyAutogenStatus{
			Configs: map[string]policiesv1beta1.ValidatingPolicyAutogen{"extract": {
				Spec: &policiesv1beta1.ValidatingPolicySpec{MatchConstraints: matchResourcesFor(jobsets.Group, jobsets.Version, jobsets.Resource)},
			}},
		}},
	})
	factory := kyvernoinformer.NewSharedInformerFactory(client, time.Second)
	c := NewController(dc, factory.Policies().V1beta1().ValidatingPolicies(), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil).(*controller)
	t.Cleanup(c.stopDynamicWatchers)
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	require.NoError(t, c.updateDynamicWatchers(ctx))
	assert.NotContains(t, c.GetAllResourceKeys(), "default/jobset-uid")

	require.Eventually(t, func() bool {
		found := false
		for c.queue.Len() > 0 {
			item, _ := c.queue.Get()
			found = found || item == any(resyncKey)
			c.queue.Done(item)
		}
		return found
	}, 10*time.Second, 50*time.Millisecond)

	kube.Resources = append(kube.Resources, &metav1.APIResourceList{GroupVersion: "jobset.x-k8s.io/v1alpha2", APIResources: []metav1.APIResource{{Name: "jobsets", SingularName: "jobset", Kind: "JobSet", Namespaced: true, Verbs: listWatch}}})
	meta.MaybeResetRESTMapper(dc.Discovery().RESTMapper())

	require.NoError(t, c.updateDynamicWatchers(ctx))
	assert.Contains(t, c.GetAllResourceKeys(), "default/jobset-uid")
}
