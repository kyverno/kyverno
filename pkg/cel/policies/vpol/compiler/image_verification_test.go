package compiler

import (
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

func TestImageVerificationSecretsAreScopedToPolicyNamespace(t *testing.T) {
	t.Parallel()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, ns := range []string{"team-a", "kyverno"} {
		require.NoError(t, indexer.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "creds"}}))
	}
	c := NewCompiler(WithImageVerification(corev1listers.NewSecretLister(indexer), nil))

	tests := []struct {
		name        string
		policy      policiesv1beta1.ValidatingPolicyLike
		readable    []string
		notReadable []string
	}{
		{
			name:        "namespaced policy",
			policy:      &policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "team-a"}},
			readable:    []string{"team-a"},
			notReadable: []string{"kyverno"},
		},
		{
			name:     "cluster policy",
			policy:   &policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p"}},
			readable: []string{"team-a", "kyverno"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			compiled, errs := c.Compile(tt.policy, nil)
			require.Empty(t, errs)
			require.NotNil(t, compiled.imageVerification)
			secrets := compiled.imageVerification.secrets
			for _, ns := range tt.readable {
				_, err := secrets.Secrets(ns).Get("creds")
				assert.NoError(t, err, "namespace %s", ns)
			}
			for _, ns := range tt.notReadable {
				_, err := secrets.Secrets(ns).Get("creds")
				assert.Error(t, err, "namespace %s", ns)
			}
		})
	}
}

func Test_admittedResource(t *testing.T) {
	t.Parallel()
	pod := map[string]any{"kind": "Pod", "metadata": map[string]any{"name": "p", "namespace": "team-a"}}
	assert.Equal(t, "p", admittedResource(pod, nil).GetName())
	assert.Equal(t, "p", admittedResource(map[string]any{}, pod).GetName(), "a delete request falls back to the old object")
	assert.Nil(t, admittedResource(nil, nil))
	assert.Nil(t, admittedResource("not an object", nil))
}
