package background

import (
	"context"
	"strings"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	policyreportv1alpha2 "github.com/kyverno/kyverno/api/policyreport/v1alpha2"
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
	"github.com/kyverno/kyverno/pkg/openreports"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	datautils "github.com/kyverno/kyverno/pkg/utils/data"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	openreportsclient "github.com/openreports/reports-api/pkg/client/clientset/versioned/typed/openreports.io/v1alpha1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/admission/plugin/policy/mutating/patch"
	"k8s.io/client-go/informers"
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
	Workers                = 2
	ControllerName         = "background-scan-controller"
	maxRetries             = 10
	annotationLastScanTime = "audit.kyverno.io/last-scan-time"
	enqueueDelay           = 30 * time.Second
)

type controller struct {
	// clients
	client        dclient.Interface
	kyvernoClient versioned.Interface
	orClient      openreportsclient.OpenreportsV1alpha1Interface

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
	polrLister            cache.GenericLister
	cpolrLister           cache.GenericLister
	polrSynced            cache.InformerSynced
	cpolrSynced           cache.InformerSynced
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

func NewController(
	client dclient.Interface,
	kyvernoClient versioned.Interface,
	orClient openreportsclient.OpenreportsV1alpha1Interface,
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
	var (
		polrInformer  informers.GenericInformer
		cpolrInformer informers.GenericInformer
	)
	if orClient != nil {
		polrInformer = metadataFactory.ForResource(openreportsv1alpha1.SchemeGroupVersion.WithResource("reports"))
		cpolrInformer = metadataFactory.ForResource(openreportsv1alpha1.SchemeGroupVersion.WithResource("clusterreports"))
	} else {
		polrInformer = metadataFactory.ForResource(policyreportv1alpha2.SchemeGroupVersion.WithResource("policyreports"))
		cpolrInformer = metadataFactory.ForResource(policyreportv1alpha2.SchemeGroupVersion.WithResource("clusterpolicyreports"))
	}
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: ControllerName},
	)
	providerCache := utils.NewProviderCache()
	c := controller{
		client:             client,
		kyvernoClient:      kyvernoClient,
		orClient:           orClient,
		bgscanrLister:      ephrInformer.Lister(),
		cbgscanrLister:     cephrInformer.Lister(),
		polrLister:         polrInformer.Lister(),
		cpolrLister:        cpolrInformer.Lister(),
		polrSynced:         polrInformer.Informer().HasSynced,
		cpolrSynced:        cpolrInformer.Informer().HasSynced,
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
	expected := map[string]string{}
	for _, policy := range policies {
		expected[reportutils.PolicyLabel(policy)] = policy.GetResourceVersion()
	}
	for _, binding := range vapBindings {
		expected[reportutils.ValidatingAdmissionPolicyBindingLabel(binding)] = binding.GetResourceVersion()
	}
	for _, binding := range mapBindings {
		expected[reportutils.MutatingAdmissionPolicyBindingLabel(&binding)] = binding.GetResourceVersion()
	}
	actual := map[string]string{}
	for key, value := range reportMetadata.GetLabels() {
		if reportutils.IsPolicyLabel(key) {
			actual[key] = value
		}
	}
	if !datautils.DeepEqual(expected, actual) {
		return reportutils.GetResourceHash(reportMetadata), true, false, nil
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
	expected := map[string]string{}
	for _, policy := range policies {
		expected[reportutils.PolicyLabel(policy)] = policy.GetResourceVersion()
	}
	for _, binding := range vapBindings {
		expected[reportutils.ValidatingAdmissionPolicyBindingLabel(binding)] = binding.GetResourceVersion()
	}
	for _, binding := range mapBindings {
		expected[reportutils.MutatingAdmissionPolicyBindingLabel(&binding)] = binding.GetResourceVersion()
	}
	actual := map[string]string{}
	for key, value := range observed.GetLabels() {
		if reportutils.IsPolicyLabel(key) {
			actual[key] = value
		}
	}
	var ruleResults []openreportsv1alpha1.ReportResult
	var observedMAPResults []openreportsv1alpha1.ReportResult
	for _, result := range observed.GetResults() {
		if result.Source == reportutils.SourceMutatingAdmissionPolicy {
			observedMAPResults = append(observedMAPResults, result)
		}
	}
	if !full {
		policyNameToLabel := map[string]string{}
		for _, policy := range policies {
			var key string
			if policy.AsValidatingAdmissionPolicy() != nil {
				key = cache.MetaObjectToName(policy.AsValidatingAdmissionPolicy().GetDefinition()).String()
			} else if policy.AsMutatingAdmissionPolicy() != nil {
				key = cache.MetaObjectToName(policy.AsMutatingAdmissionPolicy().GetDefinition()).String()
			} else if policy.AsValidatingPolicyLike() != nil {
				key = cache.MetaObjectToName(policy.AsValidatingPolicyLike()).String()
			} else if policy.AsImageValidatingPolicyLike() != nil {
				key = cache.MetaObjectToName(policy.AsImageValidatingPolicyLike()).String()
			} else if policy.AsMutatingPolicyLike() != nil {
				key = cache.MetaObjectToName(policy.AsMutatingPolicyLike()).String()
			}
			policyNameToLabel[key] = reportutils.PolicyLabel(policy)
		}
		for _, binding := range vapBindings {
			key := cache.MetaObjectToName(&binding).String()
			policyNameToLabel[key] = reportutils.ValidatingAdmissionPolicyBindingLabel(binding)
		}
		for _, result := range observed.GetResults() {
			// Native MAP results are always refreshed below, including when a
			// previously matching policy or binding no longer selects the resource.
			if result.Source == reportutils.SourceMutatingAdmissionPolicy {
				continue
			}
			// The result is kept as it is if:
			// 1. The Kyverno policy and its matched exceptions are unchanged
			// 2. The ValidatingAdmissionPolicy and its matched binding are unchanged
			keepResult := true
			exception := result.Properties["exceptions"]
			exceptions := strings.Split(exception, ",")
			for _, exception := range exceptions {
				exceptionLabel := policyNameToLabel[exception]
				if exceptionLabel != "" && expected[exceptionLabel] != actual[exceptionLabel] {
					keepResult = false
					break
				}
			}
			label := policyNameToLabel[result.Policy]
			vapBindingLabel := policyNameToLabel[result.Properties["binding"]]
			if (label != "" && expected[label] == actual[label]) ||
				(vapBindingLabel != "" && expected[vapBindingLabel] == actual[vapBindingLabel]) || keepResult {
				ruleResults = append(ruleResults, result)
			}
		}
	}
	candidateUnmatchedMaps := sets.New[string]()
	erroredMaps := sets.New[string]()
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
				if actual[reportutils.ValidatingAdmissionPolicyBindingLabel(binding)] != binding.GetResourceVersion() {
					reevaluate = true
					break
				}
			}
		}
		isMAP := policy.AsMutatingAdmissionPolicy() != nil
		if full || reevaluate || isMAP || actual[reportutils.PolicyLabel(policy)] != policy.GetResourceVersion() {
			scanner := c.scanner
			if scanner == nil {
				scanner = utils.NewScanner(logger, c.config, c.client, c.gctxStore, c.mapper, c.secretLister, c.typeConverter, celengine.ExceptionScope(c.exceptionNamespace))
			}
			for _, result := range scanner.ScanResource(ctx, *target, gvr, "", ns, vapBindings, mapBindings, celexceptions, policy) {
				if result.Error != nil {
					return result.Error
				} else if result.EngineResponse != nil {
					results := reportutils.EngineResponseToReportResults(*result.EngineResponse)
					if isMAP && len(results) == 0 {
						if result.EngineResponse.IsError() {
							erroredMaps.Insert(policy.GetName())
						} else {
							candidateUnmatchedMaps.Insert(policy.GetName())
						}
					}
					ruleResults = append(ruleResults, results...)
					utils.GenerateEvents(logger, c.eventGen, c.config, *result.EngineResponse)
				}
			}
		}
	}
	if erroredMaps.Len() > 0 {
		for _, result := range observedMAPResults {
			if erroredMaps.Has(result.Policy) {
				ruleResults = append(ruleResults, result)
			}
		}
	}
	var unmatchedMaps []string
	if candidateUnmatchedMaps.Len() > 0 {
		previouslyReported, err := c.previouslyReportedMAPs(ctx, namespace, name, uid, observed, candidateUnmatchedMaps)
		if err != nil {
			return err
		}
		unmatchedMaps = sets.List(previouslyReported)
	}
	desired := reportutils.DeepCopy(observed)
	for key := range desired.GetLabels() {
		if reportutils.IsPolicyLabel(key) {
			delete(desired.GetLabels(), key)
		}
	}
	for _, policy := range policies {
		reportutils.SetPolicyLabel(desired, policy)
	}
	for _, binding := range vapBindings {
		reportutils.SetValidatingAdmissionPolicyBindingLabel(desired, binding)
	}
	for _, binding := range mapBindings {
		reportutils.SetMutatingAdmissionPolicyBindingLabel(desired, binding)
	}
	reportutils.SetResourceVersionLabels(desired, target)
	reportutils.SetResults(desired, ruleResults...)
	if err := reportutils.SetUnmatchedMutatingAdmissionPolicies(desired, unmatchedMaps, time.Now()); err != nil {
		return err
	}
	if full || !controllerutils.HasAnnotation(desired, annotationLastScanTime) {
		controllerutils.SetAnnotation(desired, annotationLastScanTime, time.Now().Format(time.RFC3339))
	}
	if c.policyReports {
		return c.storeReport(ctx, observed, desired)
	}
	return nil
}

func (c *controller) storeReport(ctx context.Context, observed, desired reportsv1.ReportInterface) error {
	var err error
	hasReport := observed.GetResourceVersion() != ""
	wantsReport := desired != nil && (len(desired.GetResults()) != 0 ||
		controllerutils.HasAnnotation(desired, reportutils.AnnotationUnmatchedMutatingAdmissionPolicies))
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

func (c *controller) previouslyReportedMAPs(
	ctx context.Context,
	namespace string,
	name string,
	uid types.UID,
	observed reportsv1.ReportInterface,
	candidates sets.Set[string],
) (sets.Set[string], error) {
	if candidates.Len() == 0 {
		return nil, nil
	}
	found := sets.New[string]()
	collectFromReport := func(report reportsv1.ReportInterface) {
		if report == nil {
			return
		}
		for _, res := range report.GetResults() {
			if res.Source == reportutils.SourceMutatingAdmissionPolicy && candidates.Has(res.Policy) {
				found.Insert(res.Policy)
			}
		}
	}
	collectFromReport(observed)
	if found.Len() == candidates.Len() {
		return found, nil
	}
	permReport, err := c.getPermanentReport(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	collectFromReport(permReport)
	if found.Len() == candidates.Len() {
		return found, nil
	}
	pendingNames, err := c.listPendingEphemeralReportNames(namespace, uid, observed.GetName())
	if err != nil {
		return nil, err
	}
	for _, pendingName := range pendingNames {
		pendingReport, err := c.getReport(ctx, namespace, pendingName)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		collectFromReport(pendingReport)
		if found.Len() == candidates.Len() {
			return found, nil
		}
	}
	return found, nil
}

func (c *controller) getPermanentReport(ctx context.Context, namespace, name string) (reportsv1.ReportInterface, error) {
	if namespace == "" {
		if c.cpolrLister != nil && c.cpolrSynced != nil && c.cpolrSynced() {
			if _, err := c.cpolrLister.Get(name); err != nil {
				if apierrors.IsNotFound(err) {
					return nil, nil
				}
				return nil, err
			}
		}
		if c.orClient != nil {
			report, err := c.orClient.ClusterReports().Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				if apierrors.IsNotFound(err) {
					return nil, nil
				}
				return nil, err
			}
			return &openreports.ClusterReportAdapter{ClusterReport: report}, nil
		}
		if c.kyvernoClient == nil {
			return nil, nil
		}
		report, err := c.kyvernoClient.Wgpolicyk8sV1alpha2().ClusterPolicyReports().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
		return openreports.NewWGCpolAdapter(report), nil
	}
	if c.polrLister != nil && c.polrSynced != nil && c.polrSynced() {
		if _, err := c.polrLister.ByNamespace(namespace).Get(name); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
	}
	if c.orClient != nil {
		report, err := c.orClient.Reports(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
		return &openreports.ReportAdapter{Report: report}, nil
	}
	if c.kyvernoClient == nil {
		return nil, nil
	}
	report, err := c.kyvernoClient.Wgpolicyk8sV1alpha2().PolicyReports(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return openreports.NewWGPolAdapter(report), nil
}

func (c *controller) listPendingEphemeralReportNames(namespace string, uid types.UID, observedName string) ([]string, error) {
	if c.kyvernoClient == nil {
		return nil, nil
	}
	selector, err := reportutils.SelectorResourceUidEquals(uid)
	if err != nil {
		return nil, err
	}
	var items []runtime.Object
	if namespace == "" {
		if c.cbgscanrLister == nil {
			return nil, nil
		}
		items, err = c.cbgscanrLister.List(selector)
	} else {
		if c.bgscanrLister == nil {
			return nil, nil
		}
		items, err = c.bgscanrLister.ByNamespace(namespace).List(selector)
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, item := range items {
		metaObj, ok := item.(metav1.Object)
		if !ok {
			continue
		}
		if name := metaObj.GetName(); name != "" && name != observedName {
			names = append(names, name)
		}
	}
	return names, nil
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
	if c.nvpolLister != nil {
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
	if c.nmpolLister != nil {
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
	if c.nivpolLister != nil {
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
	// load celexceptions with background process enabled
	celexceptions, err := utils.FetchCELPolicyExceptions(c.celpolexListener)
	if err != nil {
		return err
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
