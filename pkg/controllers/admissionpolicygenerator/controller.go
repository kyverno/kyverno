package admissionpolicygenerator

import (
	"context"
	"strings"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	kyvernoclient "github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	policiesv1beta1informers "github.com/kyverno/kyverno/pkg/client/informers/externalversions/policies.kyverno.io/v1beta1"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/controllers"
	"github.com/kyverno/kyverno/pkg/controllers/webhook"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/logging"
	"github.com/kyverno/kyverno/pkg/toggle"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	datautils "github.com/kyverno/kyverno/pkg/utils/data"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	admissionregistrationv1informers "k8s.io/client-go/informers/admissionregistration/v1"
	admissionregistrationv1alpha1informers "k8s.io/client-go/informers/admissionregistration/v1alpha1"
	admissionregistrationv1beta1informers "k8s.io/client-go/informers/admissionregistration/v1beta1"
	"k8s.io/client-go/kubernetes"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	admissionregistrationv1alpha1listers "k8s.io/client-go/listers/admissionregistration/v1alpha1"
	admissionregistrationv1beta1listers "k8s.io/client-go/listers/admissionregistration/v1beta1"
	"k8s.io/client-go/util/workqueue"
)

const (
	// Workers is the number of workers for this controller
	Workers        = 2
	ControllerName = "admissionpolicy-generator"
	maxRetries     = 10
)

// This controller is responsible for the following:
// - Generating ValidatingAdmissionPolicies and their bindings from Kyverno ValidatingPolicies
// - Generating MutatingAdmissionPolicies and their bindings from Kyverno MutatingPolicies
type controller struct {
	// clients
	client          kubernetes.Interface
	kyvernoClient   kyvernoclient.Interface
	discoveryClient dclient.IDiscovery

	// listers
	vpolLister            policiesv1beta1listers.ValidatingPolicyLister
	nvpolLister           policiesv1beta1listers.NamespacedValidatingPolicyLister
	mpolLister            policiesv1beta1listers.MutatingPolicyLister
	nmpolLister           policiesv1beta1listers.NamespacedMutatingPolicyLister
	celpolexLister        policiesv1beta1listers.PolicyExceptionLister
	vapLister             admissionregistrationv1listers.ValidatingAdmissionPolicyLister
	vapbindingLister      admissionregistrationv1listers.ValidatingAdmissionPolicyBindingLister
	mapV1Lister           admissionregistrationv1listers.MutatingAdmissionPolicyLister
	mapbindingV1Lister    admissionregistrationv1listers.MutatingAdmissionPolicyBindingLister
	mapBetaLister         admissionregistrationv1beta1listers.MutatingAdmissionPolicyLister
	mapbindingBetaLister  admissionregistrationv1beta1listers.MutatingAdmissionPolicyBindingLister
	mapAlphaLister        admissionregistrationv1alpha1listers.MutatingAdmissionPolicyLister
	mapbindingAlphaLister admissionregistrationv1alpha1listers.MutatingAdmissionPolicyBindingLister

	// queue
	queue workqueue.TypedRateLimitingInterface[any]

	eventGen      event.Interface
	checker       checker.AuthChecker
	stateRecorder webhook.StateRecorder

	// polexEnabled and exceptionNamespace mirror the runtime PolicyException gates
	// (--enablePolicyException / --exceptionNamespace) so generated VAP/MAP resources
	// only honor exceptions the runtime admission path would also honor.
	polexEnabled       bool
	exceptionNamespace string
}

func NewController(
	client kubernetes.Interface,
	kyvernoClient kyvernoclient.Interface,
	discoveryClient dclient.IDiscovery,
	vpolInformer policiesv1beta1informers.ValidatingPolicyInformer,
	nvpolInformer policiesv1beta1informers.NamespacedValidatingPolicyInformer,
	mpolInformer policiesv1beta1informers.MutatingPolicyInformer,
	nmpolInformer policiesv1beta1informers.NamespacedMutatingPolicyInformer,
	celpolexInformer policiesv1beta1informers.PolicyExceptionInformer,
	vapInformer admissionregistrationv1informers.ValidatingAdmissionPolicyInformer,
	vapbindingInformer admissionregistrationv1informers.ValidatingAdmissionPolicyBindingInformer,
	mapV1Informer admissionregistrationv1informers.MutatingAdmissionPolicyInformer,
	mapbindingV1Informer admissionregistrationv1informers.MutatingAdmissionPolicyBindingInformer,
	mapBetaInformer admissionregistrationv1beta1informers.MutatingAdmissionPolicyInformer,
	mapbindingBetaInformer admissionregistrationv1beta1informers.MutatingAdmissionPolicyBindingInformer,
	mapAlphaInformer admissionregistrationv1alpha1informers.MutatingAdmissionPolicyInformer,
	mapbindingAlphaInformer admissionregistrationv1alpha1informers.MutatingAdmissionPolicyBindingInformer,
	eventGen event.Interface,
	checker checker.AuthChecker,
	stateRecorder webhook.StateRecorder,
	polexEnabled bool,
	exceptionNamespace string,
) controllers.Controller {
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[any](),
		workqueue.TypedRateLimitingQueueConfig[any]{Name: ControllerName},
	)
	c := &controller{
		client:          client,
		kyvernoClient:   kyvernoClient,
		discoveryClient: discoveryClient,
		vpolLister:      vpolInformer.Lister(),
		nvpolLister:     nvpolInformer.Lister(),
		mpolLister:      mpolInformer.Lister(),
		nmpolLister:     nmpolInformer.Lister(),
		celpolexLister:  celpolexInformer.Lister(),
		queue:           queue,
		eventGen:        eventGen,
		checker:         checker,
		stateRecorder:   stateRecorder,

		polexEnabled:       polexEnabled,
		exceptionNamespace: exceptionNamespace,
	}

	// Set up an event handler for when validating policies change
	if _, err := controllerutils.AddEventHandlersT(vpolInformer.Informer(), c.addVP, c.updateVP, c.deleteVP); err != nil {
		logger.Error(err, "failed to register event handlers")
	}

	// Set up an event handler for when mutating policies change
	if _, err := controllerutils.AddEventHandlersT(mpolInformer.Informer(), c.addMP, c.updateMP, c.deleteMP); err != nil {
		logger.Error(err, "failed to register event handlers")
	}

	// Set up an event handler for when namespaced mutating policies change
	if _, err := controllerutils.AddEventHandlersT(nmpolInformer.Informer(), c.addMP, c.updateMP, c.deleteMP); err != nil {
		logger.Error(err, "failed to register event handlers")
	}

	// Set up an event handler for when cel policy exceptions change
	if _, err := controllerutils.AddEventHandlersT(celpolexInformer.Informer(), c.addCELException, c.updateCELException, c.deleteCELException); err != nil {
		logger.Error(err, "failed to register event handlers")
	}

	// Set up an event handler for when ValidatingAdmissionPolicies change
	if vapInformer != nil {
		c.vapLister = vapInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(vapInformer.Informer(), c.addVAP, c.updateVAP, c.deleteVAP); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}

	// Set up an event handler for when ValidatingAdmissionPolicyBindings change
	if vapbindingInformer != nil {
		c.vapbindingLister = vapbindingInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(vapbindingInformer.Informer(), c.addVAPbinding, c.updateVAPbinding, c.deleteVAPbinding); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}

	if mapV1Informer != nil {
		c.mapV1Lister = mapV1Informer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapV1Informer.Informer(), c.addMAPV1, c.updateMAPV1, c.deleteMAPV1); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}

	if mapbindingV1Informer != nil {
		c.mapbindingV1Lister = mapbindingV1Informer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapbindingV1Informer.Informer(), c.addMAPbindingV1, c.updateMAPbindingV1, c.deleteMAPbindingV1); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}

	// Set up an event handler for when MutatingAdmissionPolicies change (v1beta1)
	if mapBetaInformer != nil {
		c.mapBetaLister = mapBetaInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapBetaInformer.Informer(), c.addMAPBeta, c.updateMAPBeta, c.deleteMAPBeta); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}

	// Set up an event handler for when MutatingAdmissionPolicyBindings change (v1beta1)
	if mapbindingBetaInformer != nil {
		c.mapbindingBetaLister = mapbindingBetaInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapbindingBetaInformer.Informer(), c.addMAPbindingBeta, c.updateMAPbindingBeta, c.deleteMAPbindingBeta); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}

	// Set up an event handler for when MutatingAdmissionPolicies change (v1alpha1)
	if mapAlphaInformer != nil {
		c.mapAlphaLister = mapAlphaInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapAlphaInformer.Informer(), c.addMAPAlpha, c.updateMAPAlpha, c.deleteMAPAlpha); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}

	// Set up an event handler for when MutatingAdmissionPolicyBindings change (v1alpha1)
	if mapbindingAlphaInformer != nil {
		c.mapbindingAlphaLister = mapbindingAlphaInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapbindingAlphaInformer.Informer(), c.addMAPbindingAlpha, c.updateMAPbindingAlpha, c.deleteMAPbindingAlpha); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}

	return c
}

func (c *controller) Run(ctx context.Context, workers int) {
	controllerutils.Run(ctx, logger, ControllerName, time.Second, c.queue, workers, maxRetries, c.reconcile)
}

func (c *controller) reconcile(ctx context.Context, logger logr.Logger, key, namespace, name string) error {
	var policy engineapi.GenericPolicy

	polType := strings.Split(key, "/")[0]
	if polType == "ValidatingPolicy" {
		vpol, err := c.getValidatingPolicy(name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			logger.Error(err, "unable to get the policy from policy informer")
			return err
		}
		generateValidatingAdmissionPolicy := toggle.FromContext(ctx).GenerateValidatingAdmissionPolicy()
		if !generateValidatingAdmissionPolicy {
			if !vpol.Spec.GenerateValidatingAdmissionPolicyEnabled() {
				if c.vapLister == nil || c.vapbindingLister == nil {
					return nil
				}
			} else {
				logger.Info("generating ValidatingAdmissionPolicy explicitly enabled in policy", "policy", vpol.GetName())
			}
		}
		policy = engineapi.NewValidatingPolicy(vpol)
		err = c.handleVAPGeneration(ctx, policy)
		if err != nil {
			return err
		}
	} else if polType == "MutatingPolicy" {
		mpol, err := c.getMutatingPolicy(name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			logger.Error(err, "unable to get the policy from policy informer")
			return err
		}
		generateMutatingAdmissionPolicy := toggle.FromContext(ctx).GenerateMutatingAdmissionPolicy()
		if !generateMutatingAdmissionPolicy {
			if !mpol.Spec.GenerateMutatingAdmissionPolicyEnabled() {
				return nil
			}
			logger.Info("generating MutatingAdmissionPolicy explicitly enabled in policy", "policy", mpol.GetName())
		}
		err = c.handleMAPGeneration(ctx, mpol)
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *controller) updatePolicyStatus(ctx context.Context, policy engineapi.GenericPolicy, generated bool, msg string) error {
	if vpol := policy.AsValidatingPolicy(); vpol != nil {
		return c.updateValidatingPolicyStatus(ctx, vpol, generated, msg, false, "")
	} else if mpol := policy.AsMutatingPolicy(); mpol != nil {
		latest := mpol.DeepCopy()
		wasGenerated := latest.Status.Generated
		latest.Status.Generated = generated
		latest.Status.GetConditionStatus().Message = msg
		if c.stateRecorder != nil && (generated || wasGenerated) {
			c.stateRecorder.Unrecord(webhook.BuildRecorderKey(webhook.MutatingPolicyType, mpol.GetName(), ""))
		}

		new, err := c.kyvernoClient.PoliciesV1beta1().MutatingPolicies().UpdateStatus(ctx, latest, metav1.UpdateOptions{})
		if err != nil {
			logging.Error(err, "failed to update mutating policy status", "name", mpol.GetName(), "status", latest.Status)
			return err
		}

		logging.V(3).Info("updated mutating policy status", "name", mpol.GetName(), "status", new.Status)
	}
	return nil
}

func (c *controller) updateValidatingPolicyStatus(
	ctx context.Context,
	vpol *policiesv1beta1.ValidatingPolicy,
	generated bool,
	msg string,
	vapReady bool,
	vapConditionMsg string,
) error {
	_, err := c.updateValidatingPolicyStatusWithResult(ctx, vpol, generated, msg, vapReady, vapConditionMsg, false)
	return err
}

func (c *controller) updateValidatingPolicyStatusWithResult(
	ctx context.Context,
	vpol *policiesv1beta1.ValidatingPolicy,
	generated bool,
	msg string,
	vapReady bool,
	vapConditionMsg string,
	reconciling bool,
) (*policiesv1beta1.ValidatingPolicy, error) {
	latest := vpol.DeepCopy()
	wasGenerated := latest.Status.Generated
	wasReconciling := admissionpolicy.IsWebhookConfiguredReconciling(&latest.Status.ConditionStatus)
	latest.Status.Generated = generated
	latest.Status.GetConditionStatus().Message = msg

	// When handing enforcement off to a generated VAP that has not yet been observed by
	// the API server (or back to Kyverno's webhook when deleting a generated VAP), clear
	// readiness in the same status write so clients never observe generated=true with a
	// stale ready=true from Kyverno's own webhook.
	if generated && !vapReady {
		if vapConditionMsg == "" {
			vapConditionMsg = "Generated ValidatingAdmissionPolicy \"vpol-" + vpol.GetName() + "\" is not yet ready."
		}
		if reconciling {
			admissionpolicy.SetWebhookConfiguredReconciling(&latest.Status.ConditionStatus, vapConditionMsg)
		} else {
			latest.Status.ConditionStatus.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionFalse, vapConditionMsg)
			ready := false
			latest.Status.ConditionStatus.Ready = &ready
		}
	} else if generated && vapReady && wasReconciling {
		// Clear a lingering Reconciling marker from a previous interrupted reconcile so
		// policystatus can re-evaluate both VAP readiness and RBAC permissions cleanly.
		latest.Status.ConditionStatus.SetReadyByCondition(
			policiesv1beta1.PolicyConditionTypeWebhookConfigured,
			metav1.ConditionFalse,
			"Generated ValidatingAdmissionPolicy resources reconciled; awaiting status verification.",
		)
		ready := false
		latest.Status.ConditionStatus.Ready = &ready
	} else if wasGenerated && !generated && vpol.Spec.AdmissionEnabled() {
		latest.Status.ConditionStatus.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionFalse, "Policy is not configured in the webhook.")
		ready := false
		latest.Status.ConditionStatus.Ready = &ready
	}

	// Invalidate any cached webhook readiness entry whenever enforcement is delegated to a
	// generated VAP or handed back to Kyverno's webhook, so policystatus cannot flip
	// WebhookConfigured=True from a stale recorder entry before the webhook controller has
	// stored the restored ValidatingWebhookConfiguration.
	if c.stateRecorder != nil && (generated || wasGenerated) {
		c.stateRecorder.Unrecord(webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.GetName(), ""))
	}

	if datautils.DeepEqual(vpol.Status, latest.Status) {
		return latest, nil
	}

	newPol, err := c.kyvernoClient.PoliciesV1beta1().ValidatingPolicies().UpdateStatus(ctx, latest, metav1.UpdateOptions{})
	if err != nil {
		logging.Error(err, "failed to update validating policy status", "name", vpol.GetName(), "status", latest.Status)
		return nil, err
	}

	logging.V(3).Info("updated validating policy status", "name", vpol.GetName(), "status", newPol.Status)
	return newPol, nil
}
