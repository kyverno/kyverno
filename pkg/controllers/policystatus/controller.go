package policystatus

import (
	"context"
	baseerrors "errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	auth "github.com/kyverno/kyverno/pkg/auth/checker"
	ivpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/ivpol/autogen"
	mpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/mpol/autogen"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
	kyvernoclient "github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	policiesv1beta1informers "github.com/kyverno/kyverno/pkg/client/informers/externalversions/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/controllers"
	"github.com/kyverno/kyverno/pkg/controllers/webhook"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	datautils "github.com/kyverno/kyverno/pkg/utils/data"
	"go.uber.org/multierr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	admissionregistrationv1informers "k8s.io/client-go/informers/admissionregistration/v1"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
)

const (
	ControllerName string = "status-controller"
	Workers        int    = 3
	maxRetries     int    = 3
)

type Controller interface {
	controllers.Controller
}

type controller struct {
	dclient          dclient.Interface
	client           kyvernoclient.Interface
	queue            workqueue.TypedRateLimitingInterface[any]
	authChecker      auth.AuthChecker
	polStateRecorder webhook.StateRecorder
	vapLister        admissionregistrationv1listers.ValidatingAdmissionPolicyLister
	vapbindingLister admissionregistrationv1listers.ValidatingAdmissionPolicyBindingLister
}

func NewController(
	dclient dclient.Interface,
	client kyvernoclient.Interface,
	vpolInformer policiesv1beta1informers.ValidatingPolicyInformer,
	nvpolInformer policiesv1beta1informers.NamespacedValidatingPolicyInformer,
	ivpolInformer policiesv1beta1informers.ImageValidatingPolicyInformer,
	nivpolInformer policiesv1beta1informers.NamespacedImageValidatingPolicyInformer,
	mpolInformer policiesv1beta1informers.MutatingPolicyInformer,
	nmpolInformer policiesv1beta1informers.NamespacedMutatingPolicyInformer,
	gpolInformer policiesv1beta1informers.GeneratingPolicyInformer,
	ngpolInformer policiesv1beta1informers.NamespacedGeneratingPolicyInformer,
	vapInformer admissionregistrationv1informers.ValidatingAdmissionPolicyInformer,
	vapBindingInformer admissionregistrationv1informers.ValidatingAdmissionPolicyBindingInformer,
	reportsSA string,
	polStateRecorder webhook.StateRecorder,
) Controller {
	c := &controller{
		dclient: dclient,
		client:  client,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[any](),
			workqueue.TypedRateLimitingQueueConfig[any]{Name: ControllerName}),
		authChecker:      auth.NewSubjectChecker(dclient.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), reportsSA, nil),
		polStateRecorder: polStateRecorder,
	}

	enqueueFunc := controllerutils.LogError(logger, controllerutils.Parse(controllerutils.MetaNamespaceKey, controllerutils.Queue(c.queue)))
	_, err := controllerutils.AddEventHandlers(
		vpolInformer.Informer(),
		controllerutils.AddFunc(logger, enqueueFunc),
		controllerutils.UpdateFunc(logger, enqueueFunc),
		nil,
	)
	if err != nil {
		logger.Error(err, "failed to register event handlers for webhook state recorder")
	}

	_, _, err = controllerutils.AddExplicitEventHandlers(
		logger,
		vpolInformer.Informer(),
		c.queue,
		func(obj interface{}) cache.ExplicitKey {
			vpol, ok := obj.(*policiesv1beta1.ValidatingPolicy)
			if !ok {
				return ""
			}
			return cache.ExplicitKey(webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, ""))
		},
	)
	if err != nil {
		logger.Error(err, "failed to register event handlers for ValidatingPolicy")
	}

	_, _, err = controllerutils.AddExplicitEventHandlers(
		logger,
		nvpolInformer.Informer(),
		c.queue,
		func(obj interface{}) cache.ExplicitKey {
			nvpol, ok := obj.(*policiesv1beta1.NamespacedValidatingPolicy)
			if !ok {
				return ""
			}
			return cache.ExplicitKey(webhook.BuildRecorderKey(webhook.NamespacedValidatingPolicyType, nvpol.Name, nvpol.Namespace))
		},
	)
	if err != nil {
		logger.Error(err, "failed to register event handlers for NamespacedValidatingPolicy")
	}

	_, _, err = controllerutils.AddExplicitEventHandlers(
		logger,
		ivpolInformer.Informer(),
		c.queue,
		func(obj interface{}) cache.ExplicitKey {
			ivpol, ok := obj.(*policiesv1beta1.ImageValidatingPolicy)
			if !ok {
				return ""
			}
			return cache.ExplicitKey(webhook.BuildRecorderKey(webhook.ImageValidatingPolicyType, ivpol.Name, ""))
		},
	)
	if err != nil {
		logger.Error(err, "failed to register event handlers for ImageValidatingPolicy")
	}

	_, _, err = controllerutils.AddExplicitEventHandlers(
		logger,
		nivpolInformer.Informer(),
		c.queue,
		func(obj interface{}) cache.ExplicitKey {
			nivpol, ok := obj.(*policiesv1beta1.NamespacedImageValidatingPolicy)
			if !ok {
				return ""
			}
			return cache.ExplicitKey(webhook.BuildRecorderKey(webhook.NamespacedImageValidatingPolicyType, nivpol.Name, nivpol.Namespace))
		},
	)
	if err != nil {
		logger.Error(err, "failed to register event handlers for NamespacedImageValidatingPolicy")
	}

	_, _, err = controllerutils.AddExplicitEventHandlers(
		logger,
		mpolInformer.Informer(),
		c.queue,
		func(obj interface{}) cache.ExplicitKey {
			mpol, ok := obj.(*policiesv1beta1.MutatingPolicy)
			if !ok {
				return ""
			}
			return cache.ExplicitKey(webhook.BuildRecorderKey(webhook.MutatingPolicyType, mpol.Name, ""))
		},
	)
	if err != nil {
		logger.Error(err, "failed to register event handlers for MutatingPolicy")
	}

	_, _, err = controllerutils.AddExplicitEventHandlers(
		logger,
		nmpolInformer.Informer(),
		c.queue,
		func(obj interface{}) cache.ExplicitKey {
			nmpol, ok := obj.(*policiesv1beta1.NamespacedMutatingPolicy)
			if !ok {
				return ""
			}
			return cache.ExplicitKey(webhook.BuildRecorderKey(webhook.NamespacedMutatingPolicyType, nmpol.Name, nmpol.Namespace))
		},
	)
	if err != nil {
		logger.Error(err, "failed to register event handlers for NamespacedMutatingPolicy")
	}

	_, _, err = controllerutils.AddExplicitEventHandlers(
		logger,
		gpolInformer.Informer(),
		c.queue,
		func(obj interface{}) cache.ExplicitKey {
			gpol, ok := obj.(*policiesv1beta1.GeneratingPolicy)
			if !ok {
				return ""
			}
			return cache.ExplicitKey(webhook.BuildRecorderKey(webhook.GeneratingPolicyType, gpol.Name, ""))
		},
	)
	if err != nil {
		logger.Error(err, "failed to register event handlers for GeneratingPolicy")
	}

	_, _, err = controllerutils.AddExplicitEventHandlers(
		logger,
		ngpolInformer.Informer(),
		c.queue,
		func(obj interface{}) cache.ExplicitKey {
			ngpol, ok := obj.(*policiesv1beta1.NamespacedGeneratingPolicy)
			if !ok {
				return ""
			}
			return cache.ExplicitKey(webhook.BuildRecorderKey(webhook.NamespacedGeneratingPolicyType, ngpol.Name, ngpol.Namespace))
		},
	)
	if err != nil {
		logger.Error(err, "failed to register event handlers for NamespacedGeneratingPolicy")
	}

	if vapInformer != nil {
		c.vapLister = vapInformer.Lister()
		_, err = controllerutils.AddEventHandlers(
			vapInformer.Informer(),
			c.enqueueOwningVPol,
			func(oldObj, newObj interface{}) {
				oldVAP, ok1 := oldObj.(*admissionregistrationv1.ValidatingAdmissionPolicy)
				newVAP, ok2 := newObj.(*admissionregistrationv1.ValidatingAdmissionPolicy)
				if !ok1 || !ok2 {
					return
				}
				if oldVAP.GetResourceVersion() != newVAP.GetResourceVersion() ||
					oldVAP.GetGeneration() != newVAP.GetGeneration() ||
					!datautils.DeepEqual(oldVAP.Status, newVAP.Status) ||
					!datautils.DeepEqual(oldVAP.GetDeletionTimestamp(), newVAP.GetDeletionTimestamp()) {
					c.enqueueOwningVPol(newVAP)
				}
			},
			c.enqueueOwningVPol,
		)
		if err != nil {
			logger.Error(err, "failed to register event handlers for ValidatingAdmissionPolicy")
		}
	}

	if vapBindingInformer != nil {
		c.vapbindingLister = vapBindingInformer.Lister()
		_, err = controllerutils.AddEventHandlers(
			vapBindingInformer.Informer(),
			c.enqueueOwningVPol,
			func(oldObj, newObj interface{}) {
				oldBinding, ok1 := oldObj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				newBinding, ok2 := newObj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				if !ok1 || !ok2 {
					return
				}
				if oldBinding.GetResourceVersion() != newBinding.GetResourceVersion() ||
					!datautils.DeepEqual(oldBinding.Spec, newBinding.Spec) ||
					!datautils.DeepEqual(oldBinding.GetDeletionTimestamp(), newBinding.GetDeletionTimestamp()) {
					c.enqueueOwningVPol(newBinding)
				}
			},
			c.enqueueOwningVPol,
		)
		if err != nil {
			logger.Error(err, "failed to register event handlers for ValidatingAdmissionPolicyBinding")
		}
	}

	return c
}

func (c *controller) enqueueOwningVPol(raw interface{}) {
	metaObj, ok := raw.(metav1.Object)
	if !ok {
		return
	}
	if vpolName, ok := admissionpolicy.OwningValidatingPolicyName(metaObj); ok {
		c.queue.Add(webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpolName, ""))
	}
}

func (c controller) Run(ctx context.Context, workers int) {
	controllerutils.Run(ctx, logger, ControllerName, time.Second, c.queue, workers, maxRetries, c.reconcile, c.watchdog)
}

func (c *controller) watchdog(ctx context.Context, logger logr.Logger) {
	for key := range c.polStateRecorder.NotifyChannel() {
		c.queue.Add(key)
	}
}

// retryStatusUpdate wraps a get+update function with RetryOnConflict, silently
// dropping NotFound errors (the policy was deleted before we could update it).
// Pass a logger enriched with policy identity (e.g. policyKind, name, namespace)
// so NotFound skips remain attributable in logs.
func retryStatusUpdate(logger logr.Logger, fn func() error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := fn(); err != nil {
			if errors.IsNotFound(err) {
				logger.V(4).Info("policy not found, skipping status update")
				return nil
			}
			return err
		}
		return nil
	})
}

func (c controller) reconcile(ctx context.Context, logger logr.Logger, key string, _ string, _ string) error {
	polType, name, namespace := webhook.ParseRecorderKey(key)
	l := logger.WithValues("policyKind", polType, "name", name, "namespace", namespace)
	switch polType {
	case webhook.ValidatingPolicyType:
		return retryStatusUpdate(l, func() error {
			vpol, err := c.client.PoliciesV1beta1().ValidatingPolicies().Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			return c.updateVpolStatus(ctx, vpol)
		})
	case webhook.NamespacedValidatingPolicyType:
		return retryStatusUpdate(l, func() error {
			nvpol, err := c.client.PoliciesV1beta1().NamespacedValidatingPolicies(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			return c.updateNVpolStatus(ctx, nvpol)
		})
	case webhook.ImageValidatingPolicyType:
		return retryStatusUpdate(l, func() error {
			ivpol, err := c.client.PoliciesV1beta1().ImageValidatingPolicies().Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			return c.updateIvpolStatus(ctx, ivpol)
		})
	case webhook.NamespacedImageValidatingPolicyType:
		return retryStatusUpdate(l, func() error {
			nivpol, err := c.client.PoliciesV1beta1().NamespacedImageValidatingPolicies(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			return c.updateNivpolStatus(ctx, nivpol)
		})
	case webhook.MutatingPolicyType:
		return retryStatusUpdate(l, func() error {
			mpol, err := c.client.PoliciesV1beta1().MutatingPolicies().Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			return c.updateMpolStatus(ctx, mpol)
		})
	case webhook.NamespacedMutatingPolicyType:
		return retryStatusUpdate(l, func() error {
			nmpol, err := c.client.PoliciesV1beta1().NamespacedMutatingPolicies(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			return c.updateNMpolStatus(ctx, nmpol)
		})
	case webhook.GeneratingPolicyType:
		return retryStatusUpdate(l, func() error {
			gpol, err := c.client.PoliciesV1beta1().GeneratingPolicies().Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			return c.updateGpolStatus(ctx, gpol)
		})
	case webhook.NamespacedGeneratingPolicyType:
		return retryStatusUpdate(l, func() error {
			ngpol, err := c.client.PoliciesV1beta1().NamespacedGeneratingPolicies(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			return c.updateNGpolStatus(ctx, ngpol)
		})
	}
	return nil
}

func (c controller) reconcileConditions(ctx context.Context, policy engineapi.GenericPolicy) *policiesv1beta1.ConditionStatus {
	var key string
	var matchConstraints admissionregistrationv1.MatchResources
	// autogenMatchConstraints holds the match constraints of every autogen'd config
	// (built-in controllers and custom-CRD extraction targets alike), recomputed fresh
	// here rather than read from status - status.Autogen.Configs reflects the *previous*
	// reconcile's result, so reading it would leave the RBAC check one cycle stale
	// whenever autogen targets change (including on a brand-new policy, where it's
	// still empty). See reconcileRBACPermissionsCondition.
	var autogenMatchConstraints []*admissionregistrationv1.MatchResources
	status := &policiesv1beta1.ConditionStatus{}
	backgroundOnly := false
	// backgroundEnabled gates the reports-controller RBAC permission check below.
	// GeneratingPolicies have no background toggle (they are inherently background),
	// so they keep the default of true and are always checked.
	backgroundEnabled := true
	switch policy.GetKind() {
	case webhook.MutatingPolicyType:
		key = webhook.BuildRecorderKey(webhook.MutatingPolicyType, policy.GetName(), "")
		matchConstraints = policy.AsMutatingPolicy().GetMatchConstraints()
		backgroundEnabled = policy.AsMutatingPolicy().GetSpec().BackgroundEnabled()
		// admission-disabled policies are not registered in the webhook by design,
		// so the webhook-configured condition must not gate their readiness.
		backgroundOnly = !policy.AsMutatingPolicy().GetSpec().AdmissionEnabled()
		// MutatingPolicy uses v1beta1.ConditionStatus, convert to return type
		v1beta1Status := policy.AsMutatingPolicy().GetStatus().ConditionStatus
		status = &v1beta1Status
		autogenMatchConstraints = c.resolveMpolAutogenMatchConstraints(policy.AsMutatingPolicy())
	case webhook.NamespacedMutatingPolicyType:
		key = webhook.BuildRecorderKey(webhook.NamespacedMutatingPolicyType, policy.GetName(), policy.GetNamespace())
		matchConstraints = policy.AsNamespacedMutatingPolicy().GetMatchConstraints()
		backgroundEnabled = policy.AsNamespacedMutatingPolicy().GetSpec().BackgroundEnabled()
		backgroundOnly = !policy.AsNamespacedMutatingPolicy().GetSpec().AdmissionEnabled()
		// NamespacedMutatingPolicy uses v1beta1.ConditionStatus, convert to return type
		v1beta1Status := policy.AsNamespacedMutatingPolicy().GetStatus().ConditionStatus
		status = &v1beta1Status
		autogenMatchConstraints = c.resolveMpolAutogenMatchConstraints(policy.AsNamespacedMutatingPolicy())
	case webhook.GeneratingPolicyType:
		key = webhook.BuildRecorderKey(webhook.GeneratingPolicyType, policy.GetName(), "")
		matchConstraints = policy.AsGeneratingPolicy().GetMatchConstraints()
		// GeneratingPolicy uses v1alpha1.ConditionStatus, convert to v1beta1
		v1alpha1Status := policy.AsGeneratingPolicy().GetStatus().ConditionStatus
		status = &policiesv1beta1.ConditionStatus{
			Conditions: v1alpha1Status.Conditions,
			Ready:      v1alpha1Status.Ready,
			Message:    v1alpha1Status.Message,
		}
	case webhook.NamespacedGeneratingPolicyType:
		key = webhook.BuildRecorderKey(webhook.NamespacedGeneratingPolicyType, policy.GetName(), policy.GetNamespace())
		matchConstraints = policy.AsNamespacedGeneratingPolicy().GetMatchConstraints()
		// NamespacedGeneratingPolicy uses v1alpha1.ConditionStatus, convert to v1beta1
		v1alpha1Status := policy.AsNamespacedGeneratingPolicy().GetStatus().ConditionStatus
		status = &policiesv1beta1.ConditionStatus{
			Conditions: v1alpha1Status.Conditions,
			Ready:      v1alpha1Status.Ready,
			Message:    v1alpha1Status.Message,
		}
	}

	if !backgroundOnly {
		if ready, ok := c.polStateRecorder.Ready(key); ready {
			status.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionTrue, "Webhook configured.")
		} else if ok {
			status.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionFalse, "Policy is not configured in the webhook.")
		}
	}

	c.reconcileRBACPermissionsCondition(ctx, status, matchConstraints, autogenMatchConstraints, backgroundEnabled)
	return status
}

// resolveMpolAutogenMatchConstraints recomputes the MutatingPolicy's autogen'd configs
// (built-in controllers and custom-CRD extraction targets alike) and returns each one's
// match constraints, for the RBAC permission check in reconcileRBACPermissionsCondition.
func (c controller) resolveMpolAutogenMatchConstraints(policy policiesv1beta1.MutatingPolicyLike) []*admissionregistrationv1.MatchResources {
	rules, err := mpolautogen.Autogen(policy)
	if err != nil {
		logger.V(4).Info("failed to compute autogen configs for RBAC permission check", "policy", policy.GetName(), "error", err)
		return nil
	}
	return extractAutogenMatchConstraints(rules, func(cfg policiesv1beta1.MutatingPolicyAutogen) *admissionregistrationv1.MatchResources {
		if cfg.Spec == nil {
			return nil
		}
		return cfg.Spec.MatchConstraints
	})
}

// resolveVpolAutogenMatchConstraints is the ValidatingPolicy equivalent of
// resolveMpolAutogenMatchConstraints.
func (c controller) resolveVpolAutogenMatchConstraints(policy policiesv1beta1.ValidatingPolicyLike) []*admissionregistrationv1.MatchResources {
	rules, err := vpolautogen.Autogen(policy)
	if err != nil {
		logger.V(4).Info("failed to compute autogen configs for RBAC permission check", "policy", policy.GetName(), "error", err)
		return nil
	}
	return extractAutogenMatchConstraints(rules, func(cfg policiesv1beta1.ValidatingPolicyAutogen) *admissionregistrationv1.MatchResources {
		if cfg.Spec == nil {
			return nil
		}
		return cfg.Spec.MatchConstraints
	})
}

// resolveIvpolAutogenMatchConstraints is the ImageValidatingPolicy equivalent of
// resolveMpolAutogenMatchConstraints.
func (c controller) resolveIvpolAutogenMatchConstraints(policy policiesv1beta1.ImageValidatingPolicyLike) []*admissionregistrationv1.MatchResources {
	rules, err := ivpolautogen.Autogen(policy)
	if err != nil {
		logger.V(4).Info("failed to compute autogen configs for RBAC permission check", "policy", policy.GetName(), "error", err)
		return nil
	}
	return extractAutogenMatchConstraints(rules, func(cfg policiesv1beta1.ImageValidatingPolicyAutogen) *admissionregistrationv1.MatchResources {
		if cfg.Spec == nil {
			return nil
		}
		return cfg.Spec.MatchConstraints
	})
}

// extractAutogenMatchConstraints pulls the non-nil match constraints out of an autogen
// config map (shape shared by ValidatingPolicyAutogen/MutatingPolicyAutogen/ImageValidatingPolicyAutogen).
func extractAutogenMatchConstraints[T any](configs map[string]T, matchConstraints func(T) *admissionregistrationv1.MatchResources) []*admissionregistrationv1.MatchResources {
	var out []*admissionregistrationv1.MatchResources
	for _, cfg := range configs {
		if mc := matchConstraints(cfg); mc != nil {
			out = append(out, mc)
		}
	}
	return out
}

// reconcileRBACPermissionsCondition sets the RBACPermissionsGranted condition.
// The reports controller only needs get/list/watch on the matched resources to
// perform background scanning, so when background scanning is disabled the check
// is skipped and the condition is reported as satisfied. This prevents
// admission-only policies from being marked not-ready (and forcing operators to
// grant otherwise-unnecessary read permissions) merely because the reports
// controller cannot list the matched resource types.
//
// The check covers both the policy's own matchConstraints and every autogen'd
// config's matchConstraints (autogenMatchConstraints), so a policy autogen'd for a
// custom workload CRD (e.g. Argo Rollout, JobSet) is correctly marked not-ready
// until RBAC for that CRD is granted - mirroring the same scope the reports
// controller itself watches (see kindsFromPolicyAndAutogen in
// pkg/controllers/report/resource/controller.go). Without this, the condition
// only ever reflects the policy's own resource (frequently just "pods", which is
// always readable), silently reporting "ready" while the reports controller is
// actually failing to watch the autogen'd target with a Forbidden error.
func (c controller) reconcileRBACPermissionsCondition(ctx context.Context, status *policiesv1beta1.ConditionStatus, matchConstraints admissionregistrationv1.MatchResources, autogenMatchConstraints []*admissionregistrationv1.MatchResources, backgroundEnabled bool) {
	if !backgroundEnabled {
		status.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeRBACPermissionsGranted, metav1.ConditionTrue, "Background scanning disabled; reporting permissions not required.")
		return
	}
	gvrs := c.resolveGVRs(matchConstraints.ResourceRules)
	for _, mc := range autogenMatchConstraints {
		gvrs = append(gvrs, c.resolveGVRs(mc.ResourceRules)...)
	}
	errs := c.permissionsCheck(ctx, gvrs)
	if errs != nil {
		msg := fmt.Sprintf("Policy is not ready for reporting, missing permissions: %v.", multierr.Combine(errs...))
		if len(autogenMatchConstraints) > 0 {
			msg += " If this is for an autogen'd custom workload CRD, grant it via reportsController.rbac.clusterRole.extraResources in the Helm values (or an equivalent ClusterRole labeled rbac.kyverno.io/aggregate-to-reports-controller)."
		}
		status.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeRBACPermissionsGranted, metav1.ConditionFalse, msg)
	} else {
		status.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeRBACPermissionsGranted, metav1.ConditionTrue, "Policy is ready for reporting.")
	}
}

func (c controller) reconcileBeta1Conditions(ctx context.Context, policy engineapi.GenericPolicy) (*policiesv1beta1.ConditionStatus, error) {
	var key string
	var matchConstraints admissionregistrationv1.MatchResources
	// see the comment on autogenMatchConstraints in reconcileConditions
	var autogenMatchConstraints []*admissionregistrationv1.MatchResources
	status := &policiesv1beta1.ConditionStatus{}
	backgroundOnly := false
	// vapGenerated is true once a ValidatingAdmissionPolicy has been generated for
	// this policy. Admission is then enforced by the generated VAP rather than
	// Kyverno's own webhook, and the policy is deliberately no longer registered
	// there, so readiness must reflect the generated VAP and binding state in the
	// API server rather than Kyverno's webhook recorder.
	vapGenerated := false
	// backgroundEnabled gates the reports-controller RBAC permission check below:
	// get/list/watch on the matched resources is only needed for background
	// scanning, so an admission-only policy must not be marked not-ready for
	// lacking those permissions.
	backgroundEnabled := true
	switch policy.GetKind() {
	case webhook.ImageValidatingPolicyType:
		key = webhook.BuildRecorderKey(webhook.ImageValidatingPolicyType, policy.GetName(), "")
		matchConstraints = policy.AsImageValidatingPolicy().GetMatchConstraints()
		backgroundEnabled = policy.AsImageValidatingPolicy().GetSpec().BackgroundEnabled()
		backgroundOnly = (!policy.AsImageValidatingPolicy().GetSpec().AdmissionEnabled() && backgroundEnabled)
		status = policy.AsImageValidatingPolicy().GetStatus().ConditionStatus.DeepCopy()
		autogenMatchConstraints = c.resolveIvpolAutogenMatchConstraints(policy.AsImageValidatingPolicy())
	case webhook.NamespacedImageValidatingPolicyType:
		key = webhook.BuildRecorderKey(webhook.NamespacedImageValidatingPolicyType, policy.GetName(), policy.GetNamespace())
		matchConstraints = policy.AsNamespacedImageValidatingPolicy().GetMatchConstraints()
		backgroundEnabled = policy.AsNamespacedImageValidatingPolicy().GetSpec().BackgroundEnabled()
		backgroundOnly = (!policy.AsNamespacedImageValidatingPolicy().GetSpec().AdmissionEnabled() && backgroundEnabled)
		status = policy.AsNamespacedImageValidatingPolicy().GetStatus().ConditionStatus.DeepCopy()
		autogenMatchConstraints = c.resolveIvpolAutogenMatchConstraints(policy.AsNamespacedImageValidatingPolicy())
	case webhook.ValidatingPolicyType:
		key = webhook.BuildRecorderKey(webhook.ValidatingPolicyType, policy.GetName(), "")
		matchConstraints = policy.AsValidatingPolicy().GetMatchConstraints()
		backgroundEnabled = policy.AsValidatingPolicy().GetSpec().BackgroundEnabled()
		backgroundOnly = (!policy.AsValidatingPolicy().GetSpec().AdmissionEnabled() && backgroundEnabled)
		vapGenerated = policy.AsValidatingPolicy().GetStatus().Generated
		status = policy.AsValidatingPolicy().GetStatus().ConditionStatus.DeepCopy()
		autogenMatchConstraints = c.resolveVpolAutogenMatchConstraints(policy.AsValidatingPolicy())
	case webhook.NamespacedValidatingPolicyType:
		key = webhook.BuildRecorderKey(webhook.NamespacedValidatingPolicyType, policy.GetName(), policy.GetNamespace())
		matchConstraints = policy.AsNamespacedValidatingPolicy().GetMatchConstraints()
		backgroundEnabled = policy.AsNamespacedValidatingPolicy().GetSpec().BackgroundEnabled()
		backgroundOnly = (!policy.AsNamespacedValidatingPolicy().GetSpec().AdmissionEnabled() && backgroundEnabled)
		status = policy.AsNamespacedValidatingPolicy().GetStatus().ConditionStatus.DeepCopy()
		autogenMatchConstraints = c.resolveVpolAutogenMatchConstraints(policy.AsNamespacedValidatingPolicy())
	}

	if vapGenerated {
		vpol := policy.AsValidatingPolicy()
		vapExplicitlyDisabled := vpol != nil &&
			vpol.Spec.AutogenConfiguration != nil &&
			vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy != nil &&
			vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled != nil &&
			!*vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled
		if admissionpolicy.IsWebhookConfiguredReconciling(status) {
			// Preserve the durable Reconciling marker set by admissionpolicy-generator while
			// it is updating/deleting generated resources (or retrying a failed write).
			ready := false
			status.Ready = &ready
		} else if vapExplicitlyDisabled || len(autogenMatchConstraints) > 0 {
			status.SetReadyByCondition(
				policiesv1beta1.PolicyConditionTypeWebhookConfigured,
				metav1.ConditionFalse,
				"Removing generated ValidatingAdmissionPolicy; waiting for webhook reconciliation.",
			)
		} else {
			vap, binding, err := c.getGeneratedVAPResources(ctx, policy.GetName())
			if err != nil {
				return nil, err
			}
			vapReady, condMsg, typeCheckMsg := admissionpolicy.EvaluateValidatingAdmissionPolicyStatusForGeneration(
				policy.GetUID(),
				policy.GetName(),
				policy.GetGeneration(),
				vap,
				binding,
			)
			if vapReady {
				status.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionTrue, condMsg)
			} else {
				status.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionFalse, condMsg)
			}
			status.Message = typeCheckMsg
		}
	} else if !backgroundOnly {
		if ready, ok := c.polStateRecorder.Ready(key); ready {
			status.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionTrue, "Webhook configured.")
		} else if ok {
			status.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionFalse, "Policy is not configured in the webhook.")
		}
	}

	c.reconcileRBACPermissionsCondition(ctx, status, matchConstraints, autogenMatchConstraints, backgroundEnabled)

	return status, nil
}

func (c controller) getGeneratedVAPResources(
	ctx context.Context,
	policyName string,
) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding, error) {
	vapName := admissionpolicy.GeneratedValidatingAdmissionPolicyName(policyName)
	bindingName := admissionpolicy.GeneratedValidatingAdmissionPolicyBindingName(policyName)

	var vap *admissionregistrationv1.ValidatingAdmissionPolicy
	var err error
	switch {
	case c.vapLister != nil:
		vap, err = c.vapLister.Get(vapName)
	case c.dclient != nil && c.dclient.GetKubeClient() != nil:
		vap, err = c.dclient.GetKubeClient().AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
	}
	if err != nil {
		if !errors.IsNotFound(err) {
			return nil, nil, err
		}
		vap = nil
	}

	var binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	err = nil
	switch {
	case c.vapbindingLister != nil:
		binding, err = c.vapbindingLister.Get(bindingName)
	case c.dclient != nil && c.dclient.GetKubeClient() != nil:
		binding, err = c.dclient.GetKubeClient().AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, bindingName, metav1.GetOptions{})
	}
	if err != nil {
		if !errors.IsNotFound(err) {
			return nil, nil, err
		}
		binding = nil
	}

	return vap, binding, nil
}

func (c controller) resolveGVRs(rules []admissionregistrationv1.NamedRuleWithOperations) []metav1.GroupVersionResource {
	gvrs := []metav1.GroupVersionResource{}
	for _, rule := range rules {
		for _, g := range rule.RuleWithOperations.APIGroups {
			for _, v := range rule.RuleWithOperations.APIVersions {
				for _, r := range rule.RuleWithOperations.Resources {
					gvrs = append(gvrs, metav1.GroupVersionResource{
						Group:    g,
						Version:  v,
						Resource: r,
					})
				}
			}
		}
	}

	return gvrs
}

func (c controller) permissionsCheck(ctx context.Context, gvrs []metav1.GroupVersionResource) []error {
	var errs []error
	for _, gvr := range gvrs {
		for _, verb := range []string{"get", "list", "watch"} {
			result, err := c.authChecker.Check(ctx, gvr.Group, gvr.Version, gvr.Resource, "", "", "", verb)
			if baseerrors.Is(err, auth.ErrNoServiceAccount) {
				continue
			} else if err != nil {
				errs = append(errs, err)
			} else if !result.Allowed {
				errs = append(errs, fmt.Errorf("%s %s: %s", verb, gvr.String(), result.Reason))
			}
		}
	}

	return errs
}
