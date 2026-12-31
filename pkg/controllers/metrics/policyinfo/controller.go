package policyinfo

import (
	"context"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/metrics"
	"go.opentelemetry.io/otel/metric"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/cache"
)

// Informers maps a policies.kyverno.io resource name to its informer. The function is
// called only when the cluster serves the resource.
type Informers map[string]func() cache.SharedIndexInformer

type controller struct {
	metrics        metrics.PolicyInfoMetrics
	stores         []cache.Store
	checkNamespace func(string) bool
}

// NewController registers a scrape-time callback; call it before the informers start.
// It skips the resources that are not discoverable, so an absent CRD never leaves an
// informer that blocks the cache sync.
func NewController(discoveryClient discovery.ServerResourcesInterfaceWithContext, informers Informers, checkNamespace func(string) bool) {
	newController(discoveryClient, informers, metrics.GetPolicyInfoMetrics(), checkNamespace)
}

func newController(discoveryClient discovery.ServerResourcesInterfaceWithContext, informers Informers, m metrics.PolicyInfoMetrics, checkNamespace func(string) bool) {
	if m == nil {
		return
	}
	c := controller{
		metrics:        m,
		checkNamespace: checkNamespace,
	}
	served := servedResources(discoveryClient, discoveryTimeout)
	for resource, informer := range informers {
		if !served.Has(resource) {
			logger.Info("policy API not available, skipping metrics", "resource", resource)
			continue
		}
		c.stores = append(c.stores, informer().GetStore())
	}
	if len(c.stores) == 0 {
		return
	}
	if _, err := c.metrics.RegisterCallback(c.report); err != nil {
		logger.Error(err, "Failed to register callback")
	}
}

// discoveryTimeout bounds the startup discovery call so a silent API server cannot hang startup.
const discoveryTimeout = 10 * time.Second

func servedResources(client discovery.ServerResourcesInterfaceWithContext, timeout time.Duration) sets.Set[string] {
	gv := policiesv1beta1.SchemeGroupVersion.String()
	// The deadline cancels the in-flight request, so a hung transport is not leaked.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	served := sets.New[string]()
	resources, err := client.ServerResourcesForGroupVersionWithContext(ctx, gv)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to discover policy APIs", "groupVersion", gv)
		}
		return served
	}
	for _, resource := range resources.APIResources {
		served.Insert(resource.Name)
	}
	return served
}

func (c *controller) report(ctx context.Context, observer metric.Observer) error {
	for _, store := range c.stores {
		for _, obj := range store.List() {
			c.observe(ctx, observer, obj)
		}
	}
	return nil
}

func (c *controller) observe(ctx context.Context, observer metric.Observer, obj any) {
	policy, ok := obj.(interface {
		metav1.Object
		GetKind() string
	})
	if !ok || (c.checkNamespace != nil && !c.checkNamespace(policy.GetNamespace())) {
		return
	}
	var validationMode, backgroundMode string
	var ready *bool
	switch p := obj.(type) {
	case policiesv1beta1.ValidatingPolicyLike:
		_, _, background, validation := metrics.GetCELPolicyInfos(p)
		validationMode, backgroundMode = string(validation), string(background)
		ready = p.GetStatus().ConditionStatus.Ready
	case policiesv1beta1.ImageValidatingPolicyLike:
		_, _, background, validation := metrics.GetCELPolicyInfos(p)
		validationMode, backgroundMode = string(validation), string(background)
		ready = p.GetStatus().ConditionStatus.Ready
	case policiesv1beta1.MutatingPolicyLike:
		// The validation mode is ignored: GetCELPolicyInfos defaults it to Audit, and a mutating policy has none.
		_, _, background, _ := metrics.GetCELPolicyInfos(p)
		backgroundMode = string(background)
		ready = p.GetStatus().ConditionStatus.Ready
	case policiesv1beta1.GeneratingPolicyLike:
		ready = p.GetStatus().ConditionStatus.Ready
	case *policiesv1beta1.DeletingPolicy:
		ready = p.Status.ConditionStatus.Ready
	case *policiesv1beta1.NamespacedDeletingPolicy:
		ready = p.Status.ConditionStatus.Ready
	}
	c.metrics.ObserveInfo(ctx, observer, policy.GetKind(), policy.GetNamespace(), policy.GetName(), validationMode, backgroundMode)
	// An unset value means unknown, not 0: the deleting controller never sets it.
	if ready != nil {
		c.metrics.ObserveReady(ctx, observer, policy.GetKind(), policy.GetNamespace(), policy.GetName(), *ready)
	}
}
