package main

// We currently accept the risk of exposing pprof and rely on users to protect the endpoint.
import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/cmd/internal"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	"github.com/kyverno/kyverno/pkg/breaker"
	celcompiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	celpolicies "github.com/kyverno/kyverno/pkg/cel/policies"
	ivpolengine "github.com/kyverno/kyverno/pkg/cel/policies/ivpol/engine"
	mpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	vpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	vpolengine "github.com/kyverno/kyverno/pkg/cel/policies/vpol/engine"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	kyvernoinformer "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/controllers/admissionpolicygenerator"
	"github.com/kyverno/kyverno/pkg/controllers/certmanager"
	genericwebhookcontroller "github.com/kyverno/kyverno/pkg/controllers/generic/webhook"
	globalcontextcontroller "github.com/kyverno/kyverno/pkg/controllers/globalcontext"
	legacypolicymetricscontroller "github.com/kyverno/kyverno/pkg/controllers/metrics/legacypolicy"
	policyexceptionmetricscontroller "github.com/kyverno/kyverno/pkg/controllers/metrics/policyexception"
	policyinfometricscontroller "github.com/kyverno/kyverno/pkg/controllers/metrics/policyinfo"
	updaterequestmetricscontroller "github.com/kyverno/kyverno/pkg/controllers/metrics/updaterequest"
	policystatuscontroller "github.com/kyverno/kyverno/pkg/controllers/policystatus"
	webhookcontroller "github.com/kyverno/kyverno/pkg/controllers/webhook"
	"github.com/kyverno/kyverno/pkg/deprecations"
	"github.com/kyverno/kyverno/pkg/engine/apicall"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/globalcontext/store"
	iveval "github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	"github.com/kyverno/kyverno/pkg/informers"
	"github.com/kyverno/kyverno/pkg/informers/health"
	"github.com/kyverno/kyverno/pkg/leaderelection"
	"github.com/kyverno/kyverno/pkg/logging"
	"github.com/kyverno/kyverno/pkg/metrics"
	"github.com/kyverno/kyverno/pkg/tls"
	"github.com/kyverno/kyverno/pkg/toggle"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	"github.com/kyverno/kyverno/pkg/utils/generator"
	runtimeutils "github.com/kyverno/kyverno/pkg/utils/runtime"
	"github.com/kyverno/kyverno/pkg/validation/exception"
	"github.com/kyverno/kyverno/pkg/webhooks"
	webhookscelexception "github.com/kyverno/kyverno/pkg/webhooks/celexception"
	webhooksglobalcontext "github.com/kyverno/kyverno/pkg/webhooks/globalcontext"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	webhookspolicy "github.com/kyverno/kyverno/pkg/webhooks/policy"
	"github.com/kyverno/kyverno/pkg/webhooks/resource/gpol"
	"github.com/kyverno/kyverno/pkg/webhooks/resource/ivpol"
	"github.com/kyverno/kyverno/pkg/webhooks/resource/mpol"
	"github.com/kyverno/kyverno/pkg/webhooks/resource/vpol"
	webhookgenerate "github.com/kyverno/kyverno/pkg/webhooks/updaterequest"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery/cached/memory"
	kubeinformers "k8s.io/client-go/informers"
	admissionregistrationv1informers "k8s.io/client-go/informers/admissionregistration/v1"
	admissionregistrationv1alpha1informers "k8s.io/client-go/informers/admissionregistration/v1alpha1"
	admissionregistrationv1beta1informers "k8s.io/client-go/informers/admissionregistration/v1beta1"
	appsv1informers "k8s.io/client-go/informers/apps/v1"
	corev1informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/restmapper"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	kyamlopenapi "sigs.k8s.io/kustomize/kyaml/openapi"
)

const (
	exceptionWebhookControllerName    = "exception-webhook-controller"
	celExceptionWebhookControllerName = "celexception-webhook-controller"
	gctxWebhookControllerName         = "global-context-webhook-controller"
)

var (
	caSecretName                 string
	tlsSecretName                string
	disableCertManagerController bool
)

func showWarnings(ctx context.Context, logger logr.Logger) {
	logger = logger.WithName("warnings")
	// log if `forceFailurePolicyIgnore` flag has been set or not
	if toggle.FromContext(ctx).ForceFailurePolicyIgnore() {
		logger.V(2).Info("'ForceFailurePolicyIgnore' is enabled, all policies with policy failures will be set to Ignore")
	}
}

func createrLeaderControllers(
	admissionReports bool,
	serverIP string,
	reportsServiceAccountName string,
	webhookTimeout int,
	autoUpdateWebhooks bool,
	excludeBootstrapResources bool,
	kubeInformer kubeinformers.SharedInformerFactory,
	kubeKyvernoInformer kubeinformers.SharedInformerFactory,
	kyvernoInformer kyvernoinformer.SharedInformerFactory,
	caInformer corev1informers.SecretInformer,
	tlsInformer corev1informers.SecretInformer,
	deploymentInformer appsv1informers.DeploymentInformer,
	kubeClient kubernetes.Interface,
	kyvernoClient versioned.Interface,
	dynamicClient dclient.Interface,
	certRenewer tls.CertRenewer,
	runtime runtimeutils.Runtime,
	servicePort int32,
	configuration config.Configuration,
	eventGenerator event.Interface,
	stateRecorder webhookcontroller.StateRecorder,
) ([]internal.Controller, func(context.Context) error, error) {
	var leaderControllers []internal.Controller
	if !disableCertManagerController {
		certManager := certmanager.NewController(
			caInformer,
			tlsInformer,
			certRenewer,
			caSecretName,
			tlsSecretName,
			config.KyvernoNamespace(),
		)
		leaderControllers = append(leaderControllers, internal.NewController(certmanager.ControllerName, certManager, certmanager.Workers))
	}
	webhookController := webhookcontroller.NewController(
		dynamicClient.Discovery(),
		kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations(),
		kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
		kubeClient.CoordinationV1().Leases(config.KyvernoNamespace()),
		kyvernoClient,
		kubeInformer.Admissionregistration().V1().MutatingWebhookConfigurations(),
		kubeInformer.Admissionregistration().V1().ValidatingWebhookConfigurations(),
		kyvernoInformer.Policies().V1beta1().ValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().GeneratingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedGeneratingPolicies(),
		kyvernoInformer.Policies().V1beta1().ImageValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedImageValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().MutatingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedMutatingPolicies(),
		deploymentInformer,
		caInformer,
		kubeKyvernoInformer.Coordination().V1().Leases(),
		kubeInformer.Rbac().V1().ClusterRoles(),
		serverIP,
		int32(webhookTimeout), //nolint:gosec
		servicePort,
		autoUpdateWebhooks,
		excludeBootstrapResources,
		admissionReports,
		runtime,
		configuration,
		caSecretName,
		stateRecorder,
	)
	exceptionWebhookController := genericwebhookcontroller.NewController(
		exceptionWebhookControllerName,
		kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
		kubeInformer.Admissionregistration().V1().ValidatingWebhookConfigurations(),
		caInformer,
		config.ExceptionValidatingWebhookConfigurationName,
		config.ExceptionValidatingWebhookServicePath,
		serverIP,
		servicePort,
		nil,
		[]admissionregistrationv1.RuleWithOperations{{
			Rule: deprecations.LegacyExceptionRule,
			Operations: []admissionregistrationv1.OperationType{
				admissionregistrationv1.Create,
				admissionregistrationv1.Update,
			},
		}},
		genericwebhookcontroller.Fail,
		genericwebhookcontroller.None,
		configuration,
		caSecretName,
		// This is one of the two legacy denial configurations pinned by decision 1 of the
		// #17708 design: no ConfigMap matchConditions, so a documented "skip this principal"
		// value cannot exempt anyone from the 1.20 legacy-write denial.
		genericwebhookcontroller.WithoutConfigMatchConditions(),
	)
	celExceptionWebhookController := genericwebhookcontroller.NewController(
		celExceptionWebhookControllerName,
		kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
		kubeInformer.Admissionregistration().V1().ValidatingWebhookConfigurations(),
		caInformer,
		config.CELExceptionValidatingWebhookConfigurationName,
		config.CELExceptionValidatingWebhookServicePath,
		serverIP,
		servicePort,
		nil,
		[]admissionregistrationv1.RuleWithOperations{{
			Rule: admissionregistrationv1.Rule{
				APIGroups:   []string{"policies.kyverno.io"},
				APIVersions: []string{"v1alpha1", "v1beta1", "v1"},
				Resources:   []string{"policyexceptions"},
			},
			Operations: []admissionregistrationv1.OperationType{
				admissionregistrationv1.Create,
				admissionregistrationv1.Update,
			},
		}},
		genericwebhookcontroller.Fail,
		genericwebhookcontroller.None,
		configuration,
		caSecretName,
		// exceptions owned by another controller, such as Kyverno Authz, must not be validated, or blocked, by Kyverno
		genericwebhookcontroller.WithMatchConditions(celpolicies.ExceptionEvaluationModeMatchCondition()),
	)
	gctxWebhookController := genericwebhookcontroller.NewController(
		gctxWebhookControllerName,
		kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
		kubeInformer.Admissionregistration().V1().ValidatingWebhookConfigurations(),
		caInformer,
		config.GlobalContextValidatingWebhookConfigurationName,
		config.GlobalContextValidatingWebhookServicePath,
		serverIP,
		servicePort,
		nil,
		[]admissionregistrationv1.RuleWithOperations{{
			Rule: admissionregistrationv1.Rule{
				APIGroups:   []string{"kyverno.io"},
				APIVersions: []string{"v2alpha1"},
				Resources:   []string{"globalcontextentries"},
			},
			Operations: []admissionregistrationv1.OperationType{
				admissionregistrationv1.Create,
				admissionregistrationv1.Update,
			},
		}},
		genericwebhookcontroller.Fail,
		genericwebhookcontroller.None,
		configuration,
		caSecretName,
	)
	policyStatusController := policystatuscontroller.NewController(
		dynamicClient,
		kyvernoClient,
		kyvernoInformer.Policies().V1beta1().ValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().ImageValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedImageValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().MutatingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedMutatingPolicies(),
		kyvernoInformer.Policies().V1beta1().GeneratingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedGeneratingPolicies(),
		reportsServiceAccountName,
		stateRecorder,
	)
	leaderControllers = append(leaderControllers, internal.NewController(webhookcontroller.ControllerName, webhookController, webhookcontroller.Workers))
	leaderControllers = append(leaderControllers, internal.NewController(exceptionWebhookControllerName, exceptionWebhookController, 1))
	leaderControllers = append(leaderControllers, internal.NewController(celExceptionWebhookControllerName, celExceptionWebhookController, 1))
	leaderControllers = append(leaderControllers, internal.NewController(gctxWebhookControllerName, gctxWebhookController, 1))
	leaderControllers = append(leaderControllers, internal.NewController(policystatuscontroller.ControllerName, policyStatusController, policystatuscontroller.Workers))
	if !toggle.EnableNamespacedPolicies.Enabled() {
		// no controller loads namespaced policies now, so their last status (usually ready) would stay as it was
		leaderControllers = append(leaderControllers, internal.NewController(
			policystatuscontroller.NamespacedDisabledMarkerName,
			policystatuscontroller.NewNamespacedDisabledMarker(kyvernoClient),
			1,
		))
	}

	vapsRegistered, _ := admissionpolicy.IsValidatingAdmissionPolicyRegistered(kubeClient)
	mapVersion, mapVersionErr := admissionpolicy.PreferredMutatingAdmissionPolicyVersion(kubeClient)
	mapsRegistered := mapVersionErr == nil
	if vapsRegistered || mapsRegistered {
		checker := checker.NewSelfChecker(kubeClient.AuthorizationV1().SelfSubjectAccessReviews())

		var vapInformer admissionregistrationv1informers.ValidatingAdmissionPolicyInformer
		var vapBindingInformer admissionregistrationv1informers.ValidatingAdmissionPolicyBindingInformer
		var mapV1Informer admissionregistrationv1informers.MutatingAdmissionPolicyInformer
		var mapBindingV1Informer admissionregistrationv1informers.MutatingAdmissionPolicyBindingInformer
		if vapsRegistered {
			vapInformer = kubeInformer.Admissionregistration().V1().ValidatingAdmissionPolicies()
			vapBindingInformer = kubeInformer.Admissionregistration().V1().ValidatingAdmissionPolicyBindings()
		}

		var mapBetaInformer admissionregistrationv1beta1informers.MutatingAdmissionPolicyInformer
		var mapBindingBetaInformer admissionregistrationv1beta1informers.MutatingAdmissionPolicyBindingInformer
		var mapAlphaInformer admissionregistrationv1alpha1informers.MutatingAdmissionPolicyInformer
		var mapBindingAlphaInformer admissionregistrationv1alpha1informers.MutatingAdmissionPolicyBindingInformer
		if mapsRegistered {
			switch mapVersion {
			case admissionpolicy.MutatingAdmissionPolicyVersionV1:
				logging.GlobalLogger().Info("Initializing MutatingAdmissionPolicy informers for v1")
				mapV1Informer = kubeInformer.Admissionregistration().V1().MutatingAdmissionPolicies()
				mapBindingV1Informer = kubeInformer.Admissionregistration().V1().MutatingAdmissionPolicyBindings()
			case admissionpolicy.MutatingAdmissionPolicyVersionV1beta1:
				logging.GlobalLogger().Info("Initializing MutatingAdmissionPolicy informers for v1beta1")
				mapBetaInformer = kubeInformer.Admissionregistration().V1beta1().MutatingAdmissionPolicies()
				mapBindingBetaInformer = kubeInformer.Admissionregistration().V1beta1().MutatingAdmissionPolicyBindings()
			case admissionpolicy.MutatingAdmissionPolicyVersionV1alpha1:
				logging.GlobalLogger().Info("Initializing MutatingAdmissionPolicy informers for v1alpha1")
				mapAlphaInformer = kubeInformer.Admissionregistration().V1alpha1().MutatingAdmissionPolicies()
				mapBindingAlphaInformer = kubeInformer.Admissionregistration().V1alpha1().MutatingAdmissionPolicyBindings()
			default:
				logging.GlobalLogger().Info("Skipping unsupported MutatingAdmissionPolicy informer version", "version", mapVersion)
			}
		} else {
			logging.GlobalLogger().V(2).Info("MutatingAdmissionPolicy API is not registered, skipping MAP informers", "error", mapVersionErr)
		}

		admissionpolicyController := admissionpolicygenerator.NewController(
			kubeClient,
			kyvernoClient,
			dynamicClient.Discovery(),
			kyvernoInformer.Policies().V1beta1().ValidatingPolicies(),
			kyvernoInformer.Policies().V1beta1().NamespacedValidatingPolicies(),
			kyvernoInformer.Policies().V1beta1().MutatingPolicies(),
			kyvernoInformer.Policies().V1beta1().NamespacedMutatingPolicies(),
			kyvernoInformer.Policies().V1beta1().PolicyExceptions(),
			vapInformer,
			vapBindingInformer,
			mapV1Informer,
			mapBindingV1Informer,
			mapBetaInformer,
			mapBindingBetaInformer,
			mapAlphaInformer,
			mapBindingAlphaInformer,
			eventGenerator,
			checker,
			internal.PolicyExceptionEnabled(),
			internal.ExceptionNamespace(),
		)
		leaderControllers = append(leaderControllers, internal.NewController(admissionpolicygenerator.ControllerName, admissionpolicyController, admissionpolicygenerator.Workers))
	}
	return leaderControllers, nil, nil
}

func main() {
	var (
		// TODO: this has been added to backward support command line arguments
		// will be removed in future and the configuration will be set only via configmaps
		serverIP                        string
		webhookTimeout                  int
		maxQueuedEvents                 int
		omitEvents                      string
		autoUpdateWebhooks              bool
		excludeBootstrapResources       bool
		webhookRegistrationTimeout      time.Duration
		admissionReports                bool
		dumpPayload                     bool
		enableDecisionTraces            bool
		servicePort                     int
		webhookServerHost               string
		webhookServerPort               int
		backgroundServiceAccountName    string
		reportsServiceAccountName       string
		maxAPICallResponseLength        int64
		apiCallTimeout                  time.Duration
		renewBefore                     time.Duration
		maxAdmissionReports             int
		maxGlobalContextEntries         int
		controllerRuntimeMetricsAddress string
		tlsKeyAlgorithm                 string
	)
	flagset := flag.NewFlagSet("kyverno", flag.ExitOnError)
	flagset.BoolVar(&dumpPayload, "dumpPayload", false, "Set this flag to activate/deactivate debug mode.")
	flagset.BoolVar(&enableDecisionTraces, "enableDecisionTraces", false, "Set this flag to 'true' to log a decision trace for every ValidatingPolicy, MutatingPolicy and ImageValidatingPolicy admission decision: which expressions ran and what they resolved to. FAIL and ERROR decisions are logged at verbosity 2, PASS and SKIP decisions at verbosity 3, and policies that did not apply to the resource at verbosity 4. This is a debug mode: every expression is evaluated a second time to explain it, and the trace contains values read from the admitted resource (no values that may come from a Secret are logged).")
	flagset.IntVar(&webhookTimeout, "webhookTimeout", webhookcontroller.DefaultWebhookTimeout, "Timeout for webhook configurations (number of seconds, integer).")
	flagset.IntVar(&maxQueuedEvents, "maxQueuedEvents", 1000, "Maximum events to be queued.")
	flagset.StringVar(&omitEvents, "omitEvents", "", "Set this flag to a comma sperated list of PolicyViolation, PolicyApplied, PolicyError, PolicySkipped to disable events, e.g. --omitEvents=PolicyApplied,PolicyViolation")
	flagset.StringVar(&serverIP, "serverIP", "", "IP address where Kyverno controller runs. Only required if out-of-cluster.")
	flagset.BoolVar(&autoUpdateWebhooks, "autoUpdateWebhooks", true, "Set this flag to 'false' to disable auto-configuration of the webhook.")
	flagset.BoolVar(&excludeBootstrapResources, "excludeBootstrapResources", false, "Set this flag to 'true' to exclude cluster bootstrap resources (Node, CertificateSigningRequest) from Fail resource webhooks, avoiding a webhook deadlock when the cluster restarts with no Kyverno pods running. Policies targeting these resources are not enforced while this is enabled.")
	flagset.DurationVar(&webhookRegistrationTimeout, "webhookRegistrationTimeout", 120*time.Second, "Timeout for webhook registration, e.g., 30s, 1m, 5m.")
	flagset.Func(toggle.ProtectManagedResourcesFlagName, toggle.ProtectManagedResourcesDescription, toggle.ProtectManagedResources.Parse)
	flagset.Func(toggle.ProtectGenerationLabelsFlagName, toggle.ProtectGenerationLabelsDescription, toggle.ProtectGenerationLabels.Parse)
	flagset.Func(toggle.ForceFailurePolicyIgnoreFlagName, toggle.ForceFailurePolicyIgnoreDescription, toggle.ForceFailurePolicyIgnore.Parse)
	flagset.Func(toggle.GenerateValidatingAdmissionPolicyFlagName, toggle.GenerateValidatingAdmissionPolicyDescription, toggle.GenerateValidatingAdmissionPolicy.Parse)
	flagset.Func(toggle.GenerateMutatingAdmissionPolicyFlagName, toggle.GenerateMutatingAdmissionPolicyDescription, toggle.GenerateMutatingAdmissionPolicy.Parse)
	flagset.Func(toggle.DumpMutatePatchesFlagName, toggle.DumpMutatePatchesDescription, toggle.DumpMutatePatches.Parse)
	flagset.Func(toggle.AllowHTTPInNamespacedPoliciesFlagName, toggle.AllowHTTPInNamespacedPoliciesDescription, toggle.AllowHTTPInNamespacedPolicies.Parse)
	flagset.Func(toggle.EnableMultiArchImageVerificationFlagName, toggle.EnableMultiArchImageVerificationDescription, toggle.EnableMultiArchImageVerification.Parse)
	flagset.Func(toggle.EnableNamespacedPoliciesFlagName, toggle.EnableNamespacedPoliciesDescription, toggle.EnableNamespacedPolicies.Parse)
	flagset.Func(toggle.HTTPBlocklistFlagName, toggle.HTTPBlocklistDescription, toggle.HTTPBlocklist.Parse)
	flagset.Func(toggle.HTTPAllowlistFlagName, toggle.HTTPAllowlistDescription, toggle.HTTPAllowlist.Parse)
	flagset.BoolVar(&admissionReports, "admissionReports", true, "Enable or disable admission reports.")
	flagset.IntVar(&servicePort, "servicePort", 443, "Port used by the Kyverno Service resource and for webhook configurations.")
	flagset.StringVar(&webhookServerHost, "webhookServerHost", "", "Host used by the webhook server. If not set, it will default to [::] for IPv6 or 0.0.0.0 for IPv4.")
	flagset.IntVar(&webhookServerPort, "webhookServerPort", 9443, "Port used by the webhook server.")
	flagset.StringVar(&backgroundServiceAccountName, "backgroundServiceAccountName", "", "Background controller service account name.")
	flagset.StringVar(&reportsServiceAccountName, "reportsServiceAccountName", "", "Reports controller service account name.")
	flagset.StringVar(&caSecretName, "caSecretName", "", "Name of the secret containing CA.")
	flagset.StringVar(&tlsSecretName, "tlsSecretName", "", "Name of the secret containing TLS pair.")
	flagset.BoolVar(&disableCertManagerController, "disableCertManagerController", false, "Disable the in-process certificate manager controller.")
	flagset.Int64Var(&maxAPICallResponseLength, "maxAPICallResponseLength", 10*1000*1000, "Configure the value of maximum allowed GET response size from API Calls")
	flagset.DurationVar(&apiCallTimeout, "apiCallTimeout", 30*time.Second, "Timeout for HTTP API calls made by policies. A value of 0 means no timeout.")
	flagset.DurationVar(&renewBefore, "renewBefore", 15*24*time.Hour, "The certificate renewal time before expiration")
	flagset.IntVar(&maxAdmissionReports, "maxAdmissionReports", 10000, "Maximum number of admission reports before we stop creating new ones")
	flagset.IntVar(&maxGlobalContextEntries, "maxGlobalContextEntries", 0, "Maximum number of entries in the global context store. When the limit is reached, new entries are rejected and retried. A value of 0 means unbounded.")
	flagset.StringVar(&controllerRuntimeMetricsAddress, "controllerRuntimeMetricsAddress", "", `Bind address for controller-runtime metrics server. It will be defaulted to ":8080" if unspecified. Set this to "0" to disable the metrics server.`)
	flagset.StringVar(&tlsKeyAlgorithm, "tlsKeyAlgorithm", "RSA", "Key algorithm for self-signed TLS certificates (RSA, ECDSA, Ed25519)")
	// config
	appConfig := internal.NewConfiguration(
		internal.WithProfiling(),
		internal.WithTracing(),
		internal.WithMetrics(),
		internal.WithKubeconfig(),
		internal.WithPolicyExceptions(),
		internal.WithConfigMapCaching(),
		internal.WithDeferredLoading(),
		internal.WithCosign(),
		internal.WithRegistryClient(),
		internal.WithImageVerifyCache(),
		internal.WithImageDataCache(),
		internal.WithLeaderElection(),
		internal.WithKyvernoClient(),
		internal.WithDynamicClient(),
		internal.WithKyvernoDynamicClient(),
		internal.WithEventsClient(),
		internal.WithApiServerClient(),
		internal.WithMetadataClient(),
		internal.WithFlagSets(flagset),
		internal.WithReporting(),
		internal.WithRestConfig(),
	)

	// parse flags
	internal.ParseFlags(appConfig)
	apicall.SetScopedTokenClientTimeout(apiCallTimeout)
	// Validate HTTP blocklist/allowlist flags at startup (fail-fast).
	if err := celcompiler.ValidateHTTPFlags(); err != nil {
		fmt.Fprintf(os.Stderr, "invalid HTTP flag configuration: %v\n", err)
		os.Exit(1)
	}
	// Validate the webhook timeout flag: Kubernetes requires 1 <= TimeoutSeconds <= 30.
	if webhookTimeout < 1 {
		fmt.Fprintf(os.Stderr, "invalid webhookTimeout flag: %d (must be >= 1, default %d)\n", webhookTimeout, webhookcontroller.DefaultWebhookTimeout)
		os.Exit(1)
	}
	if webhookTimeout > 30 {
		fmt.Fprintf(os.Stderr, "invalid webhookTimeout flag: %d (must be <= 30, max %d)\n", webhookTimeout, 30)
		os.Exit(1)
	}
	var wg wait.Group
	func() {
		// setup
		signalCtx, setup, sdown := internal.Setup(appConfig, "kyverno-admission-controller", false)
		defer sdown()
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
		// check if mutating admission policies are registered in the API server
		generateMutatingAdmissionPolicy := toggle.FromContext(context.TODO()).GenerateMutatingAdmissionPolicy()
		if generateMutatingAdmissionPolicy {
			registered, err := admissionpolicy.IsMutatingAdmissionPolicyRegistered(setup.KubeClient)
			if !registered {
				setup.Logger.Error(err, "MutatingAdmissionPolicies isn't supported in the API server")
				os.Exit(1)
			}
		}

		caSecret := informers.NewSecretInformer(setup.KubeClient, config.KyvernoNamespace(), caSecretName, setup.ResyncPeriod)
		tlsSecret := informers.NewSecretInformer(setup.KubeClient, config.KyvernoNamespace(), tlsSecretName, setup.ResyncPeriod)
		kyvernoDeployment := informers.NewDeploymentInformer(setup.KubeClient, config.KyvernoNamespace(), config.KyvernoDeploymentName(), setup.ResyncPeriod)
		if !informers.StartInformersAndWaitForCacheSync(signalCtx, setup.Logger, caSecret, tlsSecret, kyvernoDeployment) {
			setup.Logger.Error(errors.New("failed to wait for cache sync"), "failed to wait for cache sync")
			os.Exit(1)
		}
		// show version
		showWarnings(signalCtx, setup.Logger)
		// THIS IS AN UGLY FIX
		// ELSE KYAML IS NOT THREAD SAFE
		kyamlopenapi.Schema()
		// informer factories
		kubeInformer := kubeinformers.NewSharedInformerFactory(setup.KubeClient, setup.ResyncPeriod)
		kubeKyvernoInformer := kubeinformers.NewSharedInformerFactoryWithOptions(setup.KubeClient, setup.ResyncPeriod, kubeinformers.WithNamespace(config.KyvernoNamespace()))
		kyvernoInformer := internal.NewKyvernoInformerFactory(setup.KyvernoClient, setup.ResyncPeriod)
		informerHealth := health.NewTracker(setup.Logger.WithName("informer-health"), clock.RealClock{})
		registerAdmissionInformers(kyvernoInformer, setup.KyvernoClient, informerHealth)
		certRenewer := tls.NewCertRenewer(
			setup.KubeClient.CoreV1().Secrets(config.KyvernoNamespace()),
			tls.CertRenewalInterval,
			tls.CAValidityDuration,
			tls.TLSValidityDuration,
			renewBefore,
			serverIP,
			config.KyvernoServiceName(),
			config.DnsNames(config.KyvernoServiceName(), config.KyvernoNamespace()),
			config.KyvernoNamespace(),
			caSecretName,
			tlsSecretName,
			keyAlgorithm,
		).WithCAPublishedCheck(tls.WebhookCAPublished(
			setup.KubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
			setup.KubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations(),
			serverIP,
			config.KyvernoNamespace(),
			config.KyvernoServiceName(),
		))
		notifyChan := make(chan string)
		stateRecorder := webhookcontroller.NewStateRecorder(notifyChan)
		eventGenerator := event.NewEventGenerator(
			setup.EventsClient,
			logging.WithName("EventGenerator"),
			maxQueuedEvents,
			setup.Configuration,
			strings.Split(omitEvents, ",")...,
		)
		gcstore := store.New(maxGlobalContextEntries)
		restMapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(setup.KubeClient.Discovery()))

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
				true,
				setup.Jp,
			),
			globalcontextcontroller.Workers,
		)
		eventController := internal.NewController(
			event.ControllerName,
			eventGenerator,
			event.Workers,
		)
		updaterequestmetricscontroller.NewController(
			kyvernoInformer.Kyverno().V2().UpdateRequests(),
		)
		// Registers the PolicyException lister before the informer start below; skipped if the CRD is absent.
		if internal.PolicyExceptionEnabled() && !internal.MetricsExportDisabled() {
			policyexceptionmetricscontroller.NewController(
				setup.KubeClient.Discovery(),
				kyvernoInformer.Policies().V1beta1().PolicyExceptions(),
				func(ns string) bool { return metrics.GetManager().Config().CheckNamespace(ns) },
			)
		}
		// Policy inventory and readiness gauges; registers the policy informers before the informer start below.
		// DeletingPolicies are reported by the cleanup-controller instead, this controller has no permission to watch them.
		if !internal.MetricsExportDisabled() {
			policies := kyvernoInformer.Policies().V1beta1()
			policyinfometricscontroller.NewController(
				setup.KubeClient.Discovery(),
				policyinfometricscontroller.Informers{
					"validatingpolicies":                policies.ValidatingPolicies().Informer,
					"namespacedvalidatingpolicies":      policies.NamespacedValidatingPolicies().Informer,
					"imagevalidatingpolicies":           policies.ImageValidatingPolicies().Informer,
					"namespacedimagevalidatingpolicies": policies.NamespacedImageValidatingPolicies().Informer,
					"mutatingpolicies":                  policies.MutatingPolicies().Informer,
					"namespacedmutatingpolicies":        policies.NamespacedMutatingPolicies().Informer,
					"generatingpolicies":                policies.GeneratingPolicies().Informer,
					"namespacedgeneratingpolicies":      policies.NamespacedGeneratingPolicies().Informer,
				},
				func(ns string) bool { return metrics.GetManager().Config().CheckNamespace(ns) },
			)
		}
		// kyverno_legacy_policies_total gauge: ClusterPolicy, Policy, and legacy
		// PolicyException, read from metadata-only lists refreshed every 30s.
		// CleanupPolicy and ClusterCleanupPolicy are gauged by the
		// cleanup-controller instead. Not constructed at all when metrics export is
		// disabled, so there's no refresh loop to generate the metadata List traffic.
		var legacyPolicyController internal.Controller
		if !internal.MetricsExportDisabled() {
			legacyPolicyController = internal.NewController(
				legacypolicymetricscontroller.ControllerName,
				legacypolicymetricscontroller.NewController(
					metrics.GetLegacyPolicyMetrics(),
					"kyverno.io",
					deprecations.MetadataKindCounters(setup.MetadataClient, "ClusterPolicy", "Policy", "PolicyException"),
				),
				legacypolicymetricscontroller.Workers,
			)
		}
		runtime := runtimeutils.NewRuntime(
			setup.Logger.WithName("runtime-checks"),
			serverIP,
			kubeKyvernoInformer.Apps().V1().Deployments(),
			certRenewer,
			informerHealth.Ready,
		)
		// start informers and wait for cache sync
		if !internal.StartInformersAndWaitForCacheSync(signalCtx, setup.Logger, kyvernoInformer, kubeInformer, kubeKyvernoInformer) {
			setup.Logger.Error(errors.New("failed to wait for cache sync"), "failed to wait for cache sync")
			os.Exit(1)
		}
		// setup leader election
		le, err := leaderelection.New(
			setup.Logger.WithName("leader-election"),
			"kyverno",
			config.KyvernoNamespace(),
			setup.LeaderElectionClient,
			config.KyvernoPodName(),
			internal.LeaderElectionRetryPeriod(),
			func(ctx context.Context) {
				logger := setup.Logger.WithName("leader")
				// create leader controllers
				// NOTE: We intentionally reuse the outer-scope informer factories (kubeInformer, kyvernoInformer)
				// rather than creating new ones here. This ensures webhook handlers and webhook controller
				// share the same informer caches, preventing split-brain policy enforcement gaps.
				// Controllers still stop on leadership loss because they use ctx (leader context).
				leaderControllers, warmup, err := createrLeaderControllers(
					admissionReports,
					serverIP,
					reportsServiceAccountName,
					webhookTimeout,
					autoUpdateWebhooks,
					excludeBootstrapResources,
					kubeInformer,
					kubeKyvernoInformer,
					kyvernoInformer,
					caSecret,
					tlsSecret,
					kyvernoDeployment,
					setup.KubeClient,
					setup.KyvernoClient,
					setup.KyvernoDynamicClient,
					certRenewer,
					runtime,
					int32(servicePort), //nolint:gosec
					setup.Configuration,
					eventGenerator,
					stateRecorder,
				)
				if err != nil {
					logger.Error(err, "failed to create leader controllers")
					os.Exit(1)
				}
				// Ensure informers are synced before starting leader controllers.
				// Informers were already started earlier, but this ensures any newly registered
				// handlers from leader controller creation have received initial data.
				// Note: Informers remain running after leadership loss (shared with webhook handlers);
				// only controllers stop because they use ctx (leader context).
				if !internal.StartInformersAndWaitForCacheSync(ctx, logger, kyvernoInformer, kubeInformer, kubeKyvernoInformer) {
					logger.Error(errors.New("failed to wait for cache sync"), "failed to wait for cache sync")
					os.Exit(1)
				}
				if warmup != nil {
					if err := warmup(ctx); err != nil {
						logger.Error(err, "failed to run warmup")
						os.Exit(1)
					}
				}
				// start leader controllers
				var wg wait.Group
				for _, controller := range leaderControllers {
					controller.Run(ctx, logger.WithName("controllers"), &wg)
				}
				// wait all controllers shut down
				wg.Wait()
			},
			nil,
		)
		if err != nil {
			setup.Logger.Error(err, "failed to initialize leader election")
			os.Exit(1)
		}
		urGenerator := generator.NewUpdateRequestGenerator(setup.Configuration, kyvernoInformer.Kyverno().V2().UpdateRequests().Lister())
		// create webhooks server
		urgen := webhookgenerate.NewGenerator(
			setup.KyvernoClient,
			kyvernoInformer.Kyverno().V2().UpdateRequests(),
			urGenerator,
		)
		policyHandlers := webhookspolicy.NewHandlers(
			setup.KyvernoDynamicClient,
			setup.RegistrySecretLister,
			backgroundServiceAccountName,
			reportsServiceAccountName,
		)

		contextProvider, err := libs.NewContextProvider(
			setup.KyvernoDynamicClient,
			setup.RegistrySecretLister,
			gcstore,
			restMapper,
			false,
		)
		if err != nil {
			setup.Logger.Error(err, "failed to create cel context provider")
			os.Exit(1)
		}

		nsLister := kubeInformer.Core().V1().Namespaces().Lister()
		nsResolver := celengine.NewNamespaceResolver(setup.Logger.WithName("ns-resolver"), nsLister, setup.KubeClient)

		var vpolEngine vpolengine.Engine
		var ivpolEngine ivpolengine.Engine
		var mpolEngine mpolengine.Engine
		{
			// create a controller manager
			scheme := kruntime.NewScheme()
			if err := policiesv1beta1.Install(scheme); err != nil {
				setup.Logger.Error(err, "failed to initialize scheme")
				os.Exit(1)
			}
			mgr, err := ctrl.NewManager(setup.RestConfig, ctrl.Options{
				Scheme: scheme,
				Cache:  ctrlcache.Options{NewInformer: informerHealth.NewInformer},
				Metrics: server.Options{
					BindAddress: controllerRuntimeMetricsAddress,
				},
			})
			if err != nil {
				setup.Logger.Error(err, "failed to construct manager")
				os.Exit(1)
			}
			// The vpol/ivpol/mpol reconcilers below register their PolicyException watch
			// on this manager's cache and cache compiled results between triggering events.
			// Sourcing the exception list from the same manager cache (rather than a
			// separately synced informer) avoids a race where the reconcile triggered by
			// the watch reads a lister that hasn't caught up yet, compiles the policy
			// without the exception, and never gets retried.
			celExceptionLister := celengine.NewManagerPolicyExceptionLister(mgr.GetClient(), internal.ExceptionNamespace())
			// create compiler
			// with --enableDecisionTraces the policies are compiled for tracing, and the vpol, mpol and
			// ivpol handlers log the trace of every decision
			// the image verification CEL functions use the registry secrets and share the
			// verification cache with ImageValidatingPolicy
			compiler := vpolcompiler.NewCompilerWithTrace(
				enableDecisionTraces,
				vpolcompiler.WithImageVerification(setup.RegistrySecretLister, setup.ImageVerifyCacheClient),
			)
			// create vpolProvider
			vpolProvider, err := vpolengine.NewKubeProvider(
				compiler,
				mgr,
				celExceptionLister,
				internal.PolicyExceptionEnabled(),
				vpolengine.WithPolicyCachedCondition(),
			)
			if err != nil {
				setup.Logger.Error(err, "failed to create vpol provider")
				os.Exit(1)
			}
			ivpolProvider, err := ivpolengine.NewKubeProvider(iveval.NewCompilerWithTrace(setup.RegistrySecretLister, enableDecisionTraces), mgr, celExceptionLister, internal.PolicyExceptionEnabled())
			if err != nil {
				setup.Logger.Error(err, "failed to create ivpol provider")
				os.Exit(1)
			}
			mpolcompiler := mpolcompiler.NewCompilerWithTrace(enableDecisionTraces)
			mpolProvider, typeConverter, err := mpolengine.NewKubeProvider(signalCtx, mpolcompiler, contextProvider, mgr, setup.KubeClient.Discovery().OpenAPIV3(), celExceptionLister, internal.PolicyExceptionEnabled(), mpolengine.WithPolicyCachedCondition())
			if err != nil {
				setup.Logger.Error(err, "failed to create mpol provider")
				os.Exit(1)
			}
			// create a cancellable context
			ctx, cancel := context.WithCancel(signalCtx)
			// start manager
			wg.StartWithContext(ctx, func(ctx context.Context) {
				// cancel context at the end
				defer cancel()
				if err := mgr.Start(ctx); err != nil {
					setup.Logger.Error(err, "failed to start manager")
					os.Exit(1)
				}
			})
			if !mgr.GetCache().WaitForCacheSync(ctx) {
				defer cancel()
				setup.Logger.Error(err, "failed to create policy provider")
				os.Exit(1)
			}
			// Compile all pre-existing CEL policies before the webhook server starts serving.
			// WaitForCacheSync only guarantees the raw objects are in the cache, not that the
			// reconcile workqueues have compiled them, so without this admission requests
			// arriving right after startup would not be checked against these policies.
			if err := vpolProvider.WarmUp(ctx); err != nil {
				setup.Logger.Error(err, "failed to warm up vpol provider")
				os.Exit(1)
			}
			if err := ivpolProvider.WarmUp(ctx); err != nil {
				setup.Logger.Error(err, "failed to warm up ivpol provider")
				os.Exit(1)
			}
			if err := mpolProvider.WarmUp(ctx); err != nil {
				setup.Logger.Error(err, "failed to warm up mpol provider")
				os.Exit(1)
			}
			vpolEngine = vpolengine.NewMetricWrapper(vpolengine.NewEngine(
				vpolProvider,
				nsResolver,
				matching.NewMatcher(),
			), metrics.AdmissionRequest)

			ivpolEngine = ivpolengine.NewMetricWrapper(ivpolengine.NewEngine(
				ivpolProvider,
				nsResolver,
				matching.NewMatcher(),
				setup.RegistrySecretLister,
				setup.ImageVerifyCacheClient,
				setup.Configuration,
			), metrics.AdmissionRequest)
			mpolEngine = mpolengine.NewMetricWrapper(mpolengine.NewEngine(
				mpolProvider,
				nsResolver,
				matching.NewMatcher(),
				typeConverter,
				contextProvider,
			), metrics.AdmissionRequest)
		}
		if admissionReports {
			ephrCounterFunc := func(c breaker.Counter) func(context.Context) bool {
				return func(context.Context) bool {
					count, isRunning := c.Count()
					if !isRunning {
						return true
					}
					return count > maxAdmissionReports
				}
			}

			ephrs, err := breaker.StartAdmissionReportsCounter(signalCtx, setup.MetadataClient)
			if err != nil {
				go func() {
					for {
						ephrs, err := breaker.StartAdmissionReportsCounter(signalCtx, setup.MetadataClient)
						if err != nil {
							setup.Logger.Error(err, "failed to start admission reports watcher, retrying...")
							time.Sleep(2 * time.Second)
							continue
						}
						breaker.SetReportsBreaker(breaker.NewBreaker("admission reports", ephrCounterFunc(ephrs)))
						return
					}
				}()
				// create a temporary fake breaker until the retrying goroutine succeeds
				breaker.SetReportsBreaker(breaker.NewBreaker("admission reports", func(context.Context) bool {
					return true
				}))
				// no error has occurred, create a normal breaker
			} else {
				breaker.SetReportsBreaker(breaker.NewBreaker("admission reports", ephrCounterFunc(ephrs)))
			}
			// admission reports are disabled, create a fake breaker by default
		} else {
			breaker.SetReportsBreaker(breaker.NewBreaker("admission reports", func(context.Context) bool {
				return true
			}))
		}

		voplHandlers := vpol.New(
			vpolEngine,
			contextProvider,
			setup.KyvernoClient,
			admissionReports,
			eventGenerator,
		)
		ivpolHandlers := ivpol.New(
			ivpolEngine,
			contextProvider,
			setup.KyvernoClient,
			admissionReports,
			eventGenerator,
		)
		gpolHandlers := gpol.New(urgen, kyvernoInformer.Policies().V1beta1().GeneratingPolicies().Lister(), kyvernoInformer.Policies().V1beta1().NamespacedGeneratingPolicies().Lister(), backgroundServiceAccountName)
		mpolHandlers := mpol.New(contextProvider, mpolEngine, setup.KyvernoClient, setup.ReportingConfiguration, urgen, backgroundServiceAccountName, eventGenerator)
		celExceptionHandlers := webhookscelexception.NewHandlers(exception.ValidationOptions{
			Enabled:   internal.PolicyExceptionEnabled(),
			Namespace: internal.ExceptionNamespace(),
		})
		globalContextHandlers := webhooksglobalcontext.NewHandlers()
		server := webhooks.NewServer(
			signalCtx,
			webhooks.PolicyHandlers{
				Mutation:   webhooks.HandlerFunc(policyHandlers.Mutate),
				Validation: webhooks.HandlerFunc(policyHandlers.Validate),
			},
			webhooks.ResourceHandlers{
				ImageVerificationPoliciesMutation:           webhooks.HandlerFunc(ivpolHandlers.MutateClustered),
				NamespacedImageVerificationPoliciesMutation: webhooks.HandlerFunc(ivpolHandlers.MutateNamespaced),
				MutatingPolicies:                            webhooks.HandlerFunc(mpolHandlers.MutateClustered),
				NamespacedMutatingPolicies:                  webhooks.HandlerFunc(mpolHandlers.MutateNamespaced),
				ValidatingPolicies:                          webhooks.HandlerFunc(voplHandlers.ValidateClustered),
				NamespacedValidatingPolicies:                webhooks.HandlerFunc(voplHandlers.ValidateNamespaced),
				ImageVerificationPolicies:                   webhooks.HandlerFunc(ivpolHandlers.ValidateClustered),
				NamespacedImageVerificationPolicies:         webhooks.HandlerFunc(ivpolHandlers.ValidateNamespaced),
				GeneratingPolicies:                          webhooks.HandlerFunc(gpolHandlers.Generate),
				NamespacedGeneratingPolicies:                webhooks.HandlerFunc(gpolHandlers.GenerateNamespaced),
			},
			// Legacy kyverno.io PolicyException writes are denied one layer up by
			// handlers.WithLegacyPolicyDenial(); this inner handler only ever sees
			// requests already allowed through (DELETE, finalizer-removal UPDATE), so it
			// is success-only, same shape as policyHandlers.Mutate.
			webhooks.ExceptionHandlers{
				Validation: webhooks.HandlerFunc(func(_ context.Context, _ logr.Logger, request handlers.AdmissionRequest, _ string, _ time.Time) admissionv1.AdmissionResponse {
					return admissionutils.ResponseSuccess(request.UID)
				}),
			},
			webhooks.CELExceptionHandlers{
				Validation: webhooks.HandlerFunc(celExceptionHandlers.Validate),
			},
			webhooks.GlobalContextHandlers{
				Validation: webhooks.HandlerFunc(globalContextHandlers.Validate),
			},
			setup.Configuration,
			setup.MetricsManager,
			webhooks.DebugModeOptions{
				DumpPayload: dumpPayload,
			},
			func() ([]byte, []byte, error) {
				secret, err := tlsSecret.Lister().Secrets(config.KyvernoNamespace()).Get(tlsSecretName)
				if err != nil {
					return nil, nil, err
				}
				return secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey], nil
			},
			setup.KubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations(),
			setup.KubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
			setup.KubeClient.CoordinationV1().Leases(config.KyvernoNamespace()),
			runtime,
			kubeInformer.Rbac().V1().RoleBindings().Lister(),
			kubeInformer.Rbac().V1().ClusterRoleBindings().Lister(),
			setup.KyvernoDynamicClient.Discovery(),
			webhookServerHost,
			int32(webhookServerPort), //nolint:gosec
			backgroundServiceAccountName,
		)
		// start informers and wait for cache sync
		// we need to call start again because we potentially registered new informers
		if !internal.StartInformersAndWaitForCacheSync(signalCtx, setup.Logger, kyvernoInformer, kubeInformer, kubeKyvernoInformer) {
			setup.Logger.Error(errors.New("failed to wait for cache sync"), "failed to wait for cache sync")
			os.Exit(1)
		}
		// start webhooks server
		server.Run()
		defer server.Stop()
		// start non leader controllers
		eventController.Run(signalCtx, setup.Logger, &wg)
		gceController.Run(signalCtx, setup.Logger, &wg)
		if legacyPolicyController != nil {
			legacyPolicyController.Run(signalCtx, setup.Logger, &wg)
		}
		// start leader election
		le.Run(signalCtx)
	}()
	// wait for everything to shut down and exit
	wg.Wait()
}
