package tls

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const day = 24 * time.Hour

type renewerFactory func(algorithm KeyAlgorithm, caValidity, tlsValidity, renewBefore, interval time.Duration) *certRenewer

// existingInstall creates the CA and serving certificate secrets with the given algorithm.
func existingInstall(t *testing.T, algorithm KeyAlgorithm, caValidity, tlsValidity time.Duration) (*fake.Clientset, renewerFactory) {
	t.Helper()
	ctx := context.Background()
	clientset := fake.NewClientset()
	secrets := clientset.CoreV1().Secrets("kyverno")
	renewer := func(algorithm KeyAlgorithm, caValidity, tlsValidity, renewBefore, interval time.Duration) *certRenewer {
		return NewCertRenewer(secrets, interval, caValidity, tlsValidity, renewBefore,
			"", "kyverno-svc", []string{"kyverno-svc.kyverno.svc"}, "kyverno", "ca", "tls", algorithm)
	}
	old := renewer(algorithm, caValidity, tlsValidity, 0, CertRenewalInterval)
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
	return clientset, renewer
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

				// existing install with 10 days left on its CA
				clientset, renewer := existingInstall(t, from, 10*day, 365*day)
				old := renewer(from, 10*day, 365*day, 0, CertRenewalInterval)
				_, _, oldCerts, err := old.decodeCASecret(ctx)
				require.NoError(t, err)
				_, _, oldLeaf, err := old.decodeTLSSecret(ctx)
				require.NoError(t, err)

				// not due yet: nothing changes
				early := renewer(to, 365*day, 365*day, 5*day, CertRenewalInterval)
				require.NoError(t, early.RenewCA(ctx))
				_, key, certs, err := early.decodeCASecret(ctx)
				require.NoError(t, err)
				assert.Equal(t, from, getKeyAlgorithm(key))
				assert.Len(t, certs, 1)

				// due, but storing the new CA fails: the stored key and bundle are left as they were
				due := renewer(to, 365*day, 365*day, 15*day, CertRenewalInterval)
				failWrite := true
				clientset.PrependReactor("update", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
					update, ok := action.(k8stesting.UpdateAction)
					if !ok {
						return false, nil, nil
					}
					if secret, ok := update.GetObject().(*corev1.Secret); ok && failWrite && secret.Name == "ca" {
						return true, nil, errors.New("update rejected")
					}
					return false, nil, nil
				})
				require.Error(t, due.RenewCA(ctx))
				_, key, certs, err = due.decodeCASecret(ctx)
				require.NoError(t, err)
				assert.Equal(t, from, getKeyAlgorithm(key))
				require.Len(t, certs, 1)
				assert.Equal(t, oldCerts[0].Raw, certs[0].Raw)
				failWrite = false

				// retry: new CA key, old CA kept, serving certificate untouched while the bundle propagates
				require.NoError(t, due.RenewCA(ctx))
				require.NoError(t, due.RenewTLS(ctx))
				_, key, certs, err = due.decodeCASecret(ctx)
				require.NoError(t, err)
				assert.Equal(t, to, getKeyAlgorithm(key))
				require.Len(t, certs, 2)
				assert.Equal(t, oldCerts[0].Raw, certs[0].Raw)
				_, _, leaf, err := due.decodeTLSSecret(ctx)
				require.NoError(t, err)
				assert.Equal(t, oldLeaf.Raw, leaf.Raw)
				assert.True(t, validateCert(time.Now(), leaf, certs...))

				// old CA about to expire (simulated with a wider interval): re-signed by the new CA
				late := renewer(to, 365*day, 365*day, 15*day, 6*day)
				require.NoError(t, late.RenewTLS(ctx))
				_, key, leaf, err = late.decodeTLSSecret(ctx)
				require.NoError(t, err)
				assert.Equal(t, to, getKeyAlgorithm(key))
				assert.True(t, validateCert(time.Now(), leaf, certs[1]))
			})
		}
	}
}

func TestCertRenewerKeyAlgorithmChangeServingCertificateDueFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, renewer := existingInstall(t, RSA, 365*day, 10*day)
	changed := renewer(ECDSA, 365*day, 150*day, 15*day, CertRenewalInterval)

	require.NoError(t, changed.RenewCA(ctx))
	require.NoError(t, changed.RenewTLS(ctx))

	// the CA is not due, so it keeps its key and signs a serving certificate with the new algorithm
	_, caKey, caCerts, err := changed.decodeCASecret(ctx)
	require.NoError(t, err)
	assert.Equal(t, RSA, getKeyAlgorithm(caKey))
	require.Len(t, caCerts, 1)
	_, key, leaf, err := changed.decodeTLSSecret(ctx)
	require.NoError(t, err)
	assert.Equal(t, ECDSA, getKeyAlgorithm(key))
	assert.True(t, validateCert(time.Now(), leaf, caCerts...))
}

func TestCertRenewerKeyAlgorithmChangeShortRenewBefore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, renewer := existingInstall(t, RSA, 30*time.Hour, 365*day)
	changed := renewer(ECDSA, 365*day, 365*day, time.Hour, CertRenewalInterval)
	_, _, oldLeaf, err := changed.decodeTLSSecret(ctx)
	require.NoError(t, err)

	require.NoError(t, changed.RenewCA(ctx))
	require.NoError(t, changed.RenewTLS(ctx))

	// rotated ahead of the one hour window, leaving the old serving certificate in place for now
	_, caKey, caCerts, err := changed.decodeCASecret(ctx)
	require.NoError(t, err)
	assert.Equal(t, ECDSA, getKeyAlgorithm(caKey))
	assert.Len(t, caCerts, 2)
	_, _, leaf, err := changed.decodeTLSSecret(ctx)
	require.NoError(t, err)
	assert.Equal(t, oldLeaf.Raw, leaf.Raw)
}
