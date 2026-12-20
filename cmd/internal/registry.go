package internal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/registryconfig"
	"github.com/kyverno/sdk/extensions/regcreds"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

var setRegistryResponseHeaderTimeoutOnce = new(sync.Once)

func setRegistryResponseHeaderTimeout(timeout time.Duration) error {
	if timeout < 0 {
		return fmt.Errorf("registryResponseHeaderTimeout must be non-negative, got %s", timeout)
	}
	setRegistryResponseHeaderTimeoutOnce.Do(func() {
		regcreds.DefaultTransport.ResponseHeaderTimeout = timeout
	})
	return nil
}

func setupRegistryClient(ctx context.Context, logger logr.Logger, client kubernetes.Interface) (*registryconfig.Config, corev1listers.SecretLister) {
	logger = logger.WithName("registry-client").WithValues("secrets", imagePullSecrets, "insecure", allowInsecureRegistry, "responseHeaderTimeout", registryResponseHeaderTimeout)
	logger.V(2).Info("setup registry client...")
	checkError(logger, setRegistryResponseHeaderTimeout(registryResponseHeaderTimeout), "failed to configure registry transport")
	ms := &multiLister{
		client:     client,
		listersMap: make(map[string]corev1listers.SecretLister),
	}
	addListerForNamespace := func(ns string) {
		factory := kubeinformers.NewSharedInformerFactoryWithOptions(client, resyncPeriod, kubeinformers.WithNamespace(ns))
		secretLister := factory.Core().V1().Secrets().Lister()
		if !StartInformersAndWaitForCacheSync(ctx, logger, factory) {
			checkError(logger, errors.New("failed to wait for cache sync"), "failed to wait for cache sync")
		}
		ms.listersMap[ns] = secretLister
	}
	addListerForNamespace(config.KyvernoNamespace())

	for s := range strings.SplitSeq(imagePullSecrets, ",") {
		namespace, _ := parseSecretReference(s, config.KyvernoNamespace())
		if _, exists := ms.listersMap[namespace]; !exists {
			addListerForNamespace(namespace)
		}
	}

	registryConfig := registryconfig.Setup(ms, config.KyvernoNamespace(),
		imagePullSecrets,
		registryCredentialHelpers, allowInsecureRegistry,
		logger)

	return registryConfig, ms
}

func parseSecretReference(secretRef string, defaultNamespace string) (namespace string, name string) {
	secretRef = strings.TrimPrefix(secretRef, "/")

	parts := strings.SplitN(secretRef, "/", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return defaultNamespace, secretRef
}
