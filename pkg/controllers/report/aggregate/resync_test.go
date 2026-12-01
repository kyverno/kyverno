package aggregate

import (
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	kyvernoinformer "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	policiesv1beta1informers "github.com/kyverno/kyverno/pkg/client/informers/externalversions/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metafake "k8s.io/client-go/metadata/fake"
	metadatainformers "k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
)

type capturingInformer struct {
	cache.SharedIndexInformer
	handler cache.ResourceEventHandler
}

func (i *capturingInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	i.handler = handler
	return i.SharedIndexInformer.AddEventHandler(handler)
}

type capturingPolicyInformer struct {
	policiesv1beta1informers.ValidatingPolicyInformer
	informer *capturingInformer
}

func (i capturingPolicyInformer) Informer() cache.SharedIndexInformer { return i.informer }

func TestPolicyUpdateIgnoresResync(t *testing.T) {
	t.Parallel()
	client := versionedfake.NewSimpleClientset()
	policies := kyvernoinformer.NewSharedInformerFactory(client, 0).Policies().V1beta1()
	policyInformer := capturingPolicyInformer{
		ValidatingPolicyInformer: policies.ValidatingPolicies(),
		informer:                 &capturingInformer{SharedIndexInformer: policies.ValidatingPolicies().Informer()},
	}
	metadata := metadatainformers.NewSharedInformerFactory(metafake.NewSimpleMetadataClient(metafake.NewTestScheme()), 0)
	c := NewController(client, nil, nil, metadata, policyInformer, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil).(*controller)
	defer c.frontQueue.ShutDown()
	defer c.backQueue.ShutDown()
	queue := &recordingQueue{TypedRateLimitingInterface: c.backQueue}
	c.backQueue = queue
	c.polrLister = newReportLister(t, "policyreports", "default", "report", "report-uid")

	policy := &policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "policy", ResourceVersion: "1"}}
	handler := policyInformer.informer.handler
	require.NotNil(t, handler)
	handler.OnUpdate(policy, policy.DeepCopy())
	require.Empty(t, queue.added)

	updated := policy.DeepCopy()
	updated.SetResourceVersion("2")
	handler.OnUpdate(policy, updated)
	require.Equal(t, []string{"default/report"}, queue.added)
	handler.OnAdd(updated, false)
	handler.OnDelete(updated)
	require.Equal(t, []string{"default/report", "default/report", "default/report"}, queue.added)
}
