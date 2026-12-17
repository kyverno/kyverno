package policyexception

import (
	"context"
	"slices"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	policiesv1beta1informers "github.com/kyverno/kyverno/pkg/client/informers/externalversions/policies.kyverno.io/v1beta1"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/metrics"
	"go.opentelemetry.io/otel/metric"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/discovery"
)

type controller struct {
	metrics        metrics.PolicyExceptionMetrics
	lister         policiesv1beta1listers.PolicyExceptionLister
	checkNamespace func(string) bool
}

// NewController registers a scrape-time callback; call it before the informers start.
// It skips registration when the PolicyException API is not discoverable, so an
// absent CRD never leaves an informer that blocks the cache sync.
func NewController(discoveryClient discovery.ServerResourcesInterfaceWithContext, informer policiesv1beta1informers.PolicyExceptionInformer, checkNamespace func(string) bool) {
	newController(discoveryClient, informer, metrics.GetPolicyExceptionMetrics(), checkNamespace)
}

func newController(discoveryClient discovery.ServerResourcesInterfaceWithContext, informer policiesv1beta1informers.PolicyExceptionInformer, m metrics.PolicyExceptionMetrics, checkNamespace func(string) bool) {
	if !hasPolicyExceptions(discoveryClient, discoveryTimeout) {
		return
	}
	c := controller{
		metrics:        m,
		lister:         informer.Lister(),
		checkNamespace: checkNamespace,
	}
	if c.metrics != nil {
		if _, err := c.metrics.RegisterCallback(c.report); err != nil {
			logger.Error(err, "Failed to register callback")
		}
	}
}

// discoveryTimeout bounds the startup discovery call so a silent API server cannot hang startup.
const discoveryTimeout = 10 * time.Second

func hasPolicyExceptions(client discovery.ServerResourcesInterfaceWithContext, timeout time.Duration) bool {
	gv := policiesv1beta1.SchemeGroupVersion.String()
	// The deadline cancels the in-flight request, so a hung transport is not leaked.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resources, err := client.ServerResourcesForGroupVersionWithContext(ctx, gv)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to discover PolicyException API, skipping metrics", "groupVersion", gv)
		} else {
			logger.Info("PolicyException API not installed, skipping metrics", "groupVersion", gv)
		}
		return false
	}
	return slices.ContainsFunc(resources.APIResources, func(r metav1.APIResource) bool { return r.Name == "policyexceptions" })
}

func (c *controller) report(ctx context.Context, observer metric.Observer) error {
	exceptions, err := c.lister.List(labels.Everything())
	if err != nil {
		logger.Error(err, "failed to list policy exceptions")
		return err
	}
	collect(ctx, observer, c.metrics, exceptions, c.checkNamespace)
	return nil
}

func collect(ctx context.Context, observer metric.Observer, m metrics.PolicyExceptionMetrics, exceptions []*policiesv1beta1.PolicyException, checkNamespace func(string) bool) {
	for _, polex := range exceptions {
		if checkNamespace != nil && !checkNamespace(polex.Namespace) {
			continue
		}
		seen := map[policiesv1beta1.PolicyRef]struct{}{}
		for _, ref := range polex.Spec.PolicyRefs {
			if _, ok := seen[ref]; ok {
				continue
			}
			seen[ref] = struct{}{}
			m.ObserveInfo(ctx, observer, polex.Namespace, polex.Name, ref.Kind, ref.Name)
		}
		// Keep refless exceptions visible, they can slip past webhook validation.
		if len(seen) == 0 {
			m.ObserveInfo(ctx, observer, polex.Namespace, polex.Name, "", "")
		}
		if polex.Spec.ExpiresAt != nil {
			m.ObserveExpiresAt(ctx, observer, polex.Namespace, polex.Name, polex.Spec.ExpiresAt.Time)
		}
	}
}
