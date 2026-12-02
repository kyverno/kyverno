package tls

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestCertRenewerKeyAlgorithmChange(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	algorithms := []KeyAlgorithm{RSA, ECDSA, Ed25519}
	for _, from := range algorithms {
		for _, to := range algorithms {
			if from == to {
				continue
			}
			t.Run(string(from)+" to "+string(to), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				secrets := fake.NewClientset().CoreV1().Secrets("kyverno")
				renewer := func(algorithm KeyAlgorithm, caValidity, renewBefore, interval time.Duration) *certRenewer {
					return NewCertRenewer(secrets, interval, caValidity, 365*day, renewBefore,
						"", "kyverno-svc", []string{"kyverno-svc.kyverno.svc"}, "kyverno", "ca", "tls", algorithm)
				}

				// existing install with 10 days left on its CA
				old := renewer(from, 10*day, 0, CertRenewalInterval)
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
				_, _, oldCerts, err := old.decodeCASecret(ctx)
				require.NoError(t, err)
				_, _, oldLeaf, err := old.decodeTLSSecret(ctx)
				require.NoError(t, err)

				// not due yet: nothing changes
				early := renewer(to, 365*day, 5*day, CertRenewalInterval)
				require.NoError(t, early.RenewCA(ctx))
				_, key, certs, err := early.decodeCASecret(ctx)
				require.NoError(t, err)
				assert.Equal(t, from, getKeyAlgorithm(key))
				assert.Len(t, certs, 1)

				// due: new CA key, old CA kept, serving certificate untouched while the bundle propagates
				due := renewer(to, 365*day, 15*day, CertRenewalInterval)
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
				late := renewer(to, 365*day, 15*day, 6*day)
				require.NoError(t, late.RenewTLS(ctx))
				_, key, leaf, err = late.decodeTLSSecret(ctx)
				require.NoError(t, err)
				assert.Equal(t, to, getKeyAlgorithm(key))
				assert.True(t, validateCert(time.Now(), leaf, certs[1]))
			})
		}
	}
}
