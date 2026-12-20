package credentials

import (
	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/sdk/extensions/regcreds"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

// Keychains returns the policy's credential sources, unmerged, in the order they
// should be tried: its Secrets, then its providers. A policy that lists neither
// gets authn.DefaultKeychain. Secrets are read on every resolution.
func Keychains(lister corev1listers.SecretLister, creds policiesv1beta1.Credentials, namespace string, logger logr.Logger) []authn.Keychain {
	var chains []authn.Keychain
	for _, secret := range creds.Secrets {
		chains = append(chains, NewSecretsKeychain(lister, namespace, logger, secret))
	}
	if len(creds.Providers) > 0 {
		providers := make([]string, len(creds.Providers))
		for i, provider := range creds.Providers {
			providers[i] = string(provider)
		}
		chains = append(chains, regcreds.KeychainsForProviders(providers...)...)
	}
	if len(chains) == 0 {
		return []authn.Keychain{authn.DefaultKeychain}
	}
	return chains
}

// NameOptions returns the options for parsing image references under the policy's credentials.
func NameOptions(creds policiesv1beta1.Credentials) []name.Option {
	if creds.AllowInsecureRegistry {
		return []name.Option{name.Insecure}
	}
	return nil
}
