package webhooks

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/julienschmidt/httprouter"
	"github.com/kyverno/kyverno/api/kyverno"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/logging"
	"github.com/kyverno/kyverno/pkg/metrics"
	"github.com/kyverno/kyverno/pkg/toggle"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	runtimeutils "github.com/kyverno/kyverno/pkg/utils/runtime"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	rbacv1listers "k8s.io/client-go/listers/rbac/v1"
)

type Server interface {
	// Run TLS server in separate thread and returns control immediately
	Run()
	// Stop TLS server and returns control after the server is shut down
	Stop()
}

type server struct {
	server      *http.Server
	runtime     runtimeutils.Runtime
	mwcClient   controllerutils.DeleteCollectionClient
	vwcClient   controllerutils.DeleteCollectionClient
	leaseClient controllerutils.DeleteClient
}

type TlsProvider func() ([]byte, []byte, error)

// NewServer creates new instance of server accordingly to given configuration
func NewServer(
	ctx context.Context,
	policyHandlers PolicyHandlers,
	resourceHandlers ResourceHandlers,
	exceptionHandlers ExceptionHandlers,
	celExceptionHandlers CELExceptionHandlers,
	globalContextHandlers GlobalContextHandlers,
	configuration config.Configuration,
	metricsConfig metrics.MetricsConfigManager,
	debugModeOpts DebugModeOptions,
	tlsProvider TlsProvider,
	mwcClient controllerutils.DeleteCollectionClient,
	vwcClient controllerutils.DeleteCollectionClient,
	leaseClient controllerutils.DeleteClient,
	runtime runtimeutils.Runtime,
	rbLister rbacv1listers.RoleBindingLister,
	crbLister rbacv1listers.ClusterRoleBindingLister,
	discovery dclient.IDiscovery,
	webhookServerHost string,
	webhookServerPort int32,
	backgroundServiceAccountName string,
) Server {
	controllerUsernames := []string{config.KyvernoUserName(config.KyvernoServiceAccountName()), backgroundServiceAccountName}
	mux := httprouter.New()
	resourceLogger := logger.WithName("resource")
	policyLogger := logger.WithName("policy")
	exceptionLogger := logger.WithName("exception")
	celExceptionLogger := logger.WithName("cel-exception")
	globalContextLogger := logger.WithName("globalcontext")
	verifyLogger := logger.WithName("verify")
	vpolLogger := logger.WithName("vpol")
	ivpolLogger := logger.WithName("ivpol")
	mpolLogger := logger.WithName("mpol")
	// This endpoint validates metadata only, including targets outside policy trigger scope.
	metadataHandler := handlers.AdmissionHandler(func(_ context.Context, _ logr.Logger, request handlers.AdmissionRequest, _ time.Time) handlers.AdmissionResponse {
		return handlers.AdmissionResponse{UID: request.UID, Allowed: true}
	})
	mux.HandlerFunc(
		"POST",
		config.GenerationLabelProtectionWebhookServicePath,
		metadataHandler.
			WithGenerateLabelProtection(configuration, controllerUsernames...).
			WithMetrics(resourceLogger, metrics.WebhookValidating).
			WithAdmission(resourceLogger.WithName("generation-labels")).
			ToHandlerFunc("GENERATION-LABELS"),
	)
	mux.HandlerFunc(
		"POST",
		"/mpol/*policies",
		handlerFunc("MUTATE", resourceHandlers.MutatingPolicies, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookMutating).
			WithTopLevelGVK(discovery).
			WithAdmission(mpolLogger.WithName("mutate")).
			ToHandlerFunc("MPOL"),
	)
	mux.HandlerFunc(
		"POST",
		"/nmpol/*policies",
		handlerFunc("MUTATE", resourceHandlers.NamespacedMutatingPolicies, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookMutating).
			WithTopLevelGVK(discovery).
			WithAdmission(mpolLogger.WithName("mutate")).
			ToHandlerFunc("NMPOL"),
	)
	mux.HandlerFunc(
		"POST",
		"/mpol-existing/*policies",
		handlerFunc("VALIDATE", resourceHandlers.MutatingPoliciesValidation, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookValidating).
			WithTopLevelGVK(discovery).
			WithAdmission(mpolLogger.WithName("validate-existing")).
			ToHandlerFunc("MPOL-EXISTING"),
	)
	mux.HandlerFunc(
		"POST",
		"/nmpol-existing/*policies",
		handlerFunc("VALIDATE", resourceHandlers.NamespacedMutatingPoliciesValidation, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookValidating).
			WithTopLevelGVK(discovery).
			WithAdmission(mpolLogger.WithName("validate-existing")).
			ToHandlerFunc("NMPOL-EXISTING"),
	)
	// new vpol and ivpol handlers
	mux.HandlerFunc(
		"POST",
		"/vpol/*policies",
		handlerFunc("VALIDATE", resourceHandlers.ValidatingPolicies, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookValidating).
			WithTopLevelGVK(discovery).
			WithAdmission(vpolLogger.WithName("validate")).
			ToHandlerFunc("VPOL"),
	)
	mux.HandlerFunc(
		"POST",
		"/nvpol/*policies",
		handlerFunc("VALIDATE", resourceHandlers.NamespacedValidatingPolicies, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookValidating).
			WithTopLevelGVK(discovery).
			WithAdmission(vpolLogger.WithName("validate")).
			ToHandlerFunc("NVPOL"),
	)
	mux.HandlerFunc(
		"POST",
		"/ivpol/validate/*policies",
		handlerFunc("IVPOL-VALIDATE", resourceHandlers.ImageVerificationPolicies, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookValidating).
			WithTopLevelGVK(discovery).
			WithAdmission(ivpolLogger.WithName("validate")).
			ToHandlerFunc("IVPOL"),
	)
	mux.HandlerFunc(
		"POST",
		"/ivpol/mutate/*policies",
		handlerFunc("IVPOL-MUTATE", resourceHandlers.ImageVerificationPoliciesMutation, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithOperationFilter(admissionv1.Create, admissionv1.Update, admissionv1.Connect).
			WithMetrics(resourceLogger, metrics.WebhookMutating).
			WithTopLevelGVK(discovery).
			WithAdmission(resourceLogger.WithName("mutate")).
			ToHandlerFunc("IVPOL"),
	)
	// NamespacedImageValidatingPolicy shares the image-verification handlers with the cluster-scoped
	// ImageValidatingPolicy; the webhook controller registers them under /nivpol (see controller.go),
	// so the server must serve those paths too, otherwise the admission call gets a 404.
	mux.HandlerFunc(
		"POST",
		"/nivpol/validate/*policies",
		handlerFunc("NIVPOL-VALIDATE", resourceHandlers.NamespacedImageVerificationPolicies, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookValidating).
			WithTopLevelGVK(discovery).
			WithAdmission(ivpolLogger.WithName("validate")).
			ToHandlerFunc("NIVPOL"),
	)
	mux.HandlerFunc(
		"POST",
		"/nivpol/mutate/*policies",
		handlerFunc("NIVPOL-MUTATE", resourceHandlers.NamespacedImageVerificationPoliciesMutation, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithOperationFilter(admissionv1.Create, admissionv1.Update, admissionv1.Connect).
			WithMetrics(resourceLogger, metrics.WebhookMutating).
			WithTopLevelGVK(discovery).
			WithAdmission(ivpolLogger.WithName("mutate")).
			ToHandlerFunc("NIVPOL"),
	)
	mux.HandlerFunc(
		"POST",
		"/gpol/*policies",
		handlerFunc("GENERATE", resourceHandlers.GeneratingPolicies, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookValidating).
			WithTopLevelGVK(discovery).
			WithAdmission(resourceLogger.WithName("generate")).
			ToHandlerFunc("GPOL"),
	)
	mux.HandlerFunc(
		"POST",
		"/ngpol/*policies",
		handlerFunc("GENERATE", resourceHandlers.NamespacedGeneratingPolicies, "").
			WithFilter(configuration).
			WithProtection(toggle.FromContext(ctx).ProtectManagedResources()).
			WithDump(debugModeOpts.DumpPayload).
			WithRoles(rbLister, crbLister).
			WithMetrics(resourceLogger, metrics.WebhookValidating).
			WithTopLevelGVK(discovery).
			WithAdmission(resourceLogger.WithName("generate")).
			ToHandlerFunc("NGPOL"),
	)
	mux.HandlerFunc(
		"POST",
		config.PolicyMutatingWebhookServicePath,
		handlerFunc("MUTATE", policyHandlers.Mutation, "").
			WithDump(debugModeOpts.DumpPayload).
			WithMetrics(policyLogger, metrics.WebhookMutating).
			WithAdmission(policyLogger.WithName("mutate")).
			ToHandlerFunc("MUTATE"),
	)
	mux.HandlerFunc(
		"POST",
		config.PolicyValidatingWebhookServicePath,
		handlerFunc("VALIDATE", policyHandlers.Validation, "").
			WithDump(debugModeOpts.DumpPayload).
			WithNamespacedPolicyDenial(ctx).
			WithSubResourceFilter().
			WithLegacyPolicyDenial().
			WithMetrics(policyLogger, metrics.WebhookValidating).
			WithAdmission(policyLogger.WithName("validate")).
			ToHandlerFunc("VALIDATE"),
	)
	mux.HandlerFunc(
		"POST",
		config.ExceptionValidatingWebhookServicePath,
		handlerFunc("VALIDATE", exceptionHandlers.Validation, "").
			WithDump(debugModeOpts.DumpPayload).
			WithSubResourceFilter().
			WithLegacyPolicyDenial().
			WithMetrics(exceptionLogger, metrics.WebhookValidating).
			WithAdmission(exceptionLogger.WithName("validate")).
			ToHandlerFunc("VALIDATE"),
	)
	mux.HandlerFunc(
		"POST",
		config.CELExceptionValidatingWebhookServicePath,
		handlerFunc("VALIDATE", celExceptionHandlers.Validation, "").
			WithDump(debugModeOpts.DumpPayload).
			WithSubResourceFilter().
			WithMetrics(celExceptionLogger, metrics.WebhookValidating).
			WithAdmission(celExceptionLogger.WithName("validate")).
			ToHandlerFunc("VALIDATE"),
	)
	mux.HandlerFunc(
		"POST",
		config.GlobalContextValidatingWebhookServicePath,
		handlerFunc("VALIDATE", globalContextHandlers.Validation, "").
			WithDump(debugModeOpts.DumpPayload).
			WithSubResourceFilter().
			WithMetrics(globalContextLogger, metrics.WebhookValidating).
			WithAdmission(globalContextLogger.WithName("validate")).
			ToHandlerFunc("VALIDATE"),
	)
	mux.HandlerFunc(
		"POST",
		config.VerifyMutatingWebhookServicePath,
		handlers.FromAdmissionFunc("VERIFY", handlers.Verify).
			WithAdmission(verifyLogger.WithName("mutate")).
			ToHandlerFunc("VERIFY"),
	)
	// 1.20 upgrade compatibility for webhook configurations persisted by 1.19: the legacy resource
	// admission path was removed (#17710), but a webhook configuration a 1.19 cluster registered (or
	// one an operator manages themselves with autoUpdateWebhooks=false) may still point at these
	// paths with failurePolicy: Fail. Answering 404 there would turn every matching request into a
	// cluster-wide denial; legacy kyverno.io policies are no longer executed regardless, so "allow" is
	// the correct answer, not "deny". Remove in 1.21 along with #17718.
	registerLegacyCompatRoutes(mux, resourceLogger.WithName("legacy-compat"))
	mux.HandlerFunc("GET", config.LivenessServicePath, handlers.Probe(runtime.IsLive))
	mux.HandlerFunc("GET", config.ReadinessServicePath, handlers.Probe(runtime.IsReady))
	return &server{
		server: &http.Server{
			Addr: fmt.Sprintf("[%s]:%d", webhookServerHost, webhookServerPort),
			TLSConfig: &tls.Config{
				GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
					certPem, keyPem, err := tlsProvider()
					if err != nil {
						return nil, err
					}
					pair, err := tls.X509KeyPair(certPem, keyPem)
					if err != nil {
						return nil, err
					}
					return &pair, nil
				},
				MinVersion: tls.VersionTLS12,
				CipherSuites: []uint16{
					// AEADs w/ ECDHE
					tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
					tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
				},
			},
			Handler:           mux,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			ReadHeaderTimeout: 30 * time.Second,
			IdleTimeout:       5 * time.Minute,
			ErrorLog:          logging.StdLogger(logger.WithName("server"), ""),
		},
		mwcClient:   mwcClient,
		vwcClient:   vwcClient,
		leaseClient: leaseClient,
		runtime:     runtime,
	}
}

func (s *server) Run() {
	go func() {
		if err := s.server.ListenAndServeTLS("", ""); err != nil {
			logging.Error(err, "failed to start server")
		}
	}()
}

func (s *server) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s.cleanup(ctx)
	err := s.server.Shutdown(ctx)
	if err != nil {
		logger.Error(err, "shutting down server")
		err = s.server.Close()
		if err != nil {
			logger.Error(err, "server shut down failed")
		}
	}
}

func (s *server) cleanup(ctx context.Context) {
	if s.runtime.IsGoingDown() {
		deleteLease := func(name string) {
			if err := s.leaseClient.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				logger.Error(err, "failed to clean up lease", "name", name)
			} else if err == nil {
				logger.V(2).Info("successfully deleted leases", "label", kyverno.LabelWebhookManagedBy)
			}
		}
		deleteVwc := func() {
			if err := s.vwcClient.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{
				LabelSelector: kyverno.LabelWebhookManagedBy,
			}); err != nil && !apierrors.IsNotFound(err) {
				logger.Error(err, "failed to clean up validating webhook configuration", "label", kyverno.LabelWebhookManagedBy)
			} else if err == nil {
				logger.V(2).Info("successfully deleted validating webhook configurations", "label", kyverno.LabelWebhookManagedBy)
			}
		}
		deleteMwc := func() {
			if err := s.mwcClient.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{
				LabelSelector: kyverno.LabelWebhookManagedBy,
			}); err != nil && !apierrors.IsNotFound(err) {
				logger.Error(err, "failed to clean up mutating webhook configuration", "label", kyverno.LabelWebhookManagedBy)
			} else if err == nil {
				logger.V(2).Info("successfully deleted mutating webhook configurations", "label", kyverno.LabelWebhookManagedBy)
			}
		}
		deleteLease("kyvernopre-lock")
		deleteLease("kyverno-health")
		deleteVwc()
		deleteMwc()
	}
}

func handlerFunc(name string, handler Handler, failurePolicy string) handlers.AdmissionHandler {
	return handlers.FromAdmissionFunc(
		name,
		func(ctx context.Context, logger logr.Logger, request handlers.AdmissionRequest, startTime time.Time) admissionv1.AdmissionResponse {
			return handler.Execute(ctx, logger, request, failurePolicy, startTime)
		},
	)
}

// legacyCompatRouteLogOnce ensures the "stale webhook configuration" notice is logged at most once
// per process, no matter how many of the compat routes/requests get hit.
var legacyCompatRouteLogOnce sync.Once

// registerLegacyCompatRoutes serves the five path shapes the deleted legacy resource admission
// path used to register under both config.ValidatingWebhookServicePath and
// config.MutatingWebhookServicePath (<base>, <base>/ignore, <base>/fail, and the two fine-grained
// per-policy variants), answering allow-only. Nothing is evaluated: no filter, roles, protection,
// or metrics decorators. See the call site for why "allow" is correct here.
func registerLegacyCompatRoutes(mux *httprouter.Router, logger logr.Logger) {
	allowOnly := handlers.AdmissionHandler(
		func(_ context.Context, _ logr.Logger, request handlers.AdmissionRequest, _ time.Time) handlers.AdmissionResponse {
			legacyCompatRouteLogOnce.Do(func() {
				logger.V(2).Info("legacy resource webhook path called; a stale webhook configuration still targets it")
			})
			return admissionutils.ResponseSuccess(request.UID)
		},
	).WithAdmission(logger)
	for _, base := range []string{config.ValidatingWebhookServicePath, config.MutatingWebhookServicePath} {
		for _, path := range []string{
			base,
			base + "/ignore",
			base + "/fail",
			base + "/ignore" + config.FineGrainedWebhookPath + "/*policy",
			base + "/fail" + config.FineGrainedWebhookPath + "/*policy",
		} {
			mux.HandlerFunc("POST", path, allowOnly.ToHandlerFunc("LEGACY-COMPAT"))
		}
	}
}
