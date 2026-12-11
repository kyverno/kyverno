package registryconfig

import (
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/kyverno/kyverno/pkg/tracing"
	"github.com/kyverno/sdk/extensions/regcreds"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

var (
	global *Config
	once   sync.Once
)

// Config holds the sources registry credentials are resolved from, kept as
// separate keychains, the base transport and the reference parsing options.
// It makes no registry calls itself.
type Config struct {
	keychains []authn.Keychain
	transport http.RoundTripper
	nameOpts  []name.Option
}

// New builds a Config. Pull secrets are read through lister on every
// resolution; they are skipped when lister is nil. With no pull secrets and no
// credential helpers, authn.DefaultKeychain is the only keychain.
func New(lister corev1listers.SecretLister, defaultNamespace string, imagePullSecrets, credentialHelpers []string, allowInsecure bool, logger logr.Logger) *Config {
	var keychains []authn.Keychain
	if lister != nil {
		for _, secret := range imagePullSecrets {
			keychains = append(keychains, regcreds.NewSecretsKeychain(lister, defaultNamespace, logger, secret))
		}
	}
	if len(credentialHelpers) > 0 {
		keychains = append(keychains, regcreds.KeychainsForProviders(credentialHelpers...)...)
	}
	if len(keychains) == 0 {
		keychains = []authn.Keychain{authn.DefaultKeychain}
	}
	var nameOpts []name.Option
	if allowInsecure {
		nameOpts = append(nameOpts, name.Insecure)
	}
	return &Config{
		keychains: keychains,
		transport: tracing.Transport(regcreds.DefaultTransport, otelhttp.WithFilter(tracing.RequestFilterIsInSpan)),
		nameOpts:  nameOpts,
	}
}

// Transport returns the base transport for registry traffic, without any authentication.
func (c *Config) Transport() http.RoundTripper {
	return c.transport
}

// Setup initializes the global Config. imagePullSecrets and credentialHelpers
// are comma-separated lists, as passed on the command line. Only the first call
// has any effect; later calls return the Config built by the first one.
func Setup(lister corev1listers.SecretLister, defaultNamespace string, imagePullSecrets, credentialHelpers string, allowInsecure bool, logger logr.Logger) *Config {
	once.Do(func() {
		global = New(lister, defaultNamespace, splitList(imagePullSecrets), splitList(credentialHelpers), allowInsecure, logger)
	})
	return global
}

// Global returns the Config built by Setup, or defaults when Setup was never called.
func Global() *Config {
	if global != nil {
		return global
	}
	return New(nil, "", nil, nil, false, logr.Discard())
}

// Keychains returns the credential keychains, in the order they should be tried.
func (c *Config) Keychains() []authn.Keychain {
	return slices.Clone(c.keychains)
}

// NameOptions returns the options used to parse image references.
func (c *Config) NameOptions() []name.Option {
	return slices.Clone(c.nameOpts)
}

func splitList(in string) []string {
	var out []string
	for p := range strings.SplitSeq(in, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
