package tls

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	day = 24 * time.Hour
	// elapsed is a renewal interval short enough that the wait for a new CA to propagate is already over
	elapsed = time.Nanosecond
)

type renewerFactory func(algorithm KeyAlgorithm, renewBefore, interval time.Duration) *certRenewer

type certState struct {
	caAlgorithm   KeyAlgorithm
	bundle        []*x509.Certificate
	leafAlgorithm KeyAlgorithm
	leaf          *x509.Certificate
}

// existingInstall creates the CA and serving certificate secrets with the given algorithm and validities.
// Renewers returned by the factory issue certificates valid for a year.
func existingInstall(t *testing.T, algorithm KeyAlgorithm, caValidity, tlsValidity time.Duration) (*fake.Clientset, renewerFactory) {
	t.Helper()
	ctx := context.Background()
	clientset := fake.NewClientset()
	secrets := clientset.CoreV1().Secrets("kyverno")
	newRenewer := func(algorithm KeyAlgorithm, caValidity, tlsValidity, renewBefore, interval time.Duration) *certRenewer {
		return NewCertRenewer(secrets, interval, caValidity, tlsValidity, renewBefore,
			"", "kyverno-svc", []string{"kyverno-svc.kyverno.svc"}, "kyverno", "ca", "tls", algorithm)
	}
	old := newRenewer(algorithm, caValidity, tlsValidity, 0, CertRenewalInterval)
	// the first call on an empty cluster fails until the TLS secret exists
	_ = old.RenewCA(ctx)
	require.NoError(t, old.RenewTLS(ctx))
	// the fake client sets no resourceVersion, which writeSecret needs to update
	for _, name := range []string{"ca", "tls"} {
		secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		secret.ResourceVersion = "1"
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	return clientset, func(algorithm KeyAlgorithm, renewBefore, interval time.Duration) *certRenewer {
		return newRenewer(algorithm, 365*day, 365*day, renewBefore, interval)
	}
}

func readState(t *testing.T, r *certRenewer) certState {
	t.Helper()
	ctx := context.Background()
	_, caKey, bundle, err := r.decodeCASecret(ctx)
	require.NoError(t, err)
	_, key, leaf, err := r.decodeTLSSecret(ctx)
	require.NoError(t, err)
	return certState{getKeyAlgorithm(caKey), bundle, getKeyAlgorithm(key), leaf}
}

// ageNewestCA re-issues the newest CA, with the same key, as if it had been generated age ago.
func ageNewestCA(t *testing.T, r *certRenewer, age time.Duration) {
	t.Helper()
	ctx := context.Background()
	_, key, certs, err := r.decodeCASecret(ctx)
	require.NoError(t, err)
	signer, ok := key.(crypto.Signer)
	require.True(t, ok)
	templ := *certs[len(certs)-1]
	templ.NotBefore = time.Now().Add(-certBackdate - age)
	der, err := x509.CreateCertificate(rand.Reader, &templ, &templ, signer.Public(), key)
	require.NoError(t, err)
	certs[len(certs)-1], err = x509.ParseCertificate(der)
	require.NoError(t, err)
	require.NoError(t, r.writeCASecret(ctx, key, certs...))
}

// renew runs one reconcile the way the certmanager controller does. Webhook configurations may still hold
// the previous CA bundle afterwards, so the serving certificate must verify against it as well as the new one.
func renew(t *testing.T, r *certRenewer) (certState, certState) {
	t.Helper()
	ctx := context.Background()
	before := readState(t, r)
	require.NoError(t, r.RenewCA(ctx))
	require.NoError(t, r.RenewTLS(ctx))
	after := readState(t, r)
	assert.True(t, validateCert(time.Now(), after.leaf, after.bundle...), "serving certificate does not verify against the new bundle")
	assert.True(t, validateCert(time.Now(), after.leaf, before.bundle...), "serving certificate does not verify against the previous bundle")
	return before, after
}

// assertMigrated checks that a CA with the new algorithm was added without touching the serving certificate.
func assertMigrated(t *testing.T, before, after certState, algorithm KeyAlgorithm) {
	t.Helper()
	assert.Equal(t, algorithm, after.caAlgorithm)
	require.Len(t, after.bundle, len(before.bundle)+1)
	assert.Equal(t, before.bundle[0].Raw, after.bundle[0].Raw)
	assert.Equal(t, before.leaf.Raw, after.leaf.Raw)
}

// assertMovedOver checks that the serving certificate was re-signed by the newest CA.
func assertMovedOver(t *testing.T, after certState, algorithm KeyAlgorithm) {
	t.Helper()
	assert.Equal(t, algorithm, after.leafAlgorithm)
	assert.True(t, validateCert(time.Now(), after.leaf, after.bundle[len(after.bundle)-1]))
}

func TestCertRenewerKeyAlgorithmChange(t *testing.T) {
	t.Parallel()
	algorithms := []KeyAlgorithm{RSA, ECDSA, Ed25519}
	for _, from := range algorithms {
		for _, to := range algorithms {
			if from == to {
				continue
			}
			t.Run(string(from)+" to "+string(to), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				clientset, renewer := existingInstall(t, from, 365*day, 365*day)
				changed := renewer(to, 15*day, CertRenewalInterval)

				// storing the new CA fails: the stored key and bundle are left as they were
				rejected := "ca"
				clientset.PrependReactor("update", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
					update, ok := action.(k8stesting.UpdateAction)
					if !ok {
						return false, nil, nil
					}
					if secret, ok := update.GetObject().(*corev1.Secret); ok && secret.Name == rejected {
						return true, nil, errors.New("update rejected")
					}
					return false, nil, nil
				})
				unchanged := readState(t, changed)
				require.Error(t, changed.RenewCA(ctx))
				assert.Equal(t, unchanged, readState(t, changed))
				rejected = ""

				// retry: the new CA is added next to the old one
				before, after := renew(t, changed)
				assertMigrated(t, before, after, to)

				// nothing more happens while the new bundle propagates
				before, after = renew(t, changed)
				assert.Equal(t, before, after)

				// still nothing just before the new CA is one renewal interval old
				ageNewestCA(t, changed, CertRenewalInterval-time.Minute)
				before, after = renew(t, changed)
				assert.Equal(t, before, after)

				// just after, storing the new serving certificate fails: the old one stays and still verifies
				ageNewestCA(t, changed, CertRenewalInterval+time.Minute)
				rejected = "tls"
				unchanged = readState(t, changed)
				require.NoError(t, changed.RenewCA(ctx))
				require.Error(t, changed.RenewTLS(ctx))
				assert.Equal(t, unchanged, readState(t, changed))
				assert.True(t, validateCert(time.Now(), unchanged.leaf, unchanged.bundle...))
				rejected = ""

				// retry: the serving certificate moves over
				_, after = renew(t, changed)
				assert.Len(t, after.bundle, 2)
				assertMovedOver(t, after, to)
			})
		}
	}
}

func TestCertRenewerKeyAlgorithmChangeServingCertificateInsideRenewBefore(t *testing.T) {
	t.Parallel()
	_, renewer := existingInstall(t, RSA, 365*day, 10*day)

	// the serving certificate is due while the new CA is too young, so it is renewed under the old one
	before, after := renew(t, renewer(ECDSA, 15*day, CertRenewalInterval))
	assert.Equal(t, ECDSA, after.caAlgorithm)
	require.Len(t, after.bundle, 2)
	assert.NotEqual(t, before.leaf.Raw, after.leaf.Raw)
	assert.True(t, validateCert(time.Now(), after.leaf, before.bundle[0]))

	_, after = renew(t, renewer(ECDSA, 15*day, elapsed))
	assertMovedOver(t, after, ECDSA)
}

func TestCertRenewerKeyAlgorithmChangeServingCertificateAboutToExpire(t *testing.T) {
	t.Parallel()
	_, renewer := existingInstall(t, RSA, 365*day, 20*time.Hour)
	changed := renewer(ECDSA, 15*day, CertRenewalInterval)

	// too little time to propagate a new CA, so the serving certificate is renewed under the old one first
	_, after := renew(t, changed)
	assert.Equal(t, RSA, after.caAlgorithm)
	assert.Len(t, after.bundle, 1)
	assert.Equal(t, ECDSA, after.leafAlgorithm)

	before, after := renew(t, changed)
	assertMigrated(t, before, after, ECDSA)
}

func TestCertRenewerKeyAlgorithmChangeCAAboutToExpire(t *testing.T) {
	t.Parallel()
	tests := map[string]time.Duration{"about to expire": 20 * time.Hour, "already expired": -time.Minute}
	for name, caValidity := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			_, renewer := existingInstall(t, RSA, caValidity, 365*day)
			changed := renewer(ECDSA, 15*day, CertRenewalInterval)
			initial := readState(t, changed)

			// the due renewal keeps the existing key, so the serving certificate stays verifiable
			require.NoError(t, changed.RenewCA(ctx))
			require.NoError(t, changed.RenewTLS(ctx))
			renewed := readState(t, changed)
			assert.Equal(t, RSA, renewed.caAlgorithm)
			assert.Len(t, renewed.bundle, 1)
			assert.Equal(t, initial.leaf.Raw, renewed.leaf.Raw)
			assert.True(t, validateCert(time.Now(), renewed.leaf, renewed.bundle...))

			// the next reconcile adds the new key, with a long lived CA to fall back on
			before, after := renew(t, changed)
			assertMigrated(t, before, after, ECDSA)
		})
	}
}

func TestCertRenewerKeyAlgorithmChangeShortRenewBefore(t *testing.T) {
	t.Parallel()
	_, renewer := existingInstall(t, RSA, 20*time.Hour, 365*day)

	// neither due nor enough time to propagate: wait for the renewal
	before, after := renew(t, renewer(ECDSA, time.Hour, CertRenewalInterval))
	assert.Equal(t, before, after)
}

func TestCertRenewerKeyAlgorithmChangeReverted(t *testing.T) {
	t.Parallel()
	_, renewer := existingInstall(t, RSA, 365*day, 365*day)
	renew(t, renewer(ECDSA, 15*day, CertRenewalInterval))

	// changed back before the serving certificate moved over
	before, after := renew(t, renewer(RSA, 15*day, CertRenewalInterval))
	assertMigrated(t, before, after, RSA)

	_, after = renew(t, renewer(RSA, 15*day, elapsed))
	assertMovedOver(t, after, RSA)
}

func TestCertRenewerWithoutKeyMigration(t *testing.T) {
	t.Parallel()
	tests := map[string]time.Duration{"valid CA": 365 * day, "CA due for renewal": 20 * time.Hour}
	for name, caValidity := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			_, renewer := existingInstall(t, RSA, caValidity, 365*day)
			changed := renewer(ECDSA, 15*day, CertRenewalInterval).WithoutKeyMigration()
			for range 3 {
				require.NoError(t, changed.RenewCA(ctx))
				require.NoError(t, changed.RenewTLS(ctx))
				state := readState(t, changed)
				assert.Equal(t, RSA, state.caAlgorithm)
				assert.Len(t, state.bundle, 1)
				assert.True(t, validateCert(time.Now(), state.leaf, state.bundle...))
			}
		})
	}
}

func TestCertRenewerKeyAlgorithmChangeWaitsForPublishedCA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
	webhooks := clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations()
	changed := renewer(ECDSA, 15*day, CertRenewalInterval).WithCAPublishedCheck(
		WebhookCAPublished(webhooks, clientset.AdmissionregistrationV1().MutatingWebhookConfigurations(), "", "kyverno", "kyverno-svc"))
	configuration, err := webhooks.Create(ctx, &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name: "validate.kyverno.svc",
			ClientConfig: admissionregistrationv1.WebhookClientConfig{
				CABundle: certificateToPem(readState(t, changed).bundle...),
				Service:  &admissionregistrationv1.ServiceReference{Namespace: "kyverno", Name: "kyverno-svc"},
			},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	before, after := renew(t, changed)
	assertMigrated(t, before, after, ECDSA)

	// old enough, but the webhook configuration still has the old bundle
	ageNewestCA(t, changed, CertRenewalInterval+time.Minute)
	before, after = renew(t, changed)
	assert.Equal(t, before, after)

	configuration.Webhooks[0].ClientConfig.CABundle = certificateToPem(after.bundle...)
	_, err = webhooks.Update(ctx, configuration, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, changed.RenewTLS(ctx))
	assertMovedOver(t, readState(t, changed), ECDSA)
}

func TestWebhookCAPublishedByURL(t *testing.T) {
	t.Parallel()
	_, ca, err := generateCA(nil, day, ECDSA)
	require.NoError(t, err)
	tests := []struct {
		server    string
		url       string
		published bool
	}{
		{server: "example.com:9443", url: "https://example.com:9443"},
		{server: "example.com:9443", url: "https://example.com:9443/"},
		{server: "example.com:9443", url: "https://example.com:9443/validate"},
		// other spellings of the same server
		{server: "example.com:9443", url: "HTTPS://EXAMPLE.COM:9443/validate"},
		{server: "Example.com:9443", url: "https://example.com.:9443/validate"},
		{server: "example.com", url: "https://example.com:443/validate"},
		{server: "example.com:443", url: "https://EXAMPLE.com/validate"},
		{server: "[2001:db8::1]:9443", url: "https://[2001:DB8:0::1]:9443/validate"},
		{server: "example.com", url: "https://example.com:0443/validate"},
		{server: "example.com:09443", url: "https://example.com:9443/validate"},
		// a URL can still name the service while an install moves from one form to the other
		{server: "example.com:9443", url: "https://kyverno-svc.kyverno.svc/validate"},
		{server: "", url: "https://kyverno-svc.kyverno.svc:443/validate"},
		{server: "", url: "https://kyverno-svc.kyverno.svc.cluster.local/validate"},
		{server: "", url: "https://kyverno-svc/validate"},
		{server: "", url: "https://kyverno-svc.kyverno:9443/validate"},
		{server: "", url: "https://kyverno-svc.kyverno.svc:9443/validate"},
		// other servers don't have to trust our CA
		{server: "", url: "https://example.com/validate", published: true},
		{server: "", url: "https://other-svc.kyverno.svc/validate", published: true},
		{server: "", url: "https://kyverno-svc.other/validate", published: true},
		{server: "example.com:9443", url: "https://example.com:94430/validate", published: true},
		{server: "example.com:9443", url: "https://example.com:9443.other.example", published: true},
		{server: "example.com:9443", url: "https://example.com/validate", published: true},
		{server: "example.com", url: "https://other.example.com/validate", published: true},
	}
	for _, tt := range tests {
		t.Run(tt.server+" "+tt.url, func(t *testing.T) {
			t.Parallel()
			clientset := fake.NewClientset(&admissionregistrationv1.ValidatingWebhookConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: "kyverno"},
				Webhooks: []admissionregistrationv1.ValidatingWebhook{{
					Name:         "validate.kyverno.svc",
					ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &tt.url},
				}},
			})
			check := WebhookCAPublished(clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations(), nil, tt.server, "kyverno", "kyverno-svc")
			got, err := check(context.Background(), ca)
			require.NoError(t, err)
			assert.Equal(t, tt.published, got)
		})
	}
}

// With a server address set, a configuration still referencing the service calls this server too.
func TestWebhookCAPublishedByServiceWithServer(t *testing.T) {
	t.Parallel()
	_, ca, err := generateCA(nil, day, ECDSA)
	require.NoError(t, err)
	for service, published := range map[string]bool{"kyverno-svc": false, "other-svc": true} {
		clientset := fake.NewClientset(&admissionregistrationv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "kyverno"},
			Webhooks: []admissionregistrationv1.ValidatingWebhook{{
				Name:         "validate.kyverno.svc",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{Namespace: "kyverno", Name: service}},
			}},
		})
		check := WebhookCAPublished(clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations(), nil, "example.com:9443", "kyverno", "kyverno-svc")
		got, err := check(context.Background(), ca)
		require.NoError(t, err)
		assert.Equal(t, published, got, service)
	}
}

// While the new CA is unpublished, clients only trust the old one, so every certificate issued has to come from it.
func TestCertRenewerKeyAlgorithmChangeUnpublishedCA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, renewer := existingInstall(t, RSA, 365*day, 40*time.Hour)
	published := false
	changed := renewer(ECDSA, 15*day, CertRenewalInterval).WithCAPublishedCheck(
		func(context.Context, *x509.Certificate) (bool, error) { return published, nil })
	_, oldKey, _, err := changed.decodeCASecret(ctx)
	require.NoError(t, err)

	// the serving certificate is due, so it is renewed early under the old CA
	before, after := renew(t, changed)
	oldCA := before.bundle[0]
	assert.Equal(t, ECDSA, after.caAlgorithm)
	require.Len(t, after.bundle, 2)
	assert.NotEqual(t, before.leaf.Raw, after.leaf.Raw)
	assert.True(t, validateCert(time.Now(), after.leaf, oldCA))

	// old enough but unpublished, and the certificate is no longer due: nothing to do
	ageNewestCA(t, changed, 49*time.Hour)
	before, after = renew(t, changed)
	assert.Equal(t, before, after)

	// a certificate that stopped verifying is replaced under the old CA
	key, expired, err := generateTLS("", oldCA, oldKey, -time.Minute, "kyverno-svc", []string{"kyverno-svc.kyverno.svc"}, RSA)
	require.NoError(t, err)
	require.NoError(t, changed.writeTLSSecret(ctx, key, expired))
	require.NoError(t, changed.RenewTLS(ctx))
	assert.True(t, validateCert(time.Now(), readState(t, changed).leaf, oldCA))

	published = true
	require.NoError(t, changed.RenewTLS(ctx))
	assertMovedOver(t, readState(t, changed), ECDSA)
}

func TestCertRenewerKeyAlgorithmChangeUnpublishedCAWithoutServingSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
	unpublished := func(context.Context, *x509.Certificate) (bool, error) { return false, nil }
	// changed and changed back before publication: the CA behind the serving certificate is still the first one
	renew(t, renewer(ECDSA, 15*day, CertRenewalInterval).WithCAPublishedCheck(unpublished))
	changed := renewer(RSA, 15*day, CertRenewalInterval).WithCAPublishedCheck(unpublished)
	_, after := renew(t, changed)
	require.Len(t, after.bundle, 3)

	require.NoError(t, clientset.CoreV1().Secrets("kyverno").Delete(ctx, "tls", metav1.DeleteOptions{}))
	require.NoError(t, changed.RenewTLS(ctx))
	assert.True(t, validateCert(time.Now(), readState(t, changed).leaf, after.bundle[0]))
}

func TestCertRenewerKeyAlgorithmChangeRemovesExpiredPreviousCA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
	changed := renewer(ECDSA, 15*day, CertRenewalInterval)
	_, oldKey, _, err := changed.decodeCASecret(ctx)
	require.NoError(t, err)
	renew(t, changed)

	// the CA behind the retained key expires while its replacement is still valid
	_, caKey, certs, err := changed.decodeCASecret(ctx)
	require.NoError(t, err)
	require.Len(t, certs, 2)
	_, expired, err := generateCA(oldKey, -time.Hour, RSA)
	require.NoError(t, err)
	require.NoError(t, changed.writeCASecret(ctx, caKey, expired, certs[1]))

	require.NoError(t, changed.RenewCA(ctx))
	secret, err := clientset.CoreV1().Secrets("kyverno").Get(ctx, "ca", metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, secret.Data, previousCAKey)
	assert.Equal(t, []*x509.Certificate{certs[1]}, pemToCertificates(secret.Data[corev1.TLSCertKey]))
}

func TestCertRenewerKeyAlgorithmChangeRemovesOtherExpiredCAs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
	changed := renewer(ECDSA, 15*day, CertRenewalInterval)
	renew(t, changed)

	// a third CA in the bundle expires while the one behind the retained key is still valid
	_, caKey, certs, err := changed.decodeCASecret(ctx)
	require.NoError(t, err)
	require.Len(t, certs, 2)
	_, expired, err := generateCA(nil, -time.Hour, RSA)
	require.NoError(t, err)
	require.NoError(t, changed.writeCASecret(ctx, caKey, expired, certs[0], certs[1]))

	require.NoError(t, changed.RenewCA(ctx))
	secret, err := clientset.CoreV1().Secrets("kyverno").Get(ctx, "ca", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, secret.Data, previousCAKey)
	assert.Equal(t, certs, pemToCertificates(secret.Data[corev1.TLSCertKey]))
}

// A due CA renewal must not drop the CA the clients still depend on while the new one is unpublished.
func TestCertRenewerKeyAlgorithmChangeUnpublishedCADuringCARenewal(t *testing.T) {
	t.Parallel()
	_, renewer := existingInstall(t, RSA, 365*day, 365*day)
	unpublished := func(context.Context, *x509.Certificate) (bool, error) { return false, nil }
	_, migrated := renew(t, renewer(ECDSA, 15*day, CertRenewalInterval).WithCAPublishedCheck(unpublished))
	oldCA := migrated.bundle[0]

	// every CA is now inside the renewal window, while the old one is still valid
	due := renewer(ECDSA, 400*day, CertRenewalInterval).WithCAPublishedCheck(unpublished)
	_, after := renew(t, due)
	require.Len(t, after.bundle, 2)
	assert.Equal(t, oldCA.Raw, after.bundle[0].Raw)
	assert.NotEqual(t, migrated.bundle[1].Raw, after.bundle[1].Raw)
	assert.True(t, validateCert(time.Now(), after.leaf, oldCA))
}

// A retained CA that expires before the new one is published leaves nothing to renew under: the new CA signs,
// and says so, whatever state the serving certificate is in. The controller runs RenewCA first, which already
// drops the CA and its key.
func TestCertRenewerKeyAlgorithmChangePreviousCAExpiresUnpublished(t *testing.T) {
	t.Parallel()
	tests := map[string]func(t *testing.T, clientset *fake.Clientset, r *certRenewer, oldCA *x509.Certificate, oldKey crypto.PrivateKey){
		"serving certificate valid": func(*testing.T, *fake.Clientset, *certRenewer, *x509.Certificate, crypto.PrivateKey) {},
		"serving secret missing": func(t *testing.T, clientset *fake.Clientset, _ *certRenewer, _ *x509.Certificate, _ crypto.PrivateKey) {
			require.NoError(t, clientset.CoreV1().Secrets("kyverno").Delete(context.Background(), "tls", metav1.DeleteOptions{}))
		},
		"serving certificate expired": func(t *testing.T, _ *fake.Clientset, r *certRenewer, oldCA *x509.Certificate, oldKey crypto.PrivateKey) {
			key, cert, err := generateTLS(r.server, oldCA, oldKey, -time.Hour, r.commonName, r.dnsNames, RSA)
			require.NoError(t, err)
			require.NoError(t, r.writeTLSSecret(context.Background(), key, cert))
		},
	}
	for name, breakServing := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
			unpublished := func(context.Context, *x509.Certificate) (bool, error) { return false, nil }
			changed := renewer(ECDSA, 15*day, CertRenewalInterval).WithCAPublishedCheck(unpublished)
			var logs strings.Builder
			changed.logger = funcr.New(func(_, args string) { logs.WriteString(args) }, funcr.Options{})
			_, oldKey, _, err := changed.decodeCASecret(ctx)
			require.NoError(t, err)
			_, migrated := renew(t, changed)
			require.Empty(t, logs.String())

			_, caKey, certs, err := changed.decodeCASecret(ctx)
			require.NoError(t, err)
			_, expired, err := generateCA(oldKey, -time.Hour, RSA)
			require.NoError(t, err)
			require.NoError(t, changed.writeCASecret(ctx, caKey, expired, certs[1]))
			breakServing(t, clientset, changed, certs[0], oldKey)

			require.NoError(t, changed.RenewCA(ctx))
			require.NoError(t, changed.RenewTLS(ctx))
			assert.Contains(t, logs.String(), "expired before the new CA was published")
			assert.True(t, validateCert(time.Now(), readState(t, changed).leaf, migrated.bundle[1]))
		})
	}
}

func TestCertRenewerKeyAlgorithmChangeUnmanagedSecrets(t *testing.T) {
	t.Parallel()
	tests := map[string][]string{"both": {"ca", "tls"}, "CA only": {"ca"}, "serving certificate only": {"tls"}}
	for name, unmanaged := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
			secrets := clientset.CoreV1().Secrets("kyverno")
			for _, name := range unmanaged {
				secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
				require.NoError(t, err)
				secret.Labels = nil
				_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
				require.NoError(t, err)
			}

			before, after := renew(t, renewer(ECDSA, 15*day, CertRenewalInterval))
			assert.Equal(t, before, after)
		})
	}
}

func TestRenewTLSDoesNotOverwriteChainedSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
	secrets := clientset.CoreV1().Secrets("kyverno")

	_, _, caCerts, err := renewer(RSA, 15*day, CertRenewalInterval).decodeCASecret(ctx)
	require.NoError(t, err)
	secret, err := secrets.Get(ctx, "tls", metav1.GetOptions{})
	require.NoError(t, err)
	secret.Labels = nil
	chainPEM := append(append([]byte{}, secret.Data[corev1.TLSCertKey]...), certificateToPem(caCerts[0])...)
	secret.Data[corev1.TLSCertKey] = chainPEM
	_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
	require.NoError(t, err)

	r := renewer(RSA, 15*day, CertRenewalInterval)
	gotSecret, _, gotCert, err := r.decodeTLSSecret(ctx)
	require.ErrorIs(t, err, errCertChain)
	assert.Contains(t, err.Error(), "found 2")
	assert.NotNil(t, gotSecret)
	assert.Nil(t, gotCert)

	valid, err := r.ValidateCert(ctx)
	assert.False(t, valid)
	require.ErrorIs(t, err, errCertChain)

	require.ErrorIs(t, r.RenewTLS(ctx), errCertChain)
	after, err := secrets.Get(ctx, "tls", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, chainPEM, after.Data[corev1.TLSCertKey])
}

func makeChainedTLSSecret(t *testing.T, clientset *fake.Clientset, r *certRenewer, managed bool) []byte {
	t.Helper()
	ctx := context.Background()
	secrets := clientset.CoreV1().Secrets("kyverno")
	_, _, caCerts, err := r.decodeCASecret(ctx)
	require.NoError(t, err)
	secret, err := secrets.Get(ctx, "tls", metav1.GetOptions{})
	require.NoError(t, err)
	if !managed {
		secret.Labels = nil
	}
	chainPEM := append(append([]byte{}, secret.Data[corev1.TLSCertKey]...), certificateToPem(caCerts[0])...)
	secret.Data[corev1.TLSCertKey] = chainPEM
	_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
	require.NoError(t, err)
	return chainPEM
}

func TestManagedChainedTLSSecret(t *testing.T) {
	t.Parallel()

	t.Run("RenewTLS regenerates managed chained secret", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
		r := renewer(RSA, 15*day, CertRenewalInterval)
		makeChainedTLSSecret(t, clientset, r, true)

		valid, err := r.ValidateCert(ctx)
		require.NoError(t, err)
		assert.False(t, valid)

		require.NoError(t, r.RenewTLS(ctx))
		state := readState(t, r)
		require.NotNil(t, state.leaf)
		assert.True(t, validateCert(time.Now(), state.leaf, state.bundle...))
	})

	t.Run("RenewCA rotates CA and regenerates managed chained secret", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		clientset, renewer := existingInstall(t, RSA, 20*time.Hour, 365*day)
		r := renewer(RSA, 15*day, CertRenewalInterval)
		makeChainedTLSSecret(t, clientset, r, true)

		require.NoError(t, r.RenewCA(ctx))
		state := readState(t, r)
		require.NotNil(t, state.leaf)
		assert.True(t, validateCert(time.Now(), state.leaf, state.bundle...))
	})

	t.Run("migrateCAKey skips when managed TLS secret contains a chain", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
		changed := renewer(ECDSA, 15*day, CertRenewalInterval)
		chainPEM := makeChainedTLSSecret(t, clientset, changed, true)

		require.NoError(t, changed.RenewCA(ctx))
		_, caKey, caCerts, err := changed.decodeCASecret(ctx)
		require.NoError(t, err)
		assert.Equal(t, RSA, getKeyAlgorithm(caKey))
		assert.Len(t, caCerts, 1)

		after, err := clientset.CoreV1().Secrets("kyverno").Get(ctx, "tls", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, chainPEM, after.Data[corev1.TLSCertKey])
	})

	t.Run("migrateCAKey skips when unmanaged TLS secret contains a chain", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		clientset, renewer := existingInstall(t, RSA, 365*day, 365*day)
		changed := renewer(ECDSA, 15*day, CertRenewalInterval)
		chainPEM := makeChainedTLSSecret(t, clientset, changed, false)

		require.NoError(t, changed.RenewCA(ctx))
		_, caKey, caCerts, err := changed.decodeCASecret(ctx)
		require.NoError(t, err)
		assert.Equal(t, RSA, getKeyAlgorithm(caKey))
		assert.Len(t, caCerts, 1)

		after, err := clientset.CoreV1().Secrets("kyverno").Get(ctx, "tls", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, chainPEM, after.Data[corev1.TLSCertKey])
	})
}
