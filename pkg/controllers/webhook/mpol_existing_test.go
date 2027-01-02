package webhook

import (
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	appsv1listers "k8s.io/client-go/listers/apps/v1"
	coordinationv1listers "k8s.io/client-go/listers/coordination/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
)

func newMutateExistingTestController(
	t *testing.T,
	deploy *appsv1.Deployment,
	mpols []*policiesv1beta1.MutatingPolicy,
	nmpols []*policiesv1beta1.NamespacedMutatingPolicy,
) (*controller, *recordingQueue) {
	t.Helper()
	newIndexer := func(objs ...any) cache.Indexer {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, obj := range objs {
			require.NoError(t, indexer.Add(obj))
		}
		return indexer
	}
	mpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, p := range mpols {
		require.NoError(t, mpolIndexer.Add(p))
	}
	nmpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, p := range nmpols {
		require.NoError(t, nmpolIndexer.Add(p))
	}
	deployIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if deploy != nil {
		require.NoError(t, deployIndexer.Add(deploy))
	}
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "kyverno-health",
			Namespace:   config.KyvernoNamespace(),
			Annotations: map[string]string{AnnotationLastRequestTime: time.Now().Format(time.RFC3339)},
		},
	}
	q := &recordingQueue{
		TypedRateLimitingInterface: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]()),
	}
	c := &controller{
		vpolLister:         policiesv1beta1listers.NewValidatingPolicyLister(newIndexer()),
		nvpolLister:        policiesv1beta1listers.NewNamespacedValidatingPolicyLister(newIndexer()),
		gpolLister:         policiesv1beta1listers.NewGeneratingPolicyLister(newIndexer()),
		ngpolLister:        policiesv1beta1listers.NewNamespacedGeneratingPolicyLister(newIndexer()),
		ivpolLister:        policiesv1beta1listers.NewImageValidatingPolicyLister(newIndexer()),
		nivpolLister:       policiesv1beta1listers.NewNamespacedImageValidatingPolicyLister(newIndexer()),
		mpolLister:         policiesv1beta1listers.NewMutatingPolicyLister(mpolIndexer),
		nmpolLister:        policiesv1beta1listers.NewNamespacedMutatingPolicyLister(nmpolIndexer),
		deploymentLister:   appsv1listers.NewDeploymentLister(deployIndexer),
		leaseLister:        coordinationv1listers.NewLeaseLister(newIndexer(lease)),
		runtime:            fakeRuntime{},
		queue:              q,
		stateRecorder:      NewStateRecorder(nil),
		celExpressionCache: NewExpressionCache(),
		servicePort:        9443,
		defaultTimeout:     10,
	}
	return c, q
}

func testDeployment(generation, observed int64, specReplicas, statusReplicas, updatedReplicas, availableReplicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       config.KyvernoDeploymentName(),
			Namespace:  config.KyvernoNamespace(),
			Generation: generation,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(specReplicas),
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: observed,
			Replicas:           statusReplicas,
			UpdatedReplicas:    updatedReplicas,
			AvailableReplicas:  availableReplicas,
		},
	}
}

func TestBuildForJSONPoliciesValidation_MutateExistingRolloutGate(t *testing.T) {
	constraints := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"configmaps"},
					Scope:       ptr.To(admissionregistrationv1.AllScopes),
				},
			},
		}},
	}
	eligibleMPOL := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "eligible-mpol"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: constraints,
			EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
				MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: ptr.To(true)},
			},
		},
	}
	admissionOnlyMPOL := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "admission-only"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: constraints,
		},
	}
	disabledAdmissionMPOL := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "admission-disabled"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: constraints,
			EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
				Admission:                   &policiesv1beta1.AdmissionConfiguration{Enabled: ptr.To(false)},
				MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: ptr.To(true)},
			},
		},
	}
	eligibleNMPOL := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "eligible-nmpol", Namespace: "team-a"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: constraints,
			EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
				MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: ptr.To(true)},
			},
		},
	}

	t.Run("defers registration during maxUnavailable mixed-version rollout", func(t *testing.T) {
		deploy := testDeployment(2, 2, 3, 3, 1, 3)
		c, q := newMutateExistingTestController(t, deploy, []*policiesv1beta1.MutatingPolicy{eligibleMPOL}, []*policiesv1beta1.NamespacedMutatingPolicy{eligibleNMPOL})
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		_, err := c.buildForJSONPoliciesValidation(config.NewDefaultConfiguration(false), nil, vwc)
		require.NoError(t, err)
		assert.Empty(t, vwc.Webhooks, "must not register /mpol-existing or /nmpol-existing while old pods remain")
		assert.NotEmpty(t, q.added, "must requeue resource webhooks until rollout completes")
	})

	t.Run("defers registration during surge", func(t *testing.T) {
		deploy := testDeployment(2, 2, 3, 4, 1, 3)
		c, q := newMutateExistingTestController(t, deploy, []*policiesv1beta1.MutatingPolicy{eligibleMPOL}, nil)
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		_, err := c.buildForJSONPoliciesValidation(config.NewDefaultConfiguration(false), nil, vwc)
		require.NoError(t, err)
		assert.Empty(t, vwc.Webhooks)
		assert.NotEmpty(t, q.added)
	})

	t.Run("defers registration when observedGeneration lags generation", func(t *testing.T) {
		deploy := testDeployment(3, 2, 3, 3, 3, 3)
		c, q := newMutateExistingTestController(t, deploy, []*policiesv1beta1.MutatingPolicy{eligibleMPOL}, nil)
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		_, err := c.buildForJSONPoliciesValidation(config.NewDefaultConfiguration(false), nil, vwc)
		require.NoError(t, err)
		assert.Empty(t, vwc.Webhooks)
		assert.NotEmpty(t, q.added)
	})

	t.Run("registers only eligible mutate-existing policies when rollout completes", func(t *testing.T) {
		deploy := testDeployment(2, 2, 3, 3, 3, 3)
		c, _ := newMutateExistingTestController(
			t,
			deploy,
			[]*policiesv1beta1.MutatingPolicy{eligibleMPOL, admissionOnlyMPOL, disabledAdmissionMPOL},
			[]*policiesv1beta1.NamespacedMutatingPolicy{eligibleNMPOL},
		)
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		_, err := c.buildForJSONPoliciesValidation(config.NewDefaultConfiguration(false), nil, vwc)
		require.NoError(t, err)
		require.Len(t, vwc.Webhooks, 2)

		assert.Equal(t, config.MutatingPolicyValidateWebhookName+"-fail", vwc.Webhooks[0].Name)
		require.NotNil(t, vwc.Webhooks[0].ClientConfig.Service)
		require.NotNil(t, vwc.Webhooks[0].ClientConfig.Service.Path)
		assert.Equal(t, "/mpol-existing/eligible-mpol", *vwc.Webhooks[0].ClientConfig.Service.Path)

		assert.Equal(t, config.NamespacedMutatingPolicyValidateWebhookName+"-fail", vwc.Webhooks[1].Name)
		require.NotNil(t, vwc.Webhooks[1].ClientConfig.Service)
		require.NotNil(t, vwc.Webhooks[1].ClientConfig.Service.Path)
		assert.Equal(t, "/nmpol-existing/eligible-nmpol", *vwc.Webhooks[1].ClientConfig.Service.Path)
	})

	t.Run("registers initially when old pods are gone even if one new replica is unavailable", func(t *testing.T) {
		deploy := testDeployment(2, 2, 3, 3, 3, 2)
		c, q := newMutateExistingTestController(
			t,
			deploy,
			[]*policiesv1beta1.MutatingPolicy{eligibleMPOL},
			[]*policiesv1beta1.NamespacedMutatingPolicy{eligibleNMPOL},
		)
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		_, err := c.buildForJSONPoliciesValidation(config.NewDefaultConfiguration(false), nil, vwc)
		require.NoError(t, err)
		require.Len(t, vwc.Webhooks, 2, "must register once all old pods are gone even if one new replica is unhealthy")
		assert.Equal(t, config.MutatingPolicyValidateWebhookName+"-fail", vwc.Webhooks[0].Name)
		assert.Equal(t, config.NamespacedMutatingPolicyValidateWebhookName+"-fail", vwc.Webhooks[1].Name)
		assert.Empty(t, q.added)
	})

	t.Run("rebuilds already-registered webhooks normally while a replica is down", func(t *testing.T) {
		deploy := testDeployment(2, 2, 3, 3, 1, 2)
		addedMPOL := eligibleMPOL.DeepCopy()
		addedMPOL.Name = "added-mpol"
		newCA := []byte("rotated-ca-bundle")

		c, _ := newMutateExistingTestController(
			t,
			deploy,
			[]*policiesv1beta1.MutatingPolicy{addedMPOL},
			[]*policiesv1beta1.NamespacedMutatingPolicy{eligibleNMPOL},
		)
		existingVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: config.ValidatingWebhookConfigurationName},
			Webhooks: []admissionregistrationv1.ValidatingWebhook{
				{
					Name: config.MutatingPolicyValidateWebhookName + "-fail",
					ClientConfig: admissionregistrationv1.WebhookClientConfig{
						CABundle: []byte("stale-ca-bundle"),
						Service:  &admissionregistrationv1.ServiceReference{Path: ptr.To("/mpol-existing/deleted-mpol")},
					},
				},
				{
					Name: config.NamespacedMutatingPolicyValidateWebhookName + "-fail",
					ClientConfig: admissionregistrationv1.WebhookClientConfig{
						CABundle: []byte("stale-ca-bundle"),
						Service:  &admissionregistrationv1.ServiceReference{Path: ptr.To("/nmpol-existing/eligible-nmpol")},
					},
				},
				{
					Name: config.ValidatingPolicyWebhookName + "-fail",
				},
			},
		}
		vwcIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, vwcIndexer.Add(existingVWC))
		c.vwcLister = admissionregistrationv1listers.NewValidatingWebhookConfigurationLister(vwcIndexer)

		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		_, err := c.buildForJSONPoliciesValidation(config.NewDefaultConfiguration(false), newCA, vwc)
		require.NoError(t, err)
		require.Len(t, vwc.Webhooks, 2, "must rebuild already-registered mutate-existing webhooks normally")

		assert.Equal(t, config.MutatingPolicyValidateWebhookName+"-fail", vwc.Webhooks[0].Name)
		require.NotNil(t, vwc.Webhooks[0].ClientConfig.Service)
		require.NotNil(t, vwc.Webhooks[0].ClientConfig.Service.Path)
		assert.Equal(t, "/mpol-existing/added-mpol", *vwc.Webhooks[0].ClientConfig.Service.Path, "new policy must be added and deleted policy removed")
		assert.Equal(t, newCA, vwc.Webhooks[0].ClientConfig.CABundle, "CA bundle must be refreshed")

		assert.Equal(t, config.NamespacedMutatingPolicyValidateWebhookName+"-fail", vwc.Webhooks[1].Name)
		assert.Equal(t, newCA, vwc.Webhooks[1].ClientConfig.CABundle, "CA bundle must be refreshed for namespaced webhook")
	})

	t.Run("separates ignore and fail basic policy paths to avoid duplicate URs", func(t *testing.T) {
		deploy := testDeployment(2, 2, 3, 3, 3, 3)
		ignoreMPOL := eligibleMPOL.DeepCopy()
		ignoreMPOL.Name = "pol-ignore"
		ignoreMPOL.Spec.FailurePolicy = ptr.To(admissionregistrationv1.Ignore)
		failMPOL := eligibleMPOL.DeepCopy()
		failMPOL.Name = "pol-fail"
		failMPOL.Spec.FailurePolicy = ptr.To(admissionregistrationv1.Fail)

		c, _ := newMutateExistingTestController(
			t,
			deploy,
			[]*policiesv1beta1.MutatingPolicy{ignoreMPOL, failMPOL},
			nil,
		)
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		_, err := c.buildForJSONPoliciesValidation(config.NewDefaultConfiguration(false), nil, vwc)
		require.NoError(t, err)
		require.Len(t, vwc.Webhooks, 2)

		assert.Equal(t, config.MutatingPolicyValidateWebhookName+"-fail", vwc.Webhooks[0].Name)
		require.NotNil(t, vwc.Webhooks[0].ClientConfig.Service)
		require.NotNil(t, vwc.Webhooks[0].ClientConfig.Service.Path)
		assert.Equal(t, "/mpol-existing/pol-fail", *vwc.Webhooks[0].ClientConfig.Service.Path)

		assert.Equal(t, config.MutatingPolicyValidateWebhookName+"-ignore", vwc.Webhooks[1].Name)
		require.NotNil(t, vwc.Webhooks[1].ClientConfig.Service)
		require.NotNil(t, vwc.Webhooks[1].ClientConfig.Service.Path)
		assert.Equal(t, "/mpol-existing/pol-ignore", *vwc.Webhooks[1].ClientConfig.Service.Path)
	})

	t.Run("registers mutate-existing webhooks when deployment is not found", func(t *testing.T) {
		c, q := newMutateExistingTestController(
			t,
			nil,
			[]*policiesv1beta1.MutatingPolicy{eligibleMPOL},
			[]*policiesv1beta1.NamespacedMutatingPolicy{eligibleNMPOL},
		)
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		_, err := c.buildForJSONPoliciesValidation(config.NewDefaultConfiguration(false), nil, vwc)
		require.NoError(t, err)
		require.Len(t, vwc.Webhooks, 2, "must not block registration forever on NotFound deployment")
		assert.Equal(t, config.MutatingPolicyValidateWebhookName+"-fail", vwc.Webhooks[0].Name)
		assert.Equal(t, config.NamespacedMutatingPolicyValidateWebhookName+"-fail", vwc.Webhooks[1].Name)
		assert.Empty(t, q.added, "must not loop enqueueResourceWebhooks on NotFound deployment")
	})
}
