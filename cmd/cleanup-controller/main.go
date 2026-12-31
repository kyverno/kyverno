package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/api/kyverno"
	resourcehandlers "github.com/kyverno/kyverno/cmd/cleanup-controller/handlers/admission/resource"
	"github.com/kyverno/kyverno/cmd/internal"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	celcompiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/dpol/compiler"
	"github.com/kyverno/kyverno/pkg/cel/policies/dpol/engine"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/controllers/certmanager"
	"github.com/kyverno/kyverno/pkg/controllers/deleting"
	genericwebhookcontroller "github.com/kyverno/kyverno/pkg/controllers/generic/webhook"
	globalcontextcontroller "github.com/kyverno/kyverno/pkg/controllers/globalcontext"
	legacypolicymetricscontroller "github.com/kyverno/kyverno/pkg/controllers/metrics/legacypolicy"
	policyinfometricscontroller "github.com/kyverno/kyverno/pkg/controllers/metrics/policyinfo"
	policystatuscontroller "github.com/kyverno/kyverno/pkg/controllers/policystatus"
	ttlcontroller "github.com/kyverno/kyverno/pkg/controllers/ttl"
	"github.com/kyverno/kyverno/pkg/deprecations"
	"github.com/kyverno/kyverno/pkg/engine/apicall"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/globalcontext/store"
	"github.com/kyverno/kyverno/pkg/informers"
	"github.com/kyverno/kyverno/pkg/leaderelection"
	"github.com/kyverno/kyverno/pkg/logging"
	"github.com/kyverno/kyverno/pkg/metrics"
	"github.com/kyverno/kyverno/pkg/tls"
	"github.com/kyverno/kyverno/pkg/toggle"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	"github.com/kyverno/kyverno/pkg/utils/restmapper"
	"github.com/kyverno/kyverno/pkg/webhooks"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/utils/clock"
)

const (
	webhookWorkers              = 2
	policyWebhookControllerName = "policy-webhook-controller"
	ttlWebhookControllerName    = "ttl-webhook-controller"
)

var (
	caSecretName  string
	tlsSecretName string
)

// TODO:
// - helm review labels / selectors
// - supports certs in cronjob

// newConfiguration returns the cleanup controller configuration. It enables the PolicyException
// flags because the deleting policy engine reads them.
func newConfiguration(flagset *flag.FlagSet) internal.Configuration {
	return internal.NewConfiguration(
		internal.WithProfiling(),
		internal.WithMetrics(),
		internal.WithTracing(),
		internal.WithKubeconfig(),
		internal.WithPolicyExceptions(),
		internal.WithLeaderElection(),
		internal.WithKyvernoClient(),
		internal.WithKyvernoDynamicClient(),
		internal.WithEventsClient(),
		internal.WithConfigMapCaching(),
		internal.WithDeferredLoading(),
		internal.WithMetadataClient(),
		internal.WithFlagSets(flagset),
		internal.WithRestConfig(),
	)
}

func main() {
	var (
		dumpPayload                  bool
		serverIP                     string
		servicePort                  int
		webhookServerPort            int
		maxQueuedEvents              int
		interval                     time.Duration
		renewBefore                  time.Duration
		maxAPICallResponseLength     int64
		apiCallTimeout               time.Duration
		autoDeleteWebhooks           bool
		tlsKeyAlgorithm              string
		maxGlobalContextEntries      int
		disableCertManagerController bool
	)
	flagset := flag.NewFlagSet("cleanup-controller", flag.ExitOnError)
	flagset.BoolVar(&dumpPayload, "dumpPayload", false, "Set this flag to activate/deactivate debug mode.")
	flagset.StringVar(&serverIP, "serverIP", "", "IP address where Kyverno controller runs. Only required if out-of-cluster.")
	flagset.IntVar(&servicePort, "servicePort", 443, "Port used by the Kyverno Service resource and for webhook configurations.")
	// Deprecated: orphaned flag, use --cleanupServerPort from cmd/internal/flags.go instead
	flagset.IntVar(&webhookServerPort, "webhookServerPort", 9443, "Port used by the webhook server. (deprecated: replaced by --cleanupServerPort)")
	flagset.IntVar(&maxQueuedEvents, "maxQueuedEvents", 1000, "Maximum events to be queued.")
	flagset.DurationVar(&interval, "ttlReconciliationInterval", time.Minute, "Set this flag to set the interval after which the resource controller reconciliation should occur")
	flagset.Func(toggle.ProtectManagedResourcesFlagName, toggle.ProtectManagedResourcesDescription, toggle.ProtectManagedResources.Parse)
	flagset.Func(toggle.AllowHTTPInNamespacedPoliciesFlagName, toggle.AllowHTTPInNamespacedPoliciesDescription, toggle.AllowHTTPInNamespacedPolicies.Parse)
	flagset.Func(toggle.EnableNamespacedPoliciesFlagName, toggle.EnableNamespacedPoliciesDescription, toggle.EnableNamespacedPolicies.Parse)
	flagset.Func(toggle.HTTPBlocklistFlagName, toggle.HTTPBlocklistDescription, toggle.HTTPBlocklist.Parse)
	flagset.Func(toggle.HTTPAllowlistFlagName, toggle.HTTPAllowlistDescription, toggle.HTTPAllowlist.Parse)
	flagset.StringVar(&caSecretName, "caSecretName", "", "Name of the secret containing CA.")
	flagset.StringVar(&tlsSecretName, "tlsSecretName", "", "Name of the secret containing TLS pair.")
	flagset.DurationVar(&renewBefore, "renewBefore", 15*24*time.Hour, "The certificate renewal time before expiration")
	flagset.Int64Var(&maxAPICallResponseLength, "maxAPICallResponseLength", 2*1000*1000, "Maximum allowed response size from API Calls. A value of 0 bypasses checks (not recommended).")
	flagset.DurationVar(&apiCallTimeout, "apiCallTimeout", 30*time.Second, "Timeout for HTTP API calls made by policies. A value of 0 means no timeout.")
	flagset.BoolVar(&autoDeleteWebhooks, "autoDeleteWebhooks", false, "Set this flag to 'true' to enable autodeletion of webhook configurations using finalizers (requires extra permissions).")
	flagset.StringVar(&tlsKeyAlgorithm, "tlsKeyAlgorithm", "RSA", "Key algorithm for self-signed TLS certificates (RSA, ECDSA, Ed25519)")
	flagset.IntVar(&maxGlobalContextEntries, "maxGlobalContextEntries", 0, "Maximum number of entries in the global context store. When the limit is reached, new entries are rejected and retried. A value of 0 means unbounded.")
	flagset.BoolVar(&disableCertManagerController, "disableCertManagerController", false, "Disable the in-process certificate manager controller.")
	// config
	appConfig := newConfiguration(flagset)
	// parse flags
	internal.ParseFlags(appConfig)
	apicall.SetScopedTokenClientTimeout(apiCallTimeout)
	// Validate HTTP blocklist/allowlist flags at startup (fail-fast).
	if err := celcompiler.ValidateHTTPFlags(); err != nil {
		fmt.Fprintf(os.Stderr, "invalid HTTP flag configuration: %v\n", err)
		os.Exit(1)
	}
	var wg wait.Group
	func() {
		// setup
		ctx, setup, sdown := internal.Setup(appConfig, "kyverno-cleanup-controller", false)
		defer sdown()
		if webhookServerPort != 9443 {
			setup.Logger.Info("--webhookServerPort is deprecated, use '--cleanupServerPort' instead")
		}
		if caSecretName == "" {
			setup.Logger.Error(errors.New("exiting... caSecretName is a required flag"), "exiting... caSecretName is a required flag")
			os.Exit(1)
		}
		if tlsSecretName == "" {
			setup.Logger.Error(errors.New("exiting... tlsSecretName is a required flag"), "exiting... tlsSecretName is a required flag")
			os.Exit(1)
		}
		keyAlgorithm, ok := tls.KeyAlgorithms[strings.ToUpper(tlsKeyAlgorithm)]
		if !ok {
			setup.Logger.Error(fmt.Errorf("unsupported key algorithm: %s (supported: RSA, ECDSA, Ed25519)", tlsKeyAlgorithm), "invalid tlsKeyAlgorithm flag")
			os.Exit(1)
		}

		// certificates informers
		caSecret := informers.NewSecretInformer(setup.KubeClient, config.KyvernoNamespace(), caSecretName, setup.ResyncPeriod)
		tlsSecret := informers.NewSecretInformer(setup.KubeClient, config.KyvernoNamespace(), tlsSecretName, setup.ResyncPeriod)
		kyvernoDeployment := informers.NewDeploymentInformer(setup.KubeClient, config.KyvernoNamespace(), config.KyvernoDeploymentName(), setup.ResyncPeriod)
		if !informers.StartInformersAndWaitForCacheSync(ctx, setup.Logger, caSecret, tlsSecret, kyvernoDeployment) {
			setup.Logger.Error(errors.New("failed to wait for cache sync"), "failed to wait for cache sync")
			os.Exit(1)
		}
		checker := checker.NewSelfChecker(setup.KubeClient.AuthorizationV1().SelfSubjectAccessReviews())
		// informer factories
		kubeInformer := kubeinformers.NewSharedInformerFactoryWithOptions(setup.KubeClient, setup.ResyncPeriod)
		kyvernoInformer := internal.NewKyvernoInformerFactory(setup.KyvernoClient, setup.ResyncPeriod)
		certRenewer, runtime := setupRuntimeProbes(
			setup.Logger,
			setup.KubeClient,
			setup.KyvernoClient,
			kyvernoInformer,
			kyvernoDeployment,
			clock.RealClock{},
			serverIP,
			renewBefore,
			caSecretName,
			tlsSecretName,
			keyAlgorithm,
		)
		// listers
		nsLister := kubeInformer.Core().V1().Namespaces().Lister()
		// Policy inventory and readiness gauges; registers the policy informers before the informer start below.
		// The other policy kinds are reported by the admission controller instead.
		if !internal.MetricsExportDisabled() {
			policies := kyvernoInformer.Policies().V1beta1()
			policyinfometricscontroller.NewController(
				setup.KubeClient.Discovery(),
				policyinfometricscontroller.Informers{
					"deletingpolicies":           policies.DeletingPolicies().Informer,
					"namespaceddeletingpolicies": policies.NamespacedDeletingPolicies().Informer,
				},
				func(ns string) bool { return metrics.GetManager().Config().CheckNamespace(ns) },
			)
		}
		// kyverno_legacy_policies_total gauge: CleanupPolicy and ClusterCleanupPolicy,
		// read from metadata-only lists refreshed every 30s. ClusterPolicy, Policy, and
		// legacy PolicyException are gauged by the admission controller instead. Not
		// constructed at all when metrics export is disabled, so there's no refresh loop
		// to generate the metadata List traffic.
		var legacyPolicyController internal.Controller
		if !internal.MetricsExportDisabled() {
			legacyPolicyController = internal.NewController(
				legacypolicymetricscontroller.ControllerName,
				legacypolicymetricscontroller.NewController(
					metrics.GetLegacyPolicyMetrics(),
					"kyverno.io",
					deprecations.MetadataKindCounters(setup.MetadataClient, "CleanupPolicy", "ClusterCleanupPolicy"),
				),
				legacypolicymetricscontroller.Workers,
			)
		}
		eventGenerator := event.NewEventGenerator(
			setup.EventsClient,
			logging.WithName("EventGenerator"),
			maxQueuedEvents,
			setup.Configuration,
		)
		eventController := internal.NewController(
			event.ControllerName,
			eventGenerator,
			event.Workers,
		)
		gcstore := store.New(maxGlobalContextEntries)
		gceController := internal.NewController(
			globalcontextcontroller.ControllerName,
			globalcontextcontroller.NewController(
				kyvernoInformer.Kyverno().V2beta1().GlobalContextEntries(),
				setup.KubeClient,
				setup.KyvernoDynamicClient,
				setup.KyvernoClient,
				gcstore,
				eventGenerator,
				maxAPICallResponseLength,
				apiCallTimeout,
				false,
				setup.Jp,
			),
			globalcontextcontroller.Workers,
		)
		// start informers and wait for cache sync
		if !internal.StartInformersAndWaitForCacheSync(ctx, setup.Logger, kubeInformer, kyvernoInformer) {
			os.Exit(1)
		}
		restMapper, err := restmapper.GetRESTMapper(setup.KyvernoDynamicClient)
		if err != nil {
			setup.Logger.Error(err, "failed to create RESTMapper")
			os.Exit(1)
		}

		libCtx, err := libs.NewContextProvider(setup.KyvernoDynamicClient, setup.RegistrySecretLister, gcstore, restMapper, false)
		if err != nil {
			setup.Logger.Error(err, "failed to create CEL context provider")
			os.Exit(1)
		}

		// setup leader election
		le, err := leaderelection.New(
			setup.Logger.WithName("leader-election"),
			"kyverno-cleanup-controller",
			config.KyvernoNamespace(),
			setup.LeaderElectionClient,
			config.KyvernoPodName(),
			internal.LeaderElectionRetryPeriod(),
			func(ctx context.Context) {
				logger := setup.Logger.WithName("leader")
				// informer factories
				kubeInformer := kubeinformers.NewSharedInformerFactoryWithOptions(setup.KubeClient, setup.ResyncPeriod)
				kyvernoInformer := internal.NewKyvernoInformerFactory(setup.KyvernoClient, setup.ResyncPeriod)

				cmResolver := internal.NewConfigMapResolver(ctx, setup.Logger, setup.KubeClient, setup.ResyncPeriod)
				provider := engine.NewFetchProvider(
					compiler.NewCompiler(),
					kyvernoInformer.Policies().V1beta1().DeletingPolicies().Lister(),
					kyvernoInformer.Policies().V1beta1().NamespacedDeletingPolicies().Lister(),
					celengine.NewPolicyExceptionLister(kyvernoInformer.Policies().V1beta1().PolicyExceptions().Lister(), internal.ExceptionNamespace()),
					internal.PolicyExceptionEnabled(),
				)

				// controllers
				var certController internal.Controller
				if !disableCertManagerController {
					certController = internal.NewController(
						certmanager.ControllerName,
						certmanager.NewController(
							caSecret,
							tlsSecret,
							certRenewer,
							caSecretName,
							tlsSecretName,
							config.KyvernoNamespace(),
						),
						certmanager.Workers,
					)
				}
				policyValidatingWebhookController := internal.NewController(
					policyWebhookControllerName,
					genericwebhookcontroller.NewController(
						policyWebhookControllerName,
						setup.KubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
						kubeInformer.Admissionregistration().V1().ValidatingWebhookConfigurations(),
						caSecret,
						config.CleanupValidatingWebhookConfigurationName,
						config.CleanupValidatingWebhookServicePath,
						serverIP,
						int32(servicePort), //nolint:gosec
						nil,
						[]admissionregistrationv1.RuleWithOperations{
							{
								Rule: deprecations.LegacyCleanupPolicyRule,
								Operations: []admissionregistrationv1.OperationType{
									admissionregistrationv1.Create,
									admissionregistrationv1.Update,
								},
							},
						},
						genericwebhookcontroller.Fail,
						genericwebhookcontroller.None,
						setup.Configuration,
						caSecretName,
						// This is one of the two legacy denial configurations pinned by decision 1
						// of the #17708 design: no ConfigMap matchConditions, so a documented "skip
						// this principal" value cannot exempt anyone from the 1.20 legacy-write
						// denial.
						genericwebhookcontroller.WithoutConfigMatchConditions(),
					),
					webhookWorkers,
				)
				ttlWebhookController := internal.NewController(
					ttlWebhookControllerName,
					genericwebhookcontroller.NewController(
						ttlWebhookControllerName,
						setup.KubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
						kubeInformer.Admissionregistration().V1().ValidatingWebhookConfigurations(),
						caSecret,
						config.TtlValidatingWebhookConfigurationName,
						config.TtlValidatingWebhookServicePath,
						serverIP,
						int32(servicePort), //nolint:gosec
						&metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      kyverno.LabelCleanupTtl,
									Operator: metav1.LabelSelectorOpExists,
								},
							},
						},
						[]admissionregistrationv1.RuleWithOperations{
							{
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"*"},
									APIVersions: []string{"*"},
									Resources:   []string{"*"},
								},
								Operations: []admissionregistrationv1.OperationType{
									admissionregistrationv1.Create,
									admissionregistrationv1.Update,
								},
							},
						},
						genericwebhookcontroller.Ignore,
						genericwebhookcontroller.None,
						setup.Configuration,
						caSecretName,
					),
					webhookWorkers,
				)
				deletingController := internal.NewController(
					deleting.ControllerName,
					deleting.NewController(
						setup.KyvernoDynamicClient,
						setup.KyvernoClient,
						kyvernoInformer.Policies().V1beta1().DeletingPolicies(),
						kyvernoInformer.Policies().V1beta1().NamespacedDeletingPolicies(),
						provider,
						engine.NewEngine(
							celengine.NewNamespaceResolver(logger.WithName("ns-resolver"), nsLister, setup.KubeClient),
							restMapper,
							libCtx,
							matching.NewMatcher(),
						),
						nsLister,
						setup.Configuration,
						cmResolver,
						eventGenerator,
					),
					deleting.Workers,
				)
				// marks namespaced deleting policies as not ready while namespaced policies are disabled, and clears the mark after
				namespacedDisabledMarker := internal.NewController(
					policystatuscontroller.NamespacedDisabledMarkerName,
					policystatuscontroller.NewNamespacedDeletingDisabledMarker(setup.KyvernoClient),
					1,
				)
				ttlManagerController := internal.NewController(
					ttlcontroller.ControllerName,
					ttlcontroller.NewManager(
						setup.MetadataClient,
						setup.KubeClient.Discovery(),
						checker,
						interval,
						setup.ResyncPeriod,
					),
					ttlcontroller.Workers,
				)
				// start informers and wait for cache sync
				if !internal.StartInformersAndWaitForCacheSync(ctx, logger, kyvernoInformer, kubeInformer) {
					logger.Error(errors.New("failed to wait for cache sync"), "failed to wait for cache sync")
					os.Exit(1)
				}
				// start leader controllers
				var wg wait.Group
				if certController != nil {
					certController.Run(ctx, logger, &wg)
				}
				policyValidatingWebhookController.Run(ctx, logger, &wg)
				ttlWebhookController.Run(ctx, logger, &wg)
				deletingController.Run(ctx, logger, &wg)
				ttlManagerController.Run(ctx, logger, &wg)
				namespacedDisabledMarker.Run(ctx, logger, &wg)
				wg.Wait()
			},
			nil,
		)
		if err != nil {
			setup.Logger.Error(err, "failed to initialize leader election")
			os.Exit(1)
		}
		// create handlers
		resourceHandlers := resourcehandlers.New(checker)
		// create server
		server := NewServer(
			func() ([]byte, []byte, error) {
				secret, err := tlsSecret.Lister().Secrets(config.KyvernoNamespace()).Get(tlsSecretName)
				if err != nil {
					return nil, nil, err
				}
				return secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey], nil
			},
			// Legacy CleanupPolicy/ClusterCleanupPolicy writes are denied one layer up by
			// handlers.WithLegacyPolicyDenial() (see server.go); this inner handler only
			// ever sees requests already allowed through (DELETE, finalizer-removal
			// UPDATE), so it is success-only, same pattern as
			// pkg/webhooks/policy/handlers.go's Mutate.
			func(_ context.Context, _ logr.Logger, request handlers.AdmissionRequest, _ time.Time) handlers.AdmissionResponse {
				return admissionutils.ResponseSuccess(request.UID)
			},
			resourceHandlers.Validate,
			setup.MetricsManager,
			webhooks.DebugModeOptions{
				DumpPayload: dumpPayload,
			},
			runtime,
			setup.Configuration,
		)
		// start server
		server.Run()
		defer server.Stop()
		// start non leader controllers
		eventController.Run(ctx, setup.Logger, &wg)
		gceController.Run(ctx, setup.Logger, &wg)
		if legacyPolicyController != nil {
			legacyPolicyController.Run(ctx, setup.Logger, &wg)
		}
		// start leader election
		le.Run(ctx)
	}()
	// wait for everything to shut down and exit
	wg.Wait()
}
