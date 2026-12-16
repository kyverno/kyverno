package policystatus

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	kyvernoinformer "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/controllers/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// A custom pod controller whose CRD is registered after the policy must reach status.autogen without
// anyone editing the policy or restarting the controller.
//
//nolint:paralleltest // the autogen resolvers are package globals
func TestStatusAutogen_CRDRegisteredAfterPolicy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	kube := kubefake.NewSimpleClientset()
	// discovery must list some group: with none, the deferred mapper retries a miss forever
	kube.Resources = []*metav1.APIResourceList{{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "pods", SingularName: "pod", Kind: "Pod", Namespaced: true}}}}
	dc, err := dclient.NewClient(ctx, dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), kube, time.Hour, false, nil)
	require.NoError(t, err)
	mapper := dc.Discovery().RESTMapper()
	autogen.BareNameResolver, autogen.KindResolver = autogen.RESTMapperBareNameResolver(mapper), autogen.RESTMapperKindResolver(mapper)
	t.Cleanup(func() { autogen.BareNameResolver, autogen.KindResolver = nil, nil })

	client := versionedfake.NewSimpleClientset(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "jobsets-policy", ResourceVersion: "1"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{Controllers: []string{"jobsets"}},
			},
			MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
				},
			}}},
			Validations: []admissionregistrationv1.Validation{{Expression: "true"}},
		},
	})
	factory := kyvernoinformer.NewSharedInformerFactory(client, time.Second)
	policies := factory.Policies().V1beta1()
	c := NewController(dc, client,
		policies.ValidatingPolicies(), policies.NamespacedValidatingPolicies(),
		policies.ImageValidatingPolicies(), policies.NamespacedImageValidatingPolicies(),
		policies.MutatingPolicies(), policies.NamespacedMutatingPolicies(),
		policies.GeneratingPolicies(), policies.NamespacedGeneratingPolicies(),
		nil, nil, nil,
		"", webhook.NewStateRecorder(nil),
		false, "",
	).(*controller)
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "jobsets-policy", "")
	targets := func() []string {
		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))
		policy, err := client.PoliciesV1beta1().ValidatingPolicies().Get(ctx, "jobsets-policy", metav1.GetOptions{})
		require.NoError(t, err)
		var out []string
		for _, config := range policy.Status.Autogen.Configs {
			for _, target := range config.Targets {
				out = append(out, target.Resource)
			}
		}
		return out
	}
	// the add is queued once; before any status write, a second delivery can only come from a resync
	deliveries := 0
	require.Eventually(t, func() bool {
		for c.queue.Len() > 0 {
			item, _ := c.queue.Get()
			if item == any(key) {
				deliveries++
			}
			c.queue.Done(item)
		}
		return deliveries >= 2
	}, 10*time.Second, 50*time.Millisecond)

	assert.Empty(t, targets())

	kube.Resources = append(kube.Resources, &metav1.APIResourceList{GroupVersion: "jobset.x-k8s.io/v1alpha2", APIResources: []metav1.APIResource{{Name: "jobsets", SingularName: "jobset", Kind: "JobSet", Namespaced: true}}})
	meta.MaybeResetRESTMapper(mapper)

	assert.Equal(t, []string{"jobsets"}, targets())
}
