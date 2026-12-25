package internal

import (
	"flag"
	"time"

	"github.com/go-logr/logr"
	imagedatacache "github.com/kyverno/kyverno/pkg/image/datacache"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/kyverno/pkg/leaderelection"
	"github.com/kyverno/kyverno/pkg/logging"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/sigstore/sigstore/pkg/tuf"
)

var (
	// logging
	loggingFormat   string
	loggingTsFormat string
	disableLogColor bool
	// profiling
	profilingEnabled bool
	profilingAddress string
	profilingPort    string
	// tracing
	tracingEnabled bool
	tracingAddress string
	tracingPort    string
	tracingCreds   string
	// metrics
	otel                 string
	otelCollector        string
	metricsHost          string
	metricsPort          int
	metricsCASecretName  string
	metricsTLSSecretName string
	metricsKeyAlgorithm  string
	metricsRenewBefore   time.Duration
	metricsServerIP      string
	transportCreds       string
	disableMetricsExport bool
	exemplarFilter       string
	// kubeconfig
	kubeconfig           string
	clientRateLimitQPS   float64
	clientRateLimitBurst int
	eventsRateLimitQPS   float64
	eventsRateLimitBurst int
	// engine
	enablePolicyException  bool
	exceptionNamespace     string
	enableConfigMapCaching bool
	openreportsEnabled     bool
	// cosign
	enableTUF           bool
	enableCosignLogging bool
	tufMirror           string
	tufRoot             string
	tufRootRaw          string
	// registry client
	imagePullSecrets              string
	allowInsecureRegistry         bool
	registryCredentialHelpers     string
	registryResponseHeaderTimeout time.Duration
	// leader election
	leaderElectionRetryPeriod time.Duration
	// cleanupServer port and host for listening address
	cleanupServerHost string
	cleanupServerPort int
	// image verify payload limit
	imageVerifyPayloadLimit int64
	// image verify cache
	imageVerifyCacheEnabled     bool
	imageVerifyCacheTTLDuration time.Duration
	imageVerifyNegativeCacheTTL time.Duration
	imageVerifyCacheMaxSize     int64
	// image data cache
	imageDataCacheEnabled        bool
	imageDataCacheMaxSize        int64
	imageDataCacheTTLDuration    time.Duration
	imageDataCacheTagTTLDuration time.Duration
	// global context
	enableGlobalContext bool
	// reporting
	enableReporting string
	allowedResults  string
	// resync
	resyncPeriod time.Duration
	// custom resource watch
	crdWatcher bool
	// auto memlimit
	autoMemLimitEnabled bool
	autoMemLimitRatio   float64
)

func initLoggingFlags() {
	logging.InitFlags(nil)
	flag.StringVar(&loggingFormat, "loggingFormat", logging.TextFormat, "This determines the output format of the logger.")
	flag.BoolVar(&disableLogColor, "disableLogColor", false, "Disable colored output in logs.")
	flag.StringVar(&loggingTsFormat, "loggingtsFormat", logging.DefaultTime, "This determines the timestamp format of the logger.")
	checkErr(flag.Set("v", "2"), "failed to init flags")
}

func initMemLimitFlags() {
	flag.BoolVar(&autoMemLimitEnabled, "autoMemLimitEnabled", true, "Enable automatic GOMEMLIMIT configuration based on container or system memory.")
	flag.Float64Var(&autoMemLimitRatio, "autoMemLimitRatio", 0.9, "The ratio of reserved GOMEMLIMIT memory to the detected maximum container or system memory. Must be greater than 0 and less than or equal to 1.")
}

func initProfilingFlags() {
	flag.BoolVar(&profilingEnabled, "profile", false, "Set this flag to 'true', to enable profiling.")
	flag.StringVar(&profilingPort, "profilePort", "6060", "Profiling server port, defaults to '6060'.")
	flag.StringVar(&profilingAddress, "profileAddress", "", "Profiling server address, defaults to ''.")
}

func initTracingFlags() {
	flag.BoolVar(&tracingEnabled, "enableTracing", false, "Set this flag to 'true', to enable tracing.")
	flag.StringVar(&tracingPort, "tracingPort", "4317", "Tracing receiver port, defaults to '4317'.")
	flag.StringVar(&tracingAddress, "tracingAddress", "", "Tracing receiver address, defaults to ''.")
	flag.StringVar(&tracingCreds, "tracingCreds", "", "Set this flag to the CA secret containing the certificate which is used by our Opentelemetry Tracing Client. If empty string is set, means an insecure connection will be used")
}

func initMetricsFlags() {
	flag.StringVar(&otel, "otelConfig", "prometheus", "Set this flag to 'grpc', to enable exporting metrics to an Opentelemetry Collector. The default collector is set to \"prometheus\"")
	flag.StringVar(&otelCollector, "otelCollector", "opentelemetrycollector.kyverno.svc.cluster.local", "Set this flag to the OpenTelemetry Collector Service Address. Kyverno will try to connect to this on the metrics port.")
	flag.StringVar(&transportCreds, "transportCreds", "", "Set this flag to the CA secret containing the certificate which is used by our Opentelemetry Metrics Client. If empty string is set, means an insecure connection will be used")
	flag.StringVar(&metricsHost, "metricsHost", "", "Expose prometheus metrics at the given host. If not set, it will default to [::] for IPv6 or 0.0.0.0 for IPv4.")
	flag.IntVar(&metricsPort, "metricsPort", 8000, "Expose prometheus metrics at the given port, default to 8000.")
	flag.StringVar(&metricsCASecretName, "metricsCASecretName", "", "The secret name which contains the CA certificate for the metrics endpoint.")
	flag.StringVar(&metricsTLSSecretName, "metricsTLSSecretName", "", "The secret name which contains the TLS certs for the metrics endpoint.")
	flag.StringVar(&metricsKeyAlgorithm, "metricsKeyAlgorithm", "RSA", "Set this flag to the key algorithm used for self-signed TLS certificates for the metrics endpoint. Supported values: RSA, ECDSA, Ed25519, MLDSA65 (requires TLS 1.3 and ML-DSA-capable peers).")
	flag.DurationVar(&metricsRenewBefore, "metricsRenewBefore", 15*24*time.Hour, "The certificate renewal time before expiration for metrics TLS certificates.")
	flag.StringVar(&metricsServerIP, "metricsServerIP", "", "IP address where metrics server runs. Used to add IP addresses to the metrics TLS certificate SANs. Only required if accessing metrics endpoint out-of-cluster by IP address.")
	flag.BoolVar(&disableMetricsExport, "disableMetrics", false, "Set this flag to 'true' to disable metrics.")
	flag.StringVar(&exemplarFilter, "exemplarFilter", "trace-based", "Configure the exemplar filter for metrics. Supported values: always-off, trace-based, always-on. Default is trace-based (exemplars collected from sampled traces).")
}

func initKubeconfigFlags(qps float64, burst int, eventsQPS float64, eventsBurst int) {
	if f := flag.Lookup("kubeconfig"); f == nil {
		flag.StringVar(&kubeconfig, "kubeconfig", "", "Path to a kubeconfig. Only required if out-of-cluster.")
	}
	flag.Float64Var(&clientRateLimitQPS, "clientRateLimitQPS", qps, "Configure the maximum QPS to the Kubernetes API server from Kyverno. Uses the client default if zero.")
	flag.IntVar(&clientRateLimitBurst, "clientRateLimitBurst", burst, "Configure the maximum burst for throttle. Uses the client default if zero.")
	flag.Float64Var(&eventsRateLimitQPS, "eventsRateLimitQPS", eventsQPS, "Configure the maximum QPS to the Kubernetes API server from Kyverno for events. Uses the client default if zero.")
	flag.IntVar(&eventsRateLimitBurst, "eventsRateLimitBurst", eventsBurst, "Configure the maximum burst for throttle for events. Uses the client default if zero.")
	flag.DurationVar(&resyncPeriod, "resyncPeriod", 15*time.Minute, "Configure the resync period for informer factory")
	flag.BoolVar(&crdWatcher, "crdWatcher", false, "Enable watching of custom resources to invalidate discovery cache on changes.")
}

func initPolicyExceptionsFlags() {
	flag.StringVar(&exceptionNamespace, "exceptionNamespace", "", "Configure the namespace to accept PolicyExceptions from. Unset ('') accepts none, so PolicyExceptions are ignored. A concrete namespace accepts exceptions from that namespace only, and is also the central namespace that may except any policy. '*' allows a PolicyException from any namespace to apply to a cluster-scoped policy; a namespaced policy still only accepts exceptions from its own namespace.")
	flag.BoolVar(&enablePolicyException, "enablePolicyException", false, "Enable PolicyException feature.")
}

func initConfigMapCachingFlags() {
	flag.BoolVar(&enableConfigMapCaching, "enableConfigMapCaching", true, "Enable config maps caching.")
}

func initDeferredLoadingFlags() {
	flag.Func(toggle.EnableDeferredLoadingFlagName, toggle.EnableDeferredLoadingDescription, toggle.EnableDeferredLoading.Parse)
}

func initCosignFlags() {
	flag.BoolVar(&enableTUF, "enableTuf", false, "enable tuf for private sigstore deployments")
	flag.BoolVar(&enableCosignLogging, "enableCosignLogging", false, "enable debug logging for cosign")
	flag.StringVar(&tufMirror, "tufMirror", tuf.DefaultRemoteRoot, "Alternate TUF mirror for sigstore. If left blank, public sigstore one is used for cosign verification.")
	flag.StringVar(&tufRoot, "tufRoot", "", "Path to alternate TUF root.json for sigstore (url or env). If left blank, public sigstore one is used for cosign verification.")
	flag.StringVar(&tufRootRaw, "tufRootRaw", "", "The raw body of alternate TUF root.json for sigstore. If left blank, public sigstore one is used for cosign verification.")
}

func initRegistryClientFlags() {
	flag.BoolVar(&allowInsecureRegistry, "allowInsecureRegistry", false, "Whether to allow insecure connections to registries. Don't use this for anything but testing.")
	flag.StringVar(&imagePullSecrets, "imagePullSecrets", "", "Secret resource names for image registry access credentials.")
	flag.StringVar(&registryCredentialHelpers, "registryCredentialHelpers", "", "Credential helpers to enable (default,google,amazon,azure,github). No helpers are added when this flag is empty.")
	flag.Int64Var(&imageVerifyPayloadLimit, "imageVerifyPayloadLimit", 0, "Maximum decompressed size in bytes of a sigstore bundle or attestation payload read during image validating policy verification. Raise it to verify payloads larger than the 10000000 byte default, such as large SBOM attestations. 0 keeps the default.")
	flag.DurationVar(&registryResponseHeaderTimeout, "registryResponseHeaderTimeout", 0, "Timeout for waiting for response headers from image registries. 0 means no timeout.")
}

func initImageVerifyCacheFlags() {
	flag.BoolVar(&imageVerifyCacheEnabled, "imageVerifyCacheEnabled", true, "Enable a TTL cache for verified images.")
	flag.Int64Var(&imageVerifyCacheMaxSize, "imageVerifyCacheMaxSize", imageverifycache.DefaultMaxSize, "Maximum size of the TTL cache in bytes. Each entry is charged the size of the attestation payloads it stores plus a small fixed overhead, so actual memory use is somewhat higher than this value. Default is 10485760 (10 MiB). 0 sets the value to default.")
	flag.DurationVar(&imageVerifyCacheTTLDuration, "imageVerifyCacheTTLDuration", 60*time.Minute, "Maximum TTL value for a cache expressed as duration. Default is 60m. 0 sets the value to default.")
	flag.DurationVar(&imageVerifyNegativeCacheTTL, "imageVerifyNegativeCacheTTL", 0, "TTL for caching deterministic negative image verification verdicts (for example, unsigned images). 0 disables negative caching.")
}

func initImageDataCacheFlags() {
	flag.BoolVar(&imageDataCacheEnabled, "imageDataCacheEnabled", false, "Enable a TTL cache for the image metadata fetched by image.GetMetadata in CEL policies, shared across evaluations. ImageValidatingPolicy lookups are not cached.")
	flag.Int64Var(&imageDataCacheMaxSize, "imageDataCacheMaxSize", imagedatacache.DefaultMaxSize, "Maximum size of the image data cache in bytes, counted as the JSON size of the cached metadata; actual memory use is somewhat higher. Default is 10485760 (10 MiB). 0 sets the value to default.")
	flag.DurationVar(&imageDataCacheTTLDuration, "imageDataCacheTTLDuration", imagedatacache.DefaultTTL, "TTL of the cached metadata of an image digest. Default is 60m. 0 disables caching of digest references.")
	flag.DurationVar(&imageDataCacheTagTTLDuration, "imageDataCacheTagTTLDuration", imagedatacache.DefaultTagTTL, "How long a tag keeps resolving to the same cached digest. Default is 60s. 0 disables caching of tag references.")
}

func initLeaderElectionFlags() {
	flag.DurationVar(&leaderElectionRetryPeriod, "leaderElectionRetryPeriod", leaderelection.DefaultRetryPeriod, "Configure leader election retry period.")
}

func initCleanupFlags() {
	flag.StringVar(&cleanupServerHost, "cleanupServerHost", "", "Host used by the cleanup server. If not set, it will default to [::] for IPv6 or 0.0.0.0 for IPv4.")
	flag.IntVar(&cleanupServerPort, "cleanupServerPort", 9443, "kyverno cleanup server port, defaults to '9443'.")
}

func initReportingFlags() {
	flag.StringVar(&enableReporting, "enableReporting", "validate,mutate,mutateExisting,generate,imageVerify", "Comma separated list to enable reporting for different rule types. (validate,mutate,mutateExisting,generate,imageVerify)")
	flag.StringVar(&allowedResults, "allowedResults", "pass,fail,error,warn,skip", "Comma separated list of result types for which creating reports is desired. (pass,fail,error,warn,skip)")
}

func initOpenreportsFlagSet() *flag.FlagSet {
	flagset := flag.NewFlagSet("openreports", flag.ExitOnError)
	flagset.BoolVar(&openreportsEnabled, "openreportsEnabled", false, "Use openreports.io/v1alpha1 for the reporting group")
	return flagset
}

func lookupKubeconfigFlag() {
	if f := flag.Lookup("kubeconfig"); f != nil {
		kubeconfig = f.Value.String()
	}
}

type options struct {
	clientRateLimitQPS   float64
	clientRateLimitBurst int
	eventsRateLimitQPS   float64
	eventsRateLimitBurst int
}

func newOptions() options {
	return options{
		clientRateLimitQPS:   100,
		clientRateLimitBurst: 200,
		eventsRateLimitQPS:   1000,
		eventsRateLimitBurst: 2000,
	}
}

type Option = func(*options)

func WithDefaultQps(qps float64) Option {
	return func(o *options) {
		o.clientRateLimitQPS = qps
	}
}

func WithDefaultBurst(burst int) Option {
	return func(o *options) {
		o.clientRateLimitBurst = burst
	}
}

func initFlags(config Configuration, opts ...Option) {
	options := newOptions()
	for _, o := range opts {
		if o != nil {
			o(&options)
		}
	}
	// logging
	initLoggingFlags()
	// memlimit
	initMemLimitFlags()
	// profiling
	if config.UsesProfiling() {
		initProfilingFlags()
	}
	// tracing
	if config.UsesTracing() {
		initTracingFlags()
	}
	// metrics
	if config.UsesMetrics() {
		initMetricsFlags()
	}
	// kubeconfig
	if config.UsesKubeconfig() {
		initKubeconfigFlags(options.clientRateLimitQPS, options.clientRateLimitBurst, options.eventsRateLimitQPS, options.eventsRateLimitBurst)
	}
	// policy exceptions
	if config.UsesPolicyExceptions() {
		initPolicyExceptionsFlags()
	}
	// config map caching
	if config.UsesConfigMapCaching() {
		initConfigMapCachingFlags()
	}
	// deferred loading
	if config.UsesDeferredLoading() {
		initDeferredLoadingFlags()
	}
	// cosign
	if config.UsesCosign() {
		initCosignFlags()
	}
	// registry client
	if config.UsesRegistryClient() {
		initRegistryClientFlags()
	}
	// image verify cache
	if config.UsesImageVerifyCache() {
		initImageVerifyCacheFlags()
	}
	// image data cache
	if config.UsesImageDataCache() {
		initImageDataCacheFlags()
	}
	// leader election
	if config.UsesLeaderElection() {
		initLeaderElectionFlags()
	}
	// reporting
	if config.UsesReporting() {
		initReportingFlags()
	}

	if config.UsesOpenreports() {
		config.AddFlagSet(initOpenreportsFlagSet())
	}

	initCleanupFlags()
	for _, flagset := range config.FlagSets() {
		flagset.VisitAll(func(f *flag.Flag) {
			flag.CommandLine.Var(f.Value, f.Name, f.Usage)
		})
	}
}

func showWarnings(config Configuration, logger logr.Logger) {
	if enablePolicyException && exceptionNamespace == "" {
		logger.Error(nil, "--exceptionNamespace is not set: PolicyExceptions are ignored. Set it to the namespace that owns exceptions; '*' allows a PolicyException from any namespace to apply to a cluster-scoped policy")
	}
}

func ParseFlags(config Configuration, opts ...Option) {
	initFlags(config, opts...)
	flag.Parse()
	lookupKubeconfigFlag()
}

func ExceptionNamespace() string {
	return exceptionNamespace
}

func PolicyExceptionEnabled() bool {
	return enablePolicyException
}

func LeaderElectionRetryPeriod() time.Duration {
	return leaderElectionRetryPeriod
}

func CleanupServerPort() int32 {
	return int32(cleanupServerPort) //nolint:gosec
}

func CleanupServerHost() string {
	return cleanupServerHost
}

func GlobalContextEnabled() bool {
	return enableGlobalContext
}

func printFlagSettings(logger logr.Logger) {
	logger = logger.WithName("flag")
	flag.VisitAll(func(f *flag.Flag) {
		logger.V(2).Info("", f.Name, f.Value)
	})
}
