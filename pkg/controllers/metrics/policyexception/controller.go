package policyexception

import (
	"context"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	policiesv1beta1informers "github.com/kyverno/kyverno/pkg/client/informers/externalversions/policies.kyverno.io/v1beta1"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/metrics"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/apimachinery/pkg/labels"
)

type controller struct {
	metrics        metrics.PolicyExceptionMetrics
	lister         policiesv1beta1listers.PolicyExceptionLister
	checkNamespace func(string) bool
}

// NewController registers a scrape-time callback; call it before the informers start.
func NewController(informer policiesv1beta1informers.PolicyExceptionInformer, checkNamespace func(string) bool) {
	c := controller{
		metrics:        metrics.GetPolicyExceptionMetrics(),
		lister:         informer.Lister(),
		checkNamespace: checkNamespace,
	}
	if c.metrics != nil {
		if _, err := c.metrics.RegisterCallback(c.report); err != nil {
			logger.Error(err, "Failed to register callback")
		}
	}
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
