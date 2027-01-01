package background

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	"github.com/kyverno/kyverno/pkg/breaker"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	celpolicies "github.com/kyverno/kyverno/pkg/cel/policies"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	policiesv1beta1informers "github.com/kyverno/kyverno/pkg/client/informers/externalversions/policies.kyverno.io/v1beta1"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/controllers"
	"github.com/kyverno/kyverno/pkg/controllers/report/resource"
	"github.com/kyverno/kyverno/pkg/controllers/report/utils"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	gctxstore "github.com/kyverno/kyverno/pkg/globalcontext/store"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	datautils "github.com/kyverno/kyverno/pkg/utils/data"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apimachineryvalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/admission/plugin/policy/mutating/patch"
	admissionregistrationv1informers "k8s.io/client-go/informers/admissionregistration/v1"
	admissionregistrationv1alpha1informers "k8s.io/client-go/informers/admissionregistration/v1alpha1"
	admissionregistrationv1beta1informers "k8s.io/client-go/informers/admissionregistration/v1beta1"
	corev1informers "k8s.io/client-go/informers/core/v1"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	admissionregistrationv1alpha1listers "k8s.io/client-go/listers/admissionregistration/v1alpha1"
	admissionregistrationv1beta1listers "k8s.io/client-go/listers/admissionregistration/v1beta1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	metadatainformers "k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

const (
	// Workers is the number of workers for this controller
	Workers                         = 2
	ControllerName                  = "background-scan-controller"
	maxRetries                      = 10
	annotationLastScanTime          = "audit.kyverno.io/last-scan-time"
	annotationPolicyVersions        = "audit.kyverno.io/policy-versions"
	policyVersionsOverflowKey       = "_overflow"
	sharedPolicyLabelHashPrefix     = "kyv-sha256-"
	sharedPolicyLabelDigestHexBytes = 16
	enqueueDelay                    = 30 * time.Second
)

type controller struct {
	// clients
	client        dclient.Interface
	kyvernoClient versioned.Interface

	// listers
	vpolLister            policiesv1beta1listers.ValidatingPolicyLister
	nvpolLister           policiesv1beta1listers.NamespacedValidatingPolicyLister
	mpolLister            policiesv1beta1listers.MutatingPolicyLister
	nmpolLister           policiesv1beta1listers.NamespacedMutatingPolicyLister
	ivpolLister           policiesv1beta1listers.ImageValidatingPolicyLister
	nivpolLister          policiesv1beta1listers.NamespacedImageValidatingPolicyLister
	celpolexListener      celengine.PolicyExceptionLister
	vapLister             admissionregistrationv1listers.ValidatingAdmissionPolicyLister
	vapBindingLister      admissionregistrationv1listers.ValidatingAdmissionPolicyBindingLister
	mapV1Lister           admissionregistrationv1listers.MutatingAdmissionPolicyLister
	mapV1BindingLister    admissionregistrationv1listers.MutatingAdmissionPolicyBindingLister
	mapLister             admissionregistrationv1beta1listers.MutatingAdmissionPolicyLister
	mapAlphaLister        admissionregistrationv1alpha1listers.MutatingAdmissionPolicyLister
	mapBindingLister      admissionregistrationv1beta1listers.MutatingAdmissionPolicyBindingLister
	mapAlphaBindingLister admissionregistrationv1alpha1listers.MutatingAdmissionPolicyBindingLister
	bgscanrLister         cache.GenericLister
	cbgscanrLister        cache.GenericLister
	nsLister              corev1listers.NamespaceLister
	secretLister          corev1listers.SecretLister

	// queue
	queue workqueue.TypedRateLimitingInterface[string]

	// cache
	metadataCache resource.MetadataCache
	forceDelay    time.Duration

	// config
	config             config.Configuration
	eventGen           event.Interface
	policyReports      bool
	gctxStore          gctxstore.Store
	exceptionNamespace string

	mapper        meta.RESTMapper
	typeConverter patch.TypeConverterManager

	providerCache utils.ProviderCache
	scanner       utils.Scanner
}

type resultPolicyIdentity struct {
	identity  string
	label     string
	namespace string
}

type actualPolicyState struct {
	identities map[string]string
	overflow   string
	labels     map[string]string
	known      bool
}

type fittedPolicyVersions struct {
	identities map[string]string
	overflow   string
	encoded    string
	ok         bool
}

func NewController(
	client dclient.Interface,
	kyvernoClient versioned.Interface,
	metadataFactory metadatainformers.SharedInformerFactory,
	vpolInformer policiesv1beta1informers.ValidatingPolicyInformer,
	nvpolInformer policiesv1beta1informers.NamespacedValidatingPolicyInformer,
	mpolInformer policiesv1beta1informers.MutatingPolicyInformer,
	nmpolInformer policiesv1beta1informers.NamespacedMutatingPolicyInformer,
	ivpolInformer policiesv1beta1informers.ImageValidatingPolicyInformer,
	nivpolInformer policiesv1beta1informers.NamespacedImageValidatingPolicyInformer,
	celpolexlInformer policiesv1beta1informers.PolicyExceptionInformer,
	vapInformer admissionregistrationv1informers.ValidatingAdmissionPolicyInformer,
	vapBindingInformer admissionregistrationv1informers.ValidatingAdmissionPolicyBindingInformer,
	mapV1Informer admissionregistrationv1informers.MutatingAdmissionPolicyInformer,
	mapV1BindingInformer admissionregistrationv1informers.MutatingAdmissionPolicyBindingInformer,
	mapInformer admissionregistrationv1beta1informers.MutatingAdmissionPolicyInformer,
	mapAlphaInformer admissionregistrationv1alpha1informers.MutatingAdmissionPolicyInformer,
	mapBindingInformer admissionregistrationv1beta1informers.MutatingAdmissionPolicyBindingInformer,
	mapAlphaBindingInformer admissionregistrationv1alpha1informers.MutatingAdmissionPolicyBindingInformer,
	nsInformer corev1informers.NamespaceInformer,
	metadataCache resource.MetadataCache,
	forceDelay time.Duration,
	config config.Configuration,
	eventGen event.Interface,
	policyReports bool,
	exceptionNamespace string,
	gctxStore gctxstore.Store,
	mapper meta.RESTMapper,
	typeConverter patch.TypeConverterManager,
	secretLister corev1listers.SecretLister,
) controllers.Controller {
	ephrInformer := metadataFactory.ForResource(reportsv1.SchemeGroupVersion.WithResource("ephemeralreports"))
	cephrInformer := metadataFactory.ForResource(reportsv1.SchemeGroupVersion.WithResource("clusterephemeralreports"))
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: ControllerName},
	)
	providerCache := utils.NewProviderCache()
	c := controller{
		client:             client,
		kyvernoClient:      kyvernoClient,
		bgscanrLister:      ephrInformer.Lister(),
		cbgscanrLister:     cephrInformer.Lister(),
		nsLister:           nsInformer.Lister(),
		queue:              queue,
		metadataCache:      metadataCache,
		forceDelay:         forceDelay,
		config:             config,
		eventGen:           eventGen,
		policyReports:      policyReports,
		exceptionNamespace: exceptionNamespace,
		gctxStore:          gctxStore,
		mapper:             mapper,
		secretLister:       secretLister,
		typeConverter:      typeConverter,
		providerCache:      providerCache,
		scanner: utils.NewScannerWithCache(
			logger,
			config,
			client,
			gctxStore,
			mapper,
			secretLister,
			typeConverter,
			celengine.ExceptionScope(exceptionNamespace),
			providerCache,
		),
	}
	if vpolInformer != nil {
		c.vpolLister = vpolInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(vpolInformer.Informer(), c.addVP, c.updateVP, c.deleteVP); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if nvpolInformer != nil {
		c.nvpolLister = nvpolInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(nvpolInformer.Informer(), c.addVP, c.updateVP, c.deleteVP); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mpolInformer != nil {
		c.mpolLister = mpolInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mpolInformer.Informer(), c.addMP, c.updateMP, c.deleteMP); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if nmpolInformer != nil {
		c.nmpolLister = nmpolInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(nmpolInformer.Informer(), c.addMP, c.updateMP, c.deleteMP); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if ivpolInformer != nil {
		c.ivpolLister = ivpolInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(ivpolInformer.Informer(), c.addIVP, c.updateIVP, c.deleteIVP); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if nivpolInformer != nil {
		c.nivpolLister = nivpolInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(nivpolInformer.Informer(), c.addIVP, c.updateIVP, c.deleteIVP); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if celpolexlInformer != nil {
		c.celpolexListener = celengine.NewPolicyExceptionLister(celpolexlInformer.Lister(), c.exceptionNamespace)
		if _, err := controllerutils.AddEventHandlersT(celpolexlInformer.Informer(), c.addCELException, c.updateCELException, c.deleteCELPolicy); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if vapInformer != nil {
		c.vapLister = vapInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(vapInformer.Informer(), c.addVAP, c.updateVAP, c.deleteVAP); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if vapBindingInformer != nil {
		c.vapBindingLister = vapBindingInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(vapBindingInformer.Informer(), c.addVAPBinding, c.updateVAPBinding, c.deleteVAPBinding); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mapV1Informer != nil {
		c.mapV1Lister = mapV1Informer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapV1Informer.Informer(), c.addMAPV1, c.updateMAPV1, c.deleteMAPV1); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mapV1BindingInformer != nil {
		c.mapV1BindingLister = mapV1BindingInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapV1BindingInformer.Informer(), c.addMAPV1Binding, c.updateMAPV1Binding, c.deleteMAPV1Binding); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mapInformer != nil {
		c.mapLister = mapInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapInformer.Informer(), c.addMAP, c.updateMAP, c.deleteMAP); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mapAlphaInformer != nil {
		c.mapAlphaLister = mapAlphaInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapAlphaInformer.Informer(), c.addMAPAlpha, c.updateMAPAlpha, c.deleteMAPAlpha); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mapBindingInformer != nil {
		c.mapBindingLister = mapBindingInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapBindingInformer.Informer(), c.addMAPBinding, c.updateMAPBinding, c.deleteMAPBinding); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mapAlphaBindingInformer != nil {
		c.mapAlphaBindingLister = mapAlphaBindingInformer.Lister()
		if _, err := controllerutils.AddEventHandlersT(mapAlphaBindingInformer.Informer(), c.addMAPAlphaBinding, c.updateMAPAlphaBinding, c.deleteMAPAlphaBinding); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	c.metadataCache.AddEventHandler(c.handleResourceEvent)
	return &c
}

func (c *controller) handleResourceEvent(eventType resource.EventType, uid types.UID, _ schema.GroupVersionKind, res resource.Resource) {
	key := string(uid)
	if res.Namespace != "" {
		key = res.Namespace + "/" + key
	}
	switch eventType {
	case resource.Deleted:
		// nothing to do
	case resource.Added:
		// Scan right away. A delayed add would stay pending after the scan: reconcile re-arms
		// the key with forceDelay, but the queue keeps the earlier deadline, so the resource
		// would be scanned a second time enqueueDelay later.
		c.queue.Add(key)
	default:
		// Modified and Replayed: a replay after a watcher restart coalesces with a pending
		// delayed visit instead of adding a second, immediate scan.
		c.queue.AddAfter(key, enqueueDelay)
	}
}

func (c *controller) Run(ctx context.Context, workers int) {
	logger.V(2).Info("background scan", "interval", c.forceDelay.Abs().String())
	controllerutils.Run(ctx, logger, ControllerName, time.Second, c.queue, workers, maxRetries, c.reconcile)
}

func (c *controller) deleteCELPolicy(obj *policiesv1beta1.PolicyException) {
	c.enqueueResources()
}

func (c *controller) addCELException(obj *policiesv1beta1.PolicyException) {
	c.enqueueResources()
}

func (c *controller) updateCELException(old, obj *policiesv1beta1.PolicyException) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) addVP(obj policiesv1beta1.ValidatingPolicyLike) {
	c.enqueueResources()
}

func (c *controller) updateVP(old, obj policiesv1beta1.ValidatingPolicyLike) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteVP(obj policiesv1beta1.ValidatingPolicyLike) {
	if c.providerCache != nil {
		c.providerCache.Evict(obj.GetKind(), obj.GetNamespace(), obj.GetName())
	}
	c.enqueueResources()
}

func (c *controller) addMP(obj policiesv1beta1.MutatingPolicyLike) {
	c.enqueueResources()
}

func (c *controller) updateMP(old, obj policiesv1beta1.MutatingPolicyLike) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteMP(obj policiesv1beta1.MutatingPolicyLike) {
	if c.providerCache != nil {
		c.providerCache.Evict(obj.GetKind(), obj.GetNamespace(), obj.GetName())
	}
	c.enqueueResources()
}

func (c *controller) addIVP(obj policiesv1beta1.ImageValidatingPolicyLike) {
	c.enqueueResources()
}

func (c *controller) updateIVP(old, obj policiesv1beta1.ImageValidatingPolicyLike) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteIVP(obj policiesv1beta1.ImageValidatingPolicyLike) {
	if c.providerCache != nil {
		c.providerCache.Evict(obj.GetKind(), obj.GetNamespace(), obj.GetName())
	}
	c.enqueueResources()
}

func (c *controller) addVAP(obj *admissionregistrationv1.ValidatingAdmissionPolicy) {
	c.enqueueResources()
}

func (c *controller) updateVAP(old, obj *admissionregistrationv1.ValidatingAdmissionPolicy) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteVAP(obj *admissionregistrationv1.ValidatingAdmissionPolicy) {
	c.enqueueResources()
}

func (c *controller) addVAPBinding(obj *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	c.enqueueResources()
}

func (c *controller) updateVAPBinding(old, obj *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteVAPBinding(obj *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	c.enqueueResources()
}

func (c *controller) addMAP(obj *admissionregistrationv1beta1.MutatingAdmissionPolicy) {
	c.enqueueResources()
}

func (c *controller) addMAPV1(obj *admissionregistrationv1.MutatingAdmissionPolicy) {
	c.enqueueResources()
}

func (c *controller) updateMAPV1(old, obj *admissionregistrationv1.MutatingAdmissionPolicy) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteMAPV1(obj *admissionregistrationv1.MutatingAdmissionPolicy) {
	c.enqueueResources()
}

func (c *controller) updateMAP(old, obj *admissionregistrationv1beta1.MutatingAdmissionPolicy) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteMAP(obj *admissionregistrationv1beta1.MutatingAdmissionPolicy) {
	c.enqueueResources()
}

func (c *controller) addMAPAlpha(obj *admissionregistrationv1alpha1.MutatingAdmissionPolicy) {
	c.enqueueResources()
}

func (c *controller) updateMAPAlpha(old, obj *admissionregistrationv1alpha1.MutatingAdmissionPolicy) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteMAPAlpha(obj *admissionregistrationv1alpha1.MutatingAdmissionPolicy) {
	c.enqueueResources()
}

func (c *controller) addMAPBinding(obj *admissionregistrationv1beta1.MutatingAdmissionPolicyBinding) {
	c.enqueueResources()
}

func (c *controller) addMAPV1Binding(obj *admissionregistrationv1.MutatingAdmissionPolicyBinding) {
	c.enqueueResources()
}

func (c *controller) updateMAPV1Binding(old, obj *admissionregistrationv1.MutatingAdmissionPolicyBinding) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteMAPV1Binding(obj *admissionregistrationv1.MutatingAdmissionPolicyBinding) {
	c.enqueueResources()
}

func (c *controller) updateMAPBinding(old, obj *admissionregistrationv1beta1.MutatingAdmissionPolicyBinding) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteMAPBinding(obj *admissionregistrationv1beta1.MutatingAdmissionPolicyBinding) {
	c.enqueueResources()
}

func (c *controller) addMAPAlphaBinding(obj *admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding) {
	c.enqueueResources()
}

func (c *controller) updateMAPAlphaBinding(old, obj *admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding) {
	if old.GetResourceVersion() != obj.GetResourceVersion() {
		c.enqueueResources()
	}
}

func (c *controller) deleteMAPAlphaBinding(obj *admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding) {
	c.enqueueResources()
}

func (c *controller) enqueueResources() {
	for _, key := range c.metadataCache.GetAllResourceKeys() {
		c.queue.Add(key)
	}
}

func (c *controller) getReport(ctx context.Context, namespace, name string) (reportsv1.ReportInterface, error) {
	if namespace == "" {
		return c.kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(ctx, name, metav1.GetOptions{})
	} else {
		return c.kyvernoClient.ReportsV1().EphemeralReports(namespace).Get(ctx, name, metav1.GetOptions{})
	}
}

func (c *controller) getMeta(namespace, name string) (metav1.Object, error) {
	if namespace == "" {
		obj, err := c.cbgscanrLister.Get(name)
		if err != nil {
			return nil, err
		}
		return obj.(metav1.Object), err
	} else {
		obj, err := c.bgscanrLister.ByNamespace(namespace).Get(name)
		if err != nil {
			return nil, err
		}
		return obj.(metav1.Object), err
	}
}

func (c *controller) needsReconcile(
	namespace string,
	name string,
	hash string,
	vapBindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	mapBindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	policies ...engineapi.GenericPolicy,
) (string, bool, bool, error) {
	// if the reportMetadata does not exist, we need a full reconcile
	reportMetadata, err := c.getMeta(namespace, name)
	if err != nil {
		if apierrors.IsNotFound(err) { // return the resource hash as it is
			return hash, true, true, nil
		}
		return "", false, false, err
	}
	// if the resource changed, we need a full reconcile
	if !reportutils.CompareHash(reportMetadata, hash) {
		return reportutils.GetResourceHash(reportMetadata), true, true, nil
	}
	// if the last scan time is older than recomputation interval, we need a full reconcile
	reportAnnotations := reportMetadata.GetAnnotations()
	if reportAnnotations == nil || reportAnnotations[annotationLastScanTime] == "" {
		return reportutils.GetResourceHash(reportMetadata), true, true, nil
	} else {
		annTime, err := time.Parse(time.RFC3339, reportAnnotations[annotationLastScanTime])
		if err != nil {
			logger.Error(err, "failed to parse last scan time annotation", "namespace", namespace, "name", name, "hash", hash)
			return reportutils.GetResourceHash(reportMetadata), true, true, nil
		}
		if time.Now().After(annTime.Add(c.forceDelay)) {
			return reportutils.GetResourceHash(reportMetadata), true, true, nil
		}
	}
	// if a policy or an exception changed, we need a partial reconcile
	ambiguousIdentities := ambiguousPolicyIdentities(policies...)
	fitted := fitPolicyVersionsAnnotation(reportAnnotations, ambiguousIdentities)
	expectedIdentities, expectedLabels, _ := buildFittedExpectedPolicyState(fitted.identities, vapBindings, mapBindings, policies...)
	actualState := readActualPolicyState(reportMetadata)
	if !datautils.DeepEqual(expectedLabels, actualState.labels) {
		return reportutils.GetResourceHash(reportMetadata), true, false, nil
	}
	if fitted.ok {
		if !actualState.known || actualState.overflow != fitted.overflow || !datautils.DeepEqual(fitted.identities, actualState.identities) {
			return reportutils.GetResourceHash(reportMetadata), true, false, nil
		}
	} else if _, hasRawAnnotation := reportAnnotations[annotationPolicyVersions]; hasRawAnnotation {
		return reportutils.GetResourceHash(reportMetadata), true, false, nil
	}
	if report, ok := reportMetadata.(reportsv1.ReportInterface); ok {
		for _, res := range report.GetResults() {
			if isStaleResult(namespace, res, expectedIdentities, actualState.labels) {
				return reportutils.GetResourceHash(reportMetadata), true, false, nil
			}
		}
	}
	// no need to reconcile
	return "", false, false, nil
}

func (c *controller) reconcileReport(
	ctx context.Context,
	namespace string,
	name string,
	full bool,
	uid types.UID,
	gvk schema.GroupVersionKind,
	gvr schema.GroupVersionResource,
	resource resource.Resource,
	celexceptions []*policiesv1beta1.PolicyException,
	vapBindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	mapBindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	policies ...engineapi.GenericPolicy,
) error {
	// namespace labels to be used by the scanner
	var ns *corev1.Namespace
	if namespace != "" {
		namespace, err := c.nsLister.Get(namespace)
		if err != nil {
			return err
		}
		ns = namespace
	}
	// load target resource
	target, err := c.client.GetResource(ctx, gvk.GroupVersion().String(), gvk.Kind, resource.Namespace, resource.Name)
	if err != nil {
		return err
	}
	// load observed report
	observed, err := c.getReport(ctx, namespace, name)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		observed = reportutils.NewBackgroundScanReport(namespace, name, gvk, resource.Name, uid)
	}
	// build desired report
	ambiguousIdentities := ambiguousPolicyIdentities(policies...)
	desiredAnnotations := maps.Clone(observed.GetAnnotations())
	if desiredAnnotations == nil {
		desiredAnnotations = map[string]string{}
	}
	stampScanTime := full || !controllerutils.HasAnnotation(observed, annotationLastScanTime) || desiredAnnotations[annotationLastScanTime] == ""
	if stampScanTime {
		desiredAnnotations[annotationLastScanTime] = time.Now().Format(time.RFC3339)
	}
	fitted := fitPolicyVersionsAnnotation(desiredAnnotations, ambiguousIdentities)
	expectedIdentities, expectedLabels, collisionDigests := buildFittedExpectedPolicyState(fitted.identities, vapBindings, mapBindings, policies...)
	actualState := readActualPolicyState(observed)
	// The shared policy label may have been written last by a deleted policy, so it is not
	// evidence for the surviving policy's version; rescan that policy and replace its result.
	untrustedLabels := map[string]bool{}
	for _, result := range observed.GetResults() {
		id, ok := policyIdentityFromResult(result)
		if !ok {
			continue
		}
		if _, inExpected := expectedIdentities[id.identity]; !inExpected {
			untrustedLabels[id.label] = true
		}
	}
	rescanIdentities := make(map[string]struct{}, len(ambiguousIdentities))
	for _, policy := range policies {
		id := policyIdentityKey(policy)
		label := reportutils.PolicyLabel(policy)
		if untrustedLabels[label] {
			rescanIdentities[id] = struct{}{}
			continue
		}
		if actualState.known {
			if _, recorded := actualState.identities[id]; recorded {
				if _, isAmbiguous := ambiguousIdentities[id]; isAmbiguous {
					rescanIdentities[id] = struct{}{}
				}
				continue
			}
		}
		if isSharedPolicyLabelDigest(actualState.labels[label]) {
			if collisionDigests[label] == "" || actualState.labels[label] != collisionDigests[label] {
				rescanIdentities[id] = struct{}{}
			}
			continue
		}
		if _, isAmbiguous := ambiguousIdentities[id]; isAmbiguous {
			rescanIdentities[id] = struct{}{}
		}
	}
	// Consult a valid annotation entry before the rescan set or labels: policies are appended
	// cluster-first and SetPolicyLabel is last-write-wins, so when a colliding namespaced
	// policy is deleted the surviving cluster policy's label still holds the namespaced RV.
	actualVersion := func(identity, label string) (string, bool) {
		if actualState.known {
			if v, ok := actualState.identities[identity]; ok {
				return v, true
			}
		}
		if _, mustRescan := rescanIdentities[identity]; mustRescan {
			return "", false
		}
		if isSharedPolicyLabelDigest(actualState.labels[label]) && collisionDigests[label] != "" && actualState.labels[label] == collisionDigests[label] {
			v, ok := expectedIdentities[identity]
			return v, ok
		}
		v, ok := actualState.labels[label]
		return v, ok
	}
	var ruleResults []openreportsv1alpha1.ReportResult
	if !full {
		for _, result := range observed.GetResults() {
			// Keep every non-stale result except mapped results of policies in rescanIdentities
			// whose recorded version is missing or differs from the expected version (rescanned below).
			// No controller writes polex.kyverno.io labels and classic Kyverno results are not regenerated
			// by the background scan, so exception metadata does not drop a result.
			if isStaleResult(namespace, result, expectedIdentities, actualState.labels) {
				continue
			}
			if id, ok := policyIdentityFromResult(result); ok {
				if _, mustRescan := rescanIdentities[id.identity]; mustRescan {
					actualRV, hasActualRV := actualVersion(id.identity, id.label)
					if !hasActualRV || actualRV != expectedIdentities[id.identity] {
						continue
					}
				}
			}
			ruleResults = append(ruleResults, result)
		}
	}
	// calculate necessary results
	for _, policy := range policies {
		if vpol := policy.AsValidatingPolicy(); vpol != nil && vpol.Status.Generated {
			continue
		}
		if mpol := policy.AsMutatingPolicy(); mpol != nil && mpol.Status.Generated {
			continue
		}

		reevaluate := false
		if policy.AsValidatingAdmissionPolicy() != nil {
			for _, binding := range vapBindings {
				bindingKey := reportutils.ValidatingAdmissionPolicyBindingLabel(binding)
				if actualRV, ok := actualVersion(bindingKey, bindingKey); !ok || actualRV != binding.GetResourceVersion() {
					reevaluate = true
					break
				}
			}
		} else if policy.AsMutatingAdmissionPolicy() != nil {
			for _, binding := range mapBindings {
				bindingKey := reportutils.MutatingAdmissionPolicyBindingLabel(&binding)
				if actualRV, ok := actualVersion(bindingKey, bindingKey); !ok || actualRV != binding.GetResourceVersion() {
					reevaluate = true
					break
				}
			}
		}
		actualRV, hasPolicyRV := actualVersion(policyIdentityKey(policy), reportutils.PolicyLabel(policy))
		if full || reevaluate || !hasPolicyRV || actualRV != policy.GetResourceVersion() {
			scanner := c.scanner
			if scanner == nil {
				scanner = utils.NewScanner(logger, c.config, c.client, c.gctxStore, c.mapper, c.secretLister, c.typeConverter, celengine.ExceptionScope(c.exceptionNamespace))
			}
			for _, result := range scanner.ScanResource(ctx, *target, gvr, "", ns, vapBindings, mapBindings, celexceptions, policy) {
				if result.Error != nil {
					return result.Error
				} else if result.EngineResponse != nil {
					ruleResults = append(ruleResults, reportutils.EngineResponseToReportResults(*result.EngineResponse)...)
					utils.GenerateEvents(logger, c.eventGen, c.config, *result.EngineResponse)
				}
			}
		}
	}
	desired := reportutils.DeepCopy(observed)
	for key := range desired.GetLabels() {
		if reportutils.IsPolicyLabel(key) {
			delete(desired.GetLabels(), key)
		}
	}
	for key, value := range expectedLabels {
		controllerutils.SetLabel(desired, key, value)
	}
	reportutils.SetResourceVersionLabels(desired, target)
	reportutils.SetResults(desired, ruleResults...)
	if stampScanTime {
		controllerutils.SetAnnotation(desired, annotationLastScanTime, desiredAnnotations[annotationLastScanTime])
	}
	// The annotation grows only with the number of same-name cluster/namespaced policy
	// pairs in the report's namespace; it is {} in the common case and bounded to the
	// remaining Kubernetes 256 KiB annotation budget.
	applyPolicyVersionsAnnotation(desired, fitted)
	if c.policyReports {
		return c.storeReport(ctx, observed, desired)
	}
	return nil
}

func policyIdentityKey(policy engineapi.GenericPolicy) string {
	return reportutils.PolicyLabelPrefix(policy) + cache.MetaObjectToName(policy).String()
}

// ambiguousPolicyIdentities returns identity -> resource version for policies whose report label is shared by two or more distinct identities.
func ambiguousPolicyIdentities(policies ...engineapi.GenericPolicy) map[string]string {
	byLabel := make(map[string]map[string]string, len(policies))
	for _, policy := range policies {
		label := reportutils.PolicyLabel(policy)
		perLabel, ok := byLabel[label]
		if !ok {
			perLabel = make(map[string]string, 2)
			byLabel[label] = perLabel
		}
		perLabel[policyIdentityKey(policy)] = policy.GetResourceVersion()
	}
	ambiguous := map[string]string{}
	for _, perLabel := range byLabel {
		if len(perLabel) >= 2 {
			for id, rv := range perLabel {
				ambiguous[id] = rv
			}
		}
	}
	return ambiguous
}

// buildExpectedPolicyState returns expected identity -> resource version and expected report label -> resource version maps.
func buildExpectedPolicyState(
	vapBindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	mapBindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	policies ...engineapi.GenericPolicy,
) (map[string]string, map[string]string) {
	identities, labels, _ := buildFittedExpectedPolicyState(ambiguousPolicyIdentities(policies...), vapBindings, mapBindings, policies...)
	return identities, labels
}

// buildFittedExpectedPolicyState returns expected identity -> resource version, expected report label ->
// value (resource version, or a kyv-sha256- digest when a shared label is not fully covered by
// recordedIdentities), and shared-label -> kyv-sha256- digest for all currently colliding labels.
func buildFittedExpectedPolicyState(
	recordedIdentities map[string]string,
	vapBindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	mapBindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	policies ...engineapi.GenericPolicy,
) (map[string]string, map[string]string, map[string]string) {
	total := len(policies) + len(vapBindings) + len(mapBindings)
	identities := make(map[string]string, total)
	labels := make(map[string]string, total)
	byLabel := make(map[string]map[string]string, len(policies))
	for _, policy := range policies {
		id := policyIdentityKey(policy)
		label := reportutils.PolicyLabel(policy)
		rv := policy.GetResourceVersion()
		identities[id] = rv
		labels[label] = rv
		group, ok := byLabel[label]
		if !ok {
			group = make(map[string]string, 2)
			byLabel[label] = group
		}
		group[id] = rv
	}
	collisionDigests := map[string]string{}
	for label, group := range byLabel {
		if len(group) < 2 {
			continue
		}
		digest := sharedPolicyLabelDigest(group)
		collisionDigests[label] = digest
		allRecorded := len(recordedIdentities) > 0
		if allRecorded {
			for id := range group {
				if _, ok := recordedIdentities[id]; !ok {
					allRecorded = false
					break
				}
			}
		}
		if !allRecorded {
			labels[label] = digest
		}
	}
	for _, binding := range vapBindings {
		key := reportutils.ValidatingAdmissionPolicyBindingLabel(binding)
		rv := binding.GetResourceVersion()
		identities[key] = rv
		labels[key] = rv
	}
	for _, binding := range mapBindings {
		key := reportutils.MutatingAdmissionPolicyBindingLabel(&binding)
		rv := binding.GetResourceVersion()
		identities[key] = rv
		labels[key] = rv
	}
	return identities, labels, collisionDigests
}

func sharedPolicyLabelDigest(identities map[string]string) string {
	keys := slices.Sorted(maps.Keys(identities))
	var buf []byte
	for _, k := range keys {
		v := identities[k]
		buf = strconv.AppendInt(buf, int64(len(k)), 10)
		buf = append(buf, ':')
		buf = append(buf, k...)
		buf = append(buf, '=')
		buf = strconv.AppendInt(buf, int64(len(v)), 10)
		buf = append(buf, ':')
		buf = append(buf, v...)
		buf = append(buf, '\n')
	}
	sum := sha256.Sum256(buf)
	return sharedPolicyLabelHashPrefix + hex.EncodeToString(sum[:sharedPolicyLabelDigestHexBytes])
}

func isSharedPolicyLabelDigest(v string) bool {
	if !strings.HasPrefix(v, sharedPolicyLabelHashPrefix) {
		return false
	}
	rawHex := v[len(sharedPolicyLabelHashPrefix):]
	if len(rawHex) != sharedPolicyLabelDigestHexBytes*2 {
		return false
	}
	for i := range len(rawHex) {
		c := rawHex[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// readActualPolicyState returns parsed policy-versions identities (excluding any _overflow digest),
// the _overflow digest when present, report policy labels, and whether the identity state is known.
func readActualPolicyState(obj metav1.Object) actualPolicyState {
	labels := map[string]string{}
	for key, value := range obj.GetLabels() {
		if reportutils.IsPolicyLabel(key) {
			labels[key] = value
		}
	}
	if annotations := obj.GetAnnotations(); annotations != nil {
		if raw, ok := annotations[annotationPolicyVersions]; ok {
			parsed := map[string]string{}
			if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
				overflow, hasOverflow := parsed[policyVersionsOverflowKey]
				if hasOverflow {
					if !isValidOverflowDigest(overflow) {
						return actualPolicyState{labels: labels}
					}
					delete(parsed, policyVersionsOverflowKey)
				}
				return actualPolicyState{
					identities: parsed,
					overflow:   overflow,
					labels:     labels,
					known:      true,
				}
			}
			return actualPolicyState{labels: labels}
		}
	}
	if len(labels) == 0 {
		if report, ok := obj.(reportsv1.ReportInterface); ok {
			for _, res := range report.GetResults() {
				if _, mapped := policyIdentityFromResult(res); mapped {
					return actualPolicyState{labels: labels}
				}
			}
			return actualPolicyState{
				identities: map[string]string{},
				labels:     labels,
				known:      true,
			}
		}
	}
	return actualPolicyState{labels: labels}
}

func isValidOverflowDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// fitPolicyVersionsAnnotation bounds the serialized policy-versions JSON so total report
// annotations stay within apimachineryvalidation.TotalAnnotationSizeLimitB (256 KiB). When the
// full map does not fit, it keeps a deterministic sorted prefix of explicit entries and hashes
// the omitted entries into _overflow; when not even that representation fits, ok is false.
func fitPolicyVersionsAnnotation(existingAnnotations map[string]string, identities map[string]string) fittedPolicyVersions {
	otherBytes := 0
	hasScanTime := false
	for k, v := range existingAnnotations {
		if k == annotationPolicyVersions {
			continue
		}
		if k == annotationLastScanTime && v != "" {
			hasScanTime = true
		}
		otherBytes += len(k) + len(v)
	}
	if !hasScanTime {
		otherBytes += len(annotationLastScanTime) + len(time.Now().Format(time.RFC3339))
	}
	maxValueBytes := apimachineryvalidation.TotalAnnotationSizeLimitB - otherBytes - len(annotationPolicyVersions)
	if maxValueBytes < len("{}") {
		return fittedPolicyVersions{}
	}
	if len(identities) == 0 {
		return fittedPolicyVersions{
			identities: map[string]string{},
			encoded:    "{}",
			ok:         true,
		}
	}
	if fullEncoded, err := json.Marshal(identities); err == nil && len(fullEncoded) <= maxValueBytes {
		return fittedPolicyVersions{
			identities: identities,
			encoded:    string(fullEncoded),
			ok:         true,
		}
	}
	const overflowEntryBytes = 1 + len(policyVersionsOverflowKey) + 3 + sha256.Size*2 + 1
	if maxValueBytes < len("{}")+overflowEntryBytes {
		return fittedPolicyVersions{}
	}
	keys := slices.Sorted(maps.Keys(identities))
	explicit := make(map[string]string)
	wire := make(map[string]string)
	used := len("{}") + overflowEntryBytes
	overflowing := false
	var overflowBuf []byte
	for _, k := range keys {
		v := identities[k]
		if !overflowing {
			kb, errK := json.Marshal(k)
			vb, errV := json.Marshal(v)
			entryBytes := 1 + len(kb) + 1 + len(vb)
			if errK == nil && errV == nil && used+entryBytes <= maxValueBytes {
				explicit[k] = v
				wire[k] = v
				used += entryBytes
				continue
			}
			overflowing = true
		}
		overflowBuf = strconv.AppendInt(overflowBuf, int64(len(k)), 10)
		overflowBuf = append(overflowBuf, ':')
		overflowBuf = append(overflowBuf, k...)
		overflowBuf = append(overflowBuf, '=')
		overflowBuf = strconv.AppendInt(overflowBuf, int64(len(v)), 10)
		overflowBuf = append(overflowBuf, ':')
		overflowBuf = append(overflowBuf, v...)
		overflowBuf = append(overflowBuf, '\n')
	}
	sum := sha256.Sum256(overflowBuf)
	digest := hex.EncodeToString(sum[:])
	wire[policyVersionsOverflowKey] = digest
	encodedBytes, err := json.Marshal(wire)
	if err != nil || otherBytes+len(annotationPolicyVersions)+len(encodedBytes) > apimachineryvalidation.TotalAnnotationSizeLimitB {
		return fittedPolicyVersions{}
	}
	return fittedPolicyVersions{
		identities: explicit,
		overflow:   digest,
		encoded:    string(encodedBytes),
		ok:         true,
	}
}

func setPolicyVersionsAnnotation(report reportsv1.ReportInterface, identities map[string]string) {
	applyPolicyVersionsAnnotation(report, fitPolicyVersionsAnnotation(report.GetAnnotations(), identities))
}

func applyPolicyVersionsAnnotation(report reportsv1.ReportInterface, fitted fittedPolicyVersions) {
	if !fitted.ok {
		if annotations := report.GetAnnotations(); annotations != nil {
			if _, exists := annotations[annotationPolicyVersions]; exists {
				delete(annotations, annotationPolicyVersions)
				report.SetAnnotations(annotations)
			}
		}
		return
	}
	controllerutils.SetAnnotation(report, annotationPolicyVersions, fitted.encoded)
}

// isStaleResult reports whether a stored result belongs to a policy identity that no longer applies to the report.
func isStaleResult(
	reportNamespace string,
	result openreportsv1alpha1.ReportResult,
	expectedIdentities map[string]string,
	actualLabels map[string]string,
) bool {
	id, ok := policyIdentityFromResult(result)
	if !ok {
		return false
	}
	if id.namespace != "" && id.namespace != reportNamespace {
		return true
	}
	if _, inExpected := expectedIdentities[id.identity]; inExpected {
		return false
	}
	// Reconcile never lists GeneratingPolicy, so its results are never expected; such a result is
	// stale when its policy label is still on the report and kept otherwise.
	if result.Source != reportutils.SourceGeneratingPolicy {
		return true
	}
	_, inActual := actualLabels[id.label]
	return inActual
}

func policyIdentityFromResult(result openreportsv1alpha1.ReportResult) (resultPolicyIdentity, bool) {
	switch result.Source {
	case reportutils.SourceValidatingPolicy:
		ns, name, err := cache.SplitMetaNamespaceKey(result.Policy)
		if err != nil || name == "" {
			return resultPolicyIdentity{}, false
		}
		return resultPolicyIdentity{
			identity:  reportutils.LabelPrefixValidatingPolicy + result.Policy,
			label:     reportutils.LabelPrefixValidatingPolicy + name,
			namespace: ns,
		}, true
	case reportutils.SourceImageValidatingPolicy:
		ns, name, err := cache.SplitMetaNamespaceKey(result.Policy)
		if err != nil || name == "" {
			return resultPolicyIdentity{}, false
		}
		return resultPolicyIdentity{
			identity:  reportutils.LabelPrefixImageValidatingPolicy + result.Policy,
			label:     reportutils.LabelPrefixImageValidatingPolicy + name,
			namespace: ns,
		}, true
	case reportutils.SourceMutatingPolicy:
		ns, name, err := cache.SplitMetaNamespaceKey(result.Policy)
		if err != nil || name == "" {
			return resultPolicyIdentity{}, false
		}
		return resultPolicyIdentity{
			identity:  reportutils.LabelPrefixMutatingPolicy + result.Policy,
			label:     reportutils.LabelPrefixMutatingPolicy + name,
			namespace: ns,
		}, true
	case reportutils.SourceGeneratingPolicy:
		ns, name, err := cache.SplitMetaNamespaceKey(result.Policy)
		if err != nil || name == "" {
			return resultPolicyIdentity{}, false
		}
		return resultPolicyIdentity{
			identity:  reportutils.LabelPrefixGeneratingPolicy + result.Policy,
			label:     reportutils.LabelPrefixGeneratingPolicy + name,
			namespace: ns,
		}, true
	case reportutils.SourceValidatingAdmissionPolicy:
		if result.Policy == "" {
			return resultPolicyIdentity{}, false
		}
		key := reportutils.LabelPrefixValidatingAdmissionPolicy + result.Policy
		return resultPolicyIdentity{identity: key, label: key}, true
	case reportutils.SourceMutatingAdmissionPolicy:
		if result.Policy == "" {
			return resultPolicyIdentity{}, false
		}
		key := reportutils.LabelPrefixMutatingAdmissionPolicy + result.Policy
		return resultPolicyIdentity{identity: key, label: key}, true
	default:
		return resultPolicyIdentity{}, false
	}
}

func (c *controller) storeReport(ctx context.Context, observed, desired reportsv1.ReportInterface) error {
	var err error
	hasReport := observed.GetResourceVersion() != ""
	wantsReport := desired != nil && len(desired.GetResults()) != 0
	if !hasReport && !wantsReport {
		return nil
	} else if !hasReport && wantsReport {
		err = breaker.GetReportsBreaker().Do(ctx, func(context.Context) error {
			_, err := reportutils.CreateEphemeralReport(ctx, desired, c.kyvernoClient)
			if err != nil {
				return err
			}
			return nil
		})
		return err
	} else if hasReport && !wantsReport {
		if observed.GetNamespace() == "" {
			return c.kyvernoClient.ReportsV1().ClusterEphemeralReports().Delete(ctx, observed.GetName(), metav1.DeleteOptions{})
		} else {
			return c.kyvernoClient.ReportsV1().EphemeralReports(observed.GetNamespace()).Delete(ctx, observed.GetName(), metav1.DeleteOptions{})
		}
	} else {
		if utils.ReportsAreIdentical(observed, desired) {
			return nil
		}
		_, err = reportutils.UpdateReport(ctx, desired, c.kyvernoClient, nil)
		return err
	}
}

func (c *controller) reconcile(ctx context.Context, log logr.Logger, key, namespace, name string) error {
	// try to find resource from the cache
	uid := types.UID(name)
	r, gvk, gvr, exists := c.metadataCache.GetResourceHash(uid)
	// if the resource is not present it means we shouldn't have a report for it
	// we can delete the report, we will recreate one if the resource comes back
	if !exists {
		report, err := c.getMeta(namespace, name)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
			return nil
		} else {
			if report.GetNamespace() == "" {
				return c.kyvernoClient.ReportsV1().ClusterEphemeralReports().Delete(ctx, report.GetName(), metav1.DeleteOptions{})
			} else {
				return c.kyvernoClient.ReportsV1().EphemeralReports(report.GetNamespace()).Delete(ctx, report.GetName(), metav1.DeleteOptions{})
			}
		}
	}
	// Always re-arm periodic scanning for this resource, even on error.
	// Transient errors are already rate-limited by handleErr (up to maxRetries).
	// This defer ensures recovery at the next forceDelay window if retries are exhausted.
	defer func() {
		c.queue.AddAfter(key, c.forceDelay)
	}()
	policies := make([]engineapi.GenericPolicy, 0)
	if c.vpolLister != nil {
		vpols, err := utils.FetchValidatingPolicies(c.vpolLister)
		if err != nil {
			return err
		}
		for _, vpol := range celpolicies.RemoveNoneBackgroundPolicies(vpols) {
			policies = append(policies, engineapi.NewValidatingPolicy(&vpol))
		}
	}
	if c.nvpolLister != nil && namespace != "" {
		nvpols, err := utils.FetchNamespacedValidatingPolicies(c.nvpolLister, namespace)
		if err != nil {
			return err
		}
		for _, nvpol := range celpolicies.RemoveNoneBackgroundPolicies(nvpols) {
			policies = append(policies, engineapi.NewNamespacedValidatingPolicy(&nvpol))
		}
	}
	if c.mpolLister != nil {
		mpols, err := utils.FetchMutatingPolicies(c.mpolLister)
		if err != nil {
			return err
		}
		for _, mpol := range celpolicies.RemoveNoneBackgroundPolicies(mpols) {
			policies = append(policies, engineapi.NewMutatingPolicy(&mpol))
		}
	}
	if c.nmpolLister != nil && namespace != "" {
		mpols, err := utils.FetchNamespacedMutatingPolicies(c.nmpolLister, namespace)
		if err != nil {
			return err
		}
		for _, mpol := range celpolicies.RemoveNoneBackgroundPolicies(mpols) {
			policies = append(policies, engineapi.NewNamespacedMutatingPolicy(&mpol))
		}
	}
	if c.ivpolLister != nil {
		ivpols, err := utils.FetchImageVerificationPolicies(c.ivpolLister)
		if err != nil {
			return err
		}
		for _, vpol := range celpolicies.RemoveNoneBackgroundPolicies(ivpols) {
			policies = append(policies, engineapi.NewImageValidatingPolicy(&vpol))
		}
	}
	if c.nivpolLister != nil && namespace != "" {
		ivpols, err := utils.FetchNamespacedImageVerificationPolicies(c.nivpolLister, namespace)
		if err != nil {
			return err
		}
		for _, vpol := range celpolicies.RemoveNoneBackgroundPolicies(ivpols) {
			policies = append(policies, engineapi.NewNamespacedImageValidatingPolicy(&vpol))
		}
	}
	if c.vapLister != nil {
		vapPolicies, err := utils.FetchValidatingAdmissionPolicies(c.vapLister)
		if err != nil {
			return err
		}
		for _, pol := range vapPolicies {
			policies = append(policies, engineapi.NewValidatingAdmissionPolicy(&pol))
		}
	}
	var vapBindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if c.vapBindingLister != nil {
		var err error
		vapBindings, err = utils.FetchValidatingAdmissionPolicyBindings(c.vapBindingLister)
		if err != nil {
			return err
		}
	}
	if c.mapLister != nil {
		mapPolicies, err := utils.FetchMutatingAdmissionPolicies(c.mapLister)
		if err != nil {
			return err
		}
		for _, pol := range mapPolicies {
			policies = append(policies, engineapi.NewMutatingAdmissionPolicy(&pol))
		}
	}
	if c.mapV1Lister != nil {
		mapV1Policies, err := utils.FetchMutatingAdmissionPoliciesV1(c.mapV1Lister)
		if err != nil {
			return err
		}
		for _, pol := range mapV1Policies {
			policies = append(policies, engineapi.NewMutatingAdmissionPolicy(&pol))
		}
	}
	if c.mapAlphaLister != nil {
		mapAlphaPolicies, err := utils.FetchMutatingAdmissionPoliciesAlpha(c.mapAlphaLister)
		if err != nil {
			return err
		}
		for _, pol := range mapAlphaPolicies {
			policies = append(policies, engineapi.NewMutatingAdmissionPolicyAlpha(&pol))
		}
	}
	var mapBindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding
	if c.mapBindingLister != nil {
		var err error
		mapBindings, err = utils.FetchMutatingAdmissionPolicyBindings(c.mapBindingLister)
		if err != nil {
			return err
		}
	}
	if c.mapV1BindingLister != nil {
		mapV1Bindings, err := utils.FetchMutatingAdmissionPolicyBindingsV1(c.mapV1BindingLister)
		if err != nil {
			return err
		}
		mapBindings = append(mapBindings, mapV1Bindings...)
	}
	if c.mapAlphaBindingLister != nil {
		mapAlphaBindings, err := utils.FetchMutatingAdmissionPolicyBindingsAlpha(c.mapAlphaBindingLister)
		if err != nil {
			return err
		}
		convertedBindings := engineapi.ConvertMutatingAdmissionPolicyBindingsAlpha(mapAlphaBindings)
		mapBindings = append(mapBindings, convertedBindings...)
	}
	var celexceptions []*policiesv1beta1.PolicyException
	if c.celpolexListener != nil {
		exceptions, err := utils.FetchCELPolicyExceptions(c.celpolexListener)
		if err != nil {
			return err
		}
		celexceptions = exceptions
	}
	// we have the resource, check if we need to reconcile
	observedHash, needsReconcile, full, err := c.needsReconcile(namespace, name, r.Hash, vapBindings, mapBindings, policies...)
	if err != nil {
		return err
	}
	if needsReconcile {
		// update the hash if we got a new one
		if observedHash != r.Hash {
			c.metadataCache.UpdateResourceHash(gvr, uid, resource.Resource{Name: r.Name, Namespace: namespace, Hash: observedHash})
		}
		return c.reconcileReport(ctx, namespace, name, full, uid, gvk, gvr, r, celexceptions, vapBindings, mapBindings, policies...)
	}
	return nil
}
