package admissionpolicygenerator

import (
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/ext/wildcard"
	datautils "github.com/kyverno/kyverno/pkg/utils/data"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
)

// this file contains the handler functions for PolicyException resources.
func (c *controller) addCELException(obj *policiesv1beta1.PolicyException) {
	logger.V(2).Info("policy exception created", "uid", obj.GetUID(), "kind", obj.GetKind(), "name", obj.GetName())
	c.enqueueCELException(obj)
}

func (c *controller) updateCELException(old, obj *policiesv1beta1.PolicyException) {
	if datautils.DeepEqual(old.Spec, obj.Spec) {
		return
	}
	logger.V(2).Info("policy exception updated", "uid", obj.GetUID(), "kind", obj.GetKind(), "name", obj.GetName())
	// Enqueue both old and new refs so that policies matched only by the
	// previous pattern (e.g. a wildcard that was narrowed or removed) are
	// reconciled and stop applying the now-stale exception.
	c.enqueueCELException(old)
	c.enqueueCELException(obj)
}

func (c *controller) deleteCELException(obj *policiesv1beta1.PolicyException) {
	polex := kubeutils.GetObjectWithTombstone(obj).(*policiesv1beta1.PolicyException)

	logger.V(2).Info("policy exception deleted", "uid", polex.GetUID(), "kind", polex.GetKind(), "name", polex.GetName())
	c.enqueueCELException(obj)
}

func (c *controller) enqueueCELException(obj *policiesv1beta1.PolicyException) {
	for _, policy := range obj.Spec.PolicyRefs {
		if policy.Kind == "ValidatingPolicy" {
			if wildcard.ContainsWildcard(policy.Name) {
				vpols, err := c.vpolLister.List(labels.Everything())
				if err != nil {
					logger.Error(err, "unable to list validating policies for wildcard expansion", "pattern", policy.Name)
					continue
				}
				for _, vpol := range vpols {
					if wildcard.Match(policy.Name, vpol.Name) {
						c.enqueueVP(vpol)
					}
				}
			} else {
				vpol, err := c.getValidatingPolicy(policy.Name)
				if err != nil {
					if !apierrors.IsNotFound(err) {
						logger.Error(err, "unable to get validating policy from informer", "name", policy.Name)
					}
					continue
				}
				c.enqueueVP(vpol)
			}
		} else if policy.Kind == "MutatingPolicy" {
			if wildcard.ContainsWildcard(policy.Name) {
				mpols, err := c.mpolLister.List(labels.Everything())
				if err != nil {
					logger.Error(err, "unable to list mutating policies for wildcard expansion", "pattern", policy.Name)
					continue
				}
				for _, mpol := range mpols {
					if wildcard.Match(policy.Name, mpol.Name) {
						c.enqueueMP(mpol)
					}
				}
			} else {
				mpol, err := c.getMutatingPolicy(policy.Name)
				if err != nil {
					if !apierrors.IsNotFound(err) {
						logger.Error(err, "unable to get mutating policy from informer", "name", policy.Name)
					}
					continue
				}
				c.enqueueMP(mpol)
			}
		}
	}
}

// requeueAtExpiry arms the next deadline on every generation because the queue keeps
// only the earliest delay for each policy key. Exceptions are filtered by getCELExceptions;
// if one expires during generation, AddAfter's nonpositive delay queues it immediately.
func (c *controller) requeueAtExpiry(name, kind string, exceptions []policiesv1beta1.PolicyException) {
	var earliest time.Time
	for _, exception := range exceptions {
		if expiry := exception.Spec.ExpiresAt; expiry != nil && (earliest.IsZero() || expiry.Time.Before(earliest)) {
			earliest = expiry.Time
		}
	}
	if !earliest.IsZero() {
		c.queue.AddAfter(kind+"/"+name, time.Until(earliest))
	}
}
