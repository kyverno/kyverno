package tls

import (
	"context"
	"crypto"
	"crypto/x509"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/go-logr/logr"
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
	// previousCAKey holds, in the CA secret, the key a migration replaced
	previousCAKey = "previousCA.key"
)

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

	logger logr.Logger

	// keepCAKey disables adding a CA when keyAlgorithm differs from the stored CA key
	keepCAKey bool

	// caPublished, if set, holds back the move to a new CA key until the clients have the new CA
	caPublished CAPublishedFunc
}

// WithCAPublishedCheck makes RenewTLS confirm a new CA is published before serving a certificate signed by it.
func (c *certRenewer) WithCAPublishedCheck(check CAPublishedFunc) *certRenewer {
	c.caPublished = check
	return c
}

// WithoutKeyMigration keeps the stored CA key whatever algorithm is requested. Use it when several
// replicas renew the same secrets, as replicas with different settings would undo each other during a rollout.
func (c *certRenewer) WithoutKeyMigration() *certRenewer {
	c.keepCAKey = true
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
		logger:              logging.WithName("tls"),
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
		// a migration leaves CAs behind that expire before the newest one does: drop them, and the
		// retained key once its CA is gone
		if secret != nil && key != nil && len(secret.Data[previousCAKey]) > 0 && isSecretManagedByKyverno(secret) {
			valid := removeExpiredCertificates(time.Now(), certs...)
			oldCA, _ := previousCA(secret, valid, time.Now())
			if oldCA == nil || len(valid) < len(certs) {
				var extra map[string][]byte
				if oldCA == nil {
					extra = map[string][]byte{previousCAKey: nil}
					c.warnPreviousCAExpired(ctx, valid)
				}
				if err := c.writeSecret(ctx, c.caSecret, key, extra, valid...); err != nil {
					return fmt.Errorf("failed to remove expired CAs (%w)", err)
				}
				return nil
			}
		}
		return c.migrateCAKey(ctx, secret, key, certs)
	}
	if !isSecretManagedByKyverno(secret) {
		return fmt.Errorf("tls is not valid but certificates are not managed by kyverno, we can't renew them")
	}
	if secret != nil && secret.Type != corev1.SecretTypeTLS {
		return c.client.Delete(ctx, secret.Name, metav1.DeleteOptions{})
	}
	due := removeExpiredCertificates(now, certs...)
	// the CA behind a retained key stays until it really expires: the serving certificate may still
	// depend on it
	if oldCA, _ := previousCA(secret, certs, time.Now()); oldCA != nil && !slices.Contains(due, oldCA) {
		due = append([]*x509.Certificate{oldCA}, due...)
	} else if oldCA == nil && secret != nil && len(secret.Data[previousCAKey]) > 0 {
		c.warnPreviousCAExpired(ctx, certs)
	}
	certs = due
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
	if c.keepCAKey || secret == nil || key == nil || getKeyAlgorithm(key) == c.keyAlgorithm {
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
	// the serving certificate has to stay verifiable while the new CA propagates. If it would not,
	// wait until it, or the CA that signed it, has been renewed
	if !validateCert(now.Add(3*c.certRenewalInterval), cert, certs...) {
		return nil
	}
	// keep the key behind the serving certificate, to renew it while the new CA is unpublished
	retained := key
	if oldCA, oldKey := previousCA(secret, certs, now); oldCA != nil && cert.CheckSignatureFrom(oldCA) == nil {
		retained = oldKey
	}
	retainedPem, err := privateKeyToPem(retained)
	if err != nil {
		return fmt.Errorf("failed to encode the previous CA key (%w)", err)
	}
	logging.WithName("tls").Info("adding a CA for the requested key algorithm", "current", getKeyAlgorithm(key), "requested", c.keyAlgorithm)
	caKey, caCert, err := generateCA(nil, c.caValidityDuration, c.keyAlgorithm)
	if err != nil {
		return fmt.Errorf("failed to generate CA (%w)", err)
	}
	extra := map[string][]byte{previousCAKey: retainedPem}
	if err := c.writeSecret(ctx, c.caSecret, caKey, extra, append(certs, caCert)...); err != nil {
		return fmt.Errorf("failed to write CA (%w)", err)
	}
	return nil
}

// RenewTLS renews the TLS certificate if needed
func (c *certRenewer) RenewTLS(ctx context.Context) error {
	caSecret, caKey, caCerts, err := c.decodeCASecret(ctx)
	if err != nil {
		return fmt.Errorf("failed to read CA (%w)", err)
	}
	secret, _, cert, err := c.decodeTLSSecret(ctx)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to read TLS (%w)", err)
	}
	now := time.Now()
	// set while a key migration keeps the previous key around
	oldCA, oldKey := previousCA(caSecret, caCerts, now)
	if cert != nil {
		valid, err := c.ValidateCert(ctx)
		if err != nil {
			return fmt.Errorf("failed to validate cert: %w", err)
		} else if valid {
			newest := caCerts[len(caCerts)-1]
			if isSecretManagedByKyverno(secret) && !validateCert(now, cert, newest) {
				// signed under a previous CA key: keep serving it until clients trust the newest CA. Once it
				// is due, renew it under the previous key rather than let it expire
				ready, err := c.newCAReady(ctx, newest, now)
				due := allCertificatesExpired(now.Add(max(c.renewBefore, 2*c.certRenewalInterval)), cert)
				if !ready && (oldCA == nil || !due) {
					return err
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
	signer, signerKey := caCerts[len(caCerts)-1], caKey
	// a missing or broken serving certificate must not move clients to a CA they may not have yet
	if oldCA != nil && !validateCert(now, cert, signer) {
		if ready, err := c.newCAReady(ctx, signer, now); !ready {
			if err != nil {
				logging.WithName("tls").Error(err, "renewing under the previous CA")
			}
			signer, signerKey = oldCA, oldKey
		}
	}
	tlsKey, tlsCert, err := generateTLS(c.server, signer, signerKey, c.tlsValidityDuration, c.commonName, c.dnsNames, c.keyAlgorithm)
	if err != nil {
		return fmt.Errorf("failed to generate TLS (%w)", err)
	}
	if err := c.writeTLSSecret(ctx, tlsKey, tlsCert); err != nil {
		return fmt.Errorf("failed to write TLS (%w)", err)
	}
	return nil
}

// warnPreviousCAExpired says so when a retained CA expires before the newest CA is published: nothing is
// left to renew under, so webhook clients that only trust the old CA fail until they have the new one. It
// is reported here because this is where the retained key is dropped, whatever state the serving
// certificate is in.
func (c *certRenewer) warnPreviousCAExpired(ctx context.Context, certs []*x509.Certificate) {
	if len(certs) == 0 {
		return
	}
	if ready, _ := c.newCAReady(ctx, certs[len(certs)-1], time.Now()); !ready {
		c.logger.Info("the previous CA expired before the new CA was published, signing with the new CA; webhook clients that only trust the old CA will fail verification until they have the new one")
	}
}

// newCAReady reports whether clients can be expected to trust ca: it has been in the bundle for a
// renewal interval and, when there is a publication check, that check passes.
func (c *certRenewer) newCAReady(ctx context.Context, ca *x509.Certificate, now time.Time) (bool, error) {
	if now.Before(ca.NotBefore.Add(certBackdate + c.certRenewalInterval)) {
		return false, nil
	}
	if c.caPublished == nil {
		return true, nil
	}
	published, err := c.caPublished(ctx, ca)
	if err != nil {
		return false, fmt.Errorf("failed to check the CA is published (%w)", err)
	}
	return published, nil
}

// previousCA returns the CA, and its key, that a key migration retained in the CA secret, or nil if
// there is none that is still valid.
func previousCA(secret *corev1.Secret, certs []*x509.Certificate, now time.Time) (*x509.Certificate, crypto.PrivateKey) {
	if secret == nil || len(secret.Data[previousCAKey]) == 0 {
		return nil, nil
	}
	key, err := pemToPrivateKey(secret.Data[previousCAKey])
	if err != nil {
		logging.WithName("tls").Error(err, "failed to read the previous CA key")
		return nil, nil
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, nil
	}
	public, ok := signer.Public().(interface{ Equal(crypto.PublicKey) bool })
	if !ok {
		return nil, nil
	}
	for i := len(certs) - 1; i >= 0; i-- {
		if public.Equal(certs[i].PublicKey) && now.Before(certs[i].NotAfter) {
			return certs[i], key
		}
	}
	return nil, nil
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

func (c *certRenewer) writeSecret(ctx context.Context, name string, key crypto.PrivateKey, extra map[string][]byte, certs ...*x509.Certificate) error {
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
	keyPem, err := privateKeyToPem(key)
	if err != nil {
		return fmt.Errorf("failed to encode private key (%w)", err)
	}
	data := map[string][]byte{
		corev1.TLSCertKey:       certificateToPem(certs...),
		corev1.TLSPrivateKeyKey: keyPem,
	}
	if previous, ok := secret.Data[previousCAKey]; ok {
		data[previousCAKey] = previous
	}
	maps.Copy(data, extra)
	if len(data[previousCAKey]) == 0 {
		delete(data, previousCAKey)
	}
	secret.Data = data
	if name == c.pairSecret {
		annotations := secret.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		if algorithm := getKeyAlgorithm(key); algorithm != "" {
			annotations[KeyAlgorithmAnnotation] = string(algorithm)
		} else {
			delete(annotations, KeyAlgorithmAnnotation)
		}
		if len(annotations) == 0 {
			secret.Annotations = nil
		} else {
			secret.Annotations = annotations
		}
	} else if name == c.caSecret {
		annotations := secret.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		containsMLDSA := slices.ContainsFunc(certs, isMLDSACertificate)
		if containsMLDSA {
			annotations[CABundleAlgorithmAnnotation] = string(MLDSA65)
		} else {
			delete(annotations, CABundleAlgorithmAnnotation)
		}
		if len(annotations) == 0 {
			secret.Annotations = nil
		} else {
			secret.Annotations = annotations
		}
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
