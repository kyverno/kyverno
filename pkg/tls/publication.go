package tls

import (
	"bytes"
	"context"
	"crypto/x509"
	"fmt"
	"strings"

	"github.com/kyverno/kyverno/pkg/logging"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CAPublishedFunc reports whether the clients that verify the serving certificate have received ca.
type CAPublishedFunc func(ctx context.Context, ca *x509.Certificate) (bool, error)

type validatingWebhookLister interface {
	List(context.Context, metav1.ListOptions) (*admissionregistrationv1.ValidatingWebhookConfigurationList, error)
}

type mutatingWebhookLister interface {
	List(context.Context, metav1.ListOptions) (*admissionregistrationv1.MutatingWebhookConfigurationList, error)
}

// WebhookCAPublished returns a CAPublishedFunc that is true once every webhook calling this server, by
// service or, when server is set, by URL, has the CA in its bundle. mutating may be nil.
func WebhookCAPublished(validating validatingWebhookLister, mutating mutatingWebhookLister, server, namespace, service string) CAPublishedFunc {
	return func(ctx context.Context, ca *x509.Certificate) (bool, error) {
		stale := func(configuration string, clientConfig admissionregistrationv1.WebhookClientConfig) bool {
			// in URL mode, the slash appended to the URL also matches one without a path
			if server == "" {
				ref := clientConfig.Service
				if ref == nil || ref.Namespace != namespace || ref.Name != service {
					return false
				}
			} else if clientConfig.URL == nil || !strings.HasPrefix(*clientConfig.URL+"/", "https://"+server+"/") {
				return false
			}
			for _, cert := range pemToCertificates(clientConfig.CABundle) {
				if bytes.Equal(cert.Raw, ca.Raw) {
					return false
				}
			}
			logging.WithName("tls").Info("webhook configuration does not have the new CA yet", "name", configuration)
			return true
		}
		validatingList, err := validating.List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to list validating webhook configurations (%w)", err)
		}
		for _, configuration := range validatingList.Items {
			for _, webhook := range configuration.Webhooks {
				if stale(configuration.Name, webhook.ClientConfig) {
					return false, nil
				}
			}
		}
		if mutating == nil {
			return true, nil
		}
		mutatingList, err := mutating.List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to list mutating webhook configurations (%w)", err)
		}
		for _, configuration := range mutatingList.Items {
			for _, webhook := range configuration.Webhooks {
				if stale(configuration.Name, webhook.ClientConfig) {
					return false, nil
				}
			}
		}
		return true, nil
	}
}
