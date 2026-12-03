package tls

import (
	"context"
	"crypto"
	"crypto/x509"
	"fmt"
	"time"

	"github.com/kyverno/kyverno/api/kyverno"
	"github.com/kyverno/kyverno/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// DefaultKeyAlgorithm is the default key algorithm for self-signed certificates
	DefaultKeyAlgorithm = RSA
)

const (
	// CertRenewalInterval is the renewal interval for rootCA
	CertRenewalInterval = 12 * time.Hour
	// CAValidityDuration is the valid duration for CA certificates
	CAValidityDuration = 365 * 24 * time.Hour
	// TLSValidityDuration is the valid duration for TLS certificates
	TLSValidityDuration = 150 * 24 * time.Hour
	rootCAKey           = "rootCA.crt"
	// keyMigrationAnnotation is set on the CA secret to the start time of the process that last added a
	// CA for a different key algorithm
	keyMigrationAnnotation = "cert.kyverno.io/key-migrated-by-process-started-at"
)

// shortcut: a replica of the old setting that restarts mid-rollout counts as newer and can migrate back
// once. Use the pod template revision if that ever matters
var processStartedAt = time.Now()

type CertValidator interface {
	// ValidateCert checks the certificates validity
	ValidateCert(context.Context) (bool, error)
}

type CertRenewer interface {
	// RenewCA renews the CA certificate if needed
	RenewCA(context.Context) error
	// RenewTLS renews the TLS certificate if needed
	RenewTLS(context.Context) error
}

type client interface {
	Get(context.Context, string, metav1.GetOptions) (*corev1.Secret, error)
	Create(context.Context, *corev1.Secret, metav1.CreateOptions) (*corev1.Secret, error)
	Update(context.Context, *corev1.Secret, metav1.UpdateOptions) (*corev1.Secret, error)
	Delete(context.Context, string, metav1.DeleteOptions) error
}

// certRenewer creates rootCA and pem pair to register
// webhook configurations and webhook server
// renews RootCA at the given interval
type certRenewer struct {
	client              client
	certRenewalInterval time.Duration
	caValidityDuration  time.Duration
	tlsValidityDuration time.Duration
	renewBefore         time.Duration

	// server is an IP address or domain name where Kyverno controller runs. Only required if out-of-cluster.
	server       string
	commonName   string
	dnsNames     []string
	namespace    string
	caSecret     string
	pairSecret   string
	keyAlgorithm KeyAlgorithm

	// startedAt orders replicas that disagree on keyAlgorithm
	startedAt time.Time

	// caPublished, if set, holds back the move to a new CA key until the clients have the new CA
	caPublished CAPublishedFunc
}

// WithCAPublishedCheck makes RenewTLS confirm a new CA is published before serving a certificate signed by it.
func (c *certRenewer) WithCAPublishedCheck(check CAPublishedFunc) *certRenewer {
	c.caPublished = check
	return c
}

// NewCertRenewer returns an instance of CertRenewer
func NewCertRenewer(
	client client,
	certRenewalInterval,
	caValidityDuration,
	tlsValidityDuration,
	renewBefore time.Duration,
	server string,
	commonName string,
	dnsNames []string,
	namespace string,
	caSecret string,
	pairSecret string,
	keyAlgorithm KeyAlgorithm,
) *certRenewer {
	// Default to RSA if no algorithm specified
	if keyAlgorithm == "" {
		keyAlgorithm = DefaultKeyAlgorithm
	}
	return &certRenewer{
		client:              client,
		certRenewalInterval: certRenewalInterval,
		caValidityDuration:  caValidityDuration,
		tlsValidityDuration: tlsValidityDuration,
		renewBefore:         renewBefore,
		server:              server,
		commonName:          commonName,
		dnsNames:            dnsNames,
		namespace:           namespace,
		caSecret:            caSecret,
		pairSecret:          pairSecret,
		keyAlgorithm:        keyAlgorithm,
		startedAt:           processStartedAt,
	}
}

// RenewCA renews the CA certificate if needed
func (c *certRenewer) RenewCA(ctx context.Context) error {
	secret, key, certs, err := c.decodeCASecret(ctx)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to read CA (%w)", err)
	}
	now := time.Now().Add(c.renewBefore)
	if !allCertificatesExpired(now, certs...) {
		return c.migrateCAKey(ctx, secret, key, certs)
	}
	if !isSecretManagedByKyverno(secret) {
		return fmt.Errorf("tls is not valid but certificates are not managed by kyverno, we can't renew them")
	}
	if secret != nil && secret.Type != corev1.SecretTypeTLS {
		return c.client.Delete(ctx, secret.Name, metav1.DeleteOptions{})
	}
	certs = removeExpiredCertificates(now, certs...)
	// a due renewal keeps the existing key, so the new CA also verifies the current serving
	// certificate. A different requested algorithm is applied afterwards by migrateCAKey
	algorithm := c.keyAlgorithm
	if key != nil {
		algorithm = getKeyAlgorithm(key)
	}
	caKey, caCert, err := generateCA(key, c.caValidityDuration, algorithm)
	if err != nil {
		return fmt.Errorf("failed to generate CA (%w)", err)
	}
	certs = append(certs, caCert)
	if err := c.writeCASecret(ctx, caKey, certs...); err != nil {
		return fmt.Errorf("failed to write CA (%w)", err)
	}
	valid, err := c.ValidateCert(ctx)
	if err != nil {
		return fmt.Errorf("failed to validate certs (%w)", err)
	}
	if !valid {
		if err := c.RenewTLS(ctx); err != nil {
			return fmt.Errorf("failed to renew TLS certificate (%w)", err)
		}
	}

	return nil
}

// migrateCAKey adds a CA with a new key to the bundle when the requested key algorithm differs from the
// stored one. The old CA stays, and RenewTLS moves the serving certificate over later.
func (c *certRenewer) migrateCAKey(ctx context.Context, secret *corev1.Secret, key crypto.PrivateKey, certs []*x509.Certificate) error {
	if secret == nil || key == nil || getKeyAlgorithm(key) == c.keyAlgorithm {
		return nil
	}
	if !isSecretManagedByKyverno(secret) || secret.Type != corev1.SecretTypeTLS {
		return nil
	}
	tlsSecret, _, cert, err := c.decodeTLSSecret(ctx)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to read TLS (%w)", err)
	}
	// a serving certificate we can't re-sign would be stranded under the old CA key
	if !isSecretManagedByKyverno(tlsSecret) {
		return nil
	}
	now := time.Now()
	certs = removeExpiredCertificates(now, certs...)
	// every metrics replica runs a renewer on the same secrets, so during a rollout replicas disagree.
	// A process older than the one that last migrated has the outdated setting and must not undo it
	if migratedBy, err := time.Parse(time.RFC3339Nano, secret.Annotations[keyMigrationAnnotation]); err == nil && !c.startedAt.After(migratedBy) {
		return nil
	}
	// the serving certificate has to stay verifiable while the new CA propagates. If it would not,
	// wait until it, or the CA that signed it, has been renewed
	if !validateCert(now.Add(3*c.certRenewalInterval), cert, certs...) {
		return nil
	}
	logging.WithName("tls").Info("adding a CA for the requested key algorithm", "current", getKeyAlgorithm(key), "requested", c.keyAlgorithm)
	caKey, caCert, err := generateCA(nil, c.caValidityDuration, c.keyAlgorithm)
	if err != nil {
		return fmt.Errorf("failed to generate CA (%w)", err)
	}
	annotations := map[string]string{keyMigrationAnnotation: c.startedAt.UTC().Format(time.RFC3339Nano)}
	if err := c.writeSecret(ctx, c.caSecret, caKey, annotations, append(certs, caCert)...); err != nil {
		return fmt.Errorf("failed to write CA (%w)", err)
	}
	return nil
}

// RenewTLS renews the TLS certificate if needed
func (c *certRenewer) RenewTLS(ctx context.Context) error {
	_, caKey, caCerts, err := c.decodeCASecret(ctx)
	if err != nil {
		return fmt.Errorf("failed to read CA (%w)", err)
	}
	secret, _, cert, err := c.decodeTLSSecret(ctx)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to read TLS (%w)", err)
	}
	now := time.Now()
	if cert != nil {
		valid, err := c.ValidateCert(ctx)
		if err != nil {
			return fmt.Errorf("failed to validate cert: %w", err)
		} else if valid {
			newest := caCerts[len(caCerts)-1]
			if isSecretManagedByKyverno(secret) && !validateCert(now, cert, newest) {
				// signed under a previous CA key: keep serving it until the newest CA has been in the
				// bundle long enough to reach the webhook configurations
				if now.Before(newest.NotBefore.Add(certBackdate + c.certRenewalInterval)) {
					return nil
				}
				// age alone does not prove it arrived. Wait for it while the current certificate still
				// has an interval left; after that, switching is no worse than letting it expire
				if c.caPublished != nil && validateCert(now.Add(c.certRenewalInterval), cert, caCerts...) {
					published, err := c.caPublished(ctx, newest)
					if err != nil {
						return fmt.Errorf("failed to check the CA is published (%w)", err)
					}
					if !published {
						return nil
					}
				}
			} else if !allCertificatesExpired(now.Add(c.renewBefore), cert) {
				return nil
			}
		}
	}

	if !isSecretManagedByKyverno(secret) {
		return fmt.Errorf("tls is not valid but certificates are not managed by kyverno, we can't renew them")
	}
	if secret != nil && secret.Type != corev1.SecretTypeTLS {
		return c.client.Delete(ctx, secret.Name, metav1.DeleteOptions{})
	}
	tlsKey, tlsCert, err := generateTLS(c.server, caCerts[len(caCerts)-1], caKey, c.tlsValidityDuration, c.commonName, c.dnsNames, c.keyAlgorithm)
	if err != nil {
		return fmt.Errorf("failed to generate TLS (%w)", err)
	}
	if err := c.writeTLSSecret(ctx, tlsKey, tlsCert); err != nil {
		return fmt.Errorf("failed to write TLS (%w)", err)
	}
	return nil
}

// ValidateCert validates the CA Cert
func (c *certRenewer) ValidateCert(ctx context.Context) (bool, error) {
	_, _, caCerts, err := c.decodeCASecret(ctx)
	if err != nil {
		return false, err
	}
	_, _, cert, err := c.decodeTLSSecret(ctx)
	if err != nil {
		return false, err
	}
	return validateCert(time.Now(), cert, caCerts...), nil
}

func (c *certRenewer) getSecret(ctx context.Context, name string) (*corev1.Secret, error) {
	if s, err := c.client.Get(ctx, name, metav1.GetOptions{}); err != nil {
		return nil, err
	} else {
		return s, nil
	}
}

func (c *certRenewer) decodeSecret(ctx context.Context, name string) (*corev1.Secret, crypto.PrivateKey, []*x509.Certificate, error) {
	secret, err := c.getSecret(ctx, name)
	if err != nil {
		return nil, nil, nil, err
	}
	var certBytes, keyBytes []byte
	if secret != nil {
		keyBytes = secret.Data[corev1.TLSPrivateKeyKey]
		certBytes = secret.Data[corev1.TLSCertKey]
		if len(certBytes) == 0 {
			certBytes = secret.Data[rootCAKey]
		}
	}
	var key crypto.PrivateKey
	if keyBytes != nil {
		usedkey, err := pemToPrivateKey(keyBytes)
		if err != nil {
			return nil, nil, nil, err
		}
		key = usedkey
	}
	return secret, key, pemToCertificates(certBytes), nil
}

func (c *certRenewer) decodeCASecret(ctx context.Context) (*corev1.Secret, crypto.PrivateKey, []*x509.Certificate, error) {
	return c.decodeSecret(ctx, c.caSecret)
}

func (c *certRenewer) decodeTLSSecret(ctx context.Context) (*corev1.Secret, crypto.PrivateKey, *x509.Certificate, error) {
	secret, key, certs, err := c.decodeSecret(ctx, c.pairSecret)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(certs) == 0 {
		return secret, key, nil, nil
	} else if len(certs) == 1 {
		return secret, key, certs[0], nil
	} else {
		return nil, nil, nil, err
	}
}

func (c *certRenewer) writeSecret(ctx context.Context, name string, key crypto.PrivateKey, annotations map[string]string, certs ...*x509.Certificate) error {
	secret, err := c.getSecret(ctx, name)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get CA secret (%w)", err)
	}
	if secret == nil {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: c.namespace,
				Labels: map[string]string{
					kyverno.LabelCertManagedBy: kyverno.ValueKyvernoApp,
				},
			},
			Type: corev1.SecretTypeTLS,
		}
	}
	secret.Type = corev1.SecretTypeTLS
	for k, v := range annotations {
		metav1.SetMetaDataAnnotation(&secret.ObjectMeta, k, v)
	}
	keyPem, err := privateKeyToPem(key)
	if err != nil {
		return fmt.Errorf("failed to encode private key (%w)", err)
	}
	secret.Data = map[string][]byte{
		corev1.TLSCertKey:       certificateToPem(certs...),
		corev1.TLSPrivateKeyKey: keyPem,
	}
	if secret.ResourceVersion == "" {
		if _, err := c.client.Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("failed to create secret (%w)", err)
		}
	} else {
		if _, err := c.client.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("failed to update secret (%w)", err)
		}
	}
	return nil
}

// writeCASecret stores the CA cert in secret
func (c *certRenewer) writeCASecret(ctx context.Context, key crypto.PrivateKey, certs ...*x509.Certificate) error {
	return c.writeSecret(ctx, c.caSecret, key, nil, certs...)
}

// writeTLSSecret Writes the pair of TLS certificate and key to the specified secret.
func (c *certRenewer) writeTLSSecret(ctx context.Context, key crypto.PrivateKey, cert *x509.Certificate) error {
	return c.writeSecret(ctx, c.pairSecret, key, nil, cert)
}
