package tls

import (
	"bytes"
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/kyverno/kyverno/pkg/logging"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// CAPublishedFunc reports whether the clients that verify the serving certificate have received ca.
type CAPublishedFunc func(ctx context.Context, ca *x509.Certificate) (bool, error)

type validatingWebhookLister interface {
	List(context.Context, metav1.ListOptions) (*admissionregistrationv1.ValidatingWebhookConfigurationList, error)
}

type mutatingWebhookLister interface {
	List(context.Context, metav1.ListOptions) (*admissionregistrationv1.MutatingWebhookConfigurationList, error)
}

// WebhookCAPublished returns a CAPublishedFunc that is true once every webhook calling this server has
// the CA in its bundle. Both forms are checked, as configurations of each can exist while an install
// moves between them: references to the service, and URLs naming the service, on any port as for references, or, when set,
// server.
// mutating may be nil.
func WebhookCAPublished(validating validatingWebhookLister, mutating mutatingWebhookLister, server, namespace, service string) CAPublishedFunc {
	return func(ctx context.Context, ca *x509.Certificate) (bool, error) {
		serviceHost := service + "." + namespace + ".svc"
		// the serving certificate also covers the shorter names
		serviceHosts := sets.New(service, service+"."+namespace, serviceHost, serviceHost+".cluster.local")
		var authority string
		if server != "" {
			var ok bool
			if authority, ok = httpsAuthority("https://" + server); !ok {
				return false, fmt.Errorf("invalid server address %q", server)
			}
		}
		stale := func(configuration string, clientConfig admissionregistrationv1.WebhookClientConfig) bool {
			if ref := clientConfig.Service; ref != nil {
				if ref.Namespace != namespace || ref.Name != service {
					return false
				}
			} else {
				if clientConfig.URL == nil {
					return false
				}
				got, ok := httpsAuthority(*clientConfig.URL)
				if !ok {
					return false
				}
				if host, _, err := net.SplitHostPort(got); err != nil || got != authority && !serviceHosts.Has(host) {
					return false
				}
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

// httpsAuthority returns the host and port an https URL connects to, spelled one way, so that
// webhook URLs written differently still compare equal.
func httpsAuthority(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	port := uint64(443)
	if explicit := u.Port(); explicit != "" {
		// compared as a number, as 0443 connects to the same port as 443
		if port, err = strconv.ParseUint(explicit, 10, 16); err != nil {
			return "", false
		}
	}
	return net.JoinHostPort(host, strconv.FormatUint(port, 10)), true
}
