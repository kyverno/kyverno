package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestConfiguration_GetMaxContextSize_Default(t *testing.T) {
	cfg := NewDefaultConfiguration(false)
	// Verify default value is initialized in constructor
	assert.Equal(t, DefaultMaxContextSize, cfg.GetMaxContextSize())

	// Load with nil configmap to trigger unload which sets defaults
	cfg.Load(nil)

	assert.Equal(t, DefaultMaxContextSize, cfg.GetMaxContextSize())
}

func TestConfiguration_GetMaxContextSize_FromConfigMap(t *testing.T) {
	cfg := NewDefaultConfiguration(false)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kyverno",
			Namespace: "kyverno",
		},
		Data: map[string]string{
			"maxContextSize": "4194304", // 4MB
		},
	}

	cfg.Load(cm)

	assert.Equal(t, int64(4194304), cfg.GetMaxContextSize())
}

func TestConfiguration_GetMaxContextSize_InvalidValue(t *testing.T) {
	cfg := NewDefaultConfiguration(false)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kyverno",
			Namespace: "kyverno",
		},
		Data: map[string]string{
			"maxContextSize": "invalid",
		},
	}

	cfg.Load(cm)

	// Should fall back to default on parse error
	assert.Equal(t, DefaultMaxContextSize, cfg.GetMaxContextSize())
}

func TestConfiguration_GetMaxContextSize_NotSet(t *testing.T) {
	cfg := NewDefaultConfiguration(false)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kyverno",
			Namespace: "kyverno",
		},
		Data: map[string]string{},
	}

	cfg.Load(cm)

	// Should use default when not set
	assert.Equal(t, DefaultMaxContextSize, cfg.GetMaxContextSize())
}

func TestConfiguration_GetMaxContextSize_ZeroDisablesLimit(t *testing.T) {
	cfg := NewDefaultConfiguration(false)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kyverno",
			Namespace: "kyverno",
		},
		Data: map[string]string{
			"maxContextSize": "0",
		},
	}

	cfg.Load(cm)

	// Zero should be valid and disable the limit
	assert.Equal(t, int64(0), cfg.GetMaxContextSize())
}

func TestConfiguration_GetSuccessEventActions_Default(t *testing.T) {
	cfg := NewDefaultConfiguration(false)
	assert.Equal(t, 0, cfg.GetSuccessEventActions().Len())
}

func TestConfiguration_GetSuccessEventActions_Unload(t *testing.T) {
	cfg := NewDefaultConfiguration(false)
	cfg.Load(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
		Data:       map[string]string{"successEventActions": "Resource Mutated"},
	})
	assert.True(t, cfg.GetSuccessEventActions().Has("Resource Mutated"))

	// unload should reset to empty
	cfg.Load(nil)
	assert.Equal(t, 0, cfg.GetSuccessEventActions().Len())
}

func TestConfiguration_GetSuccessEventActions_FromConfigMap(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		expected sets.Set[string]
	}{
		{"single action", "Resource Mutated", sets.New("Resource Mutated")},
		{"multiple actions", "Resource Mutated,Resource Passed", sets.New("Resource Mutated", "Resource Passed")},
		{"whitespace trimmed", " Resource Mutated , Resource Passed ", sets.New("Resource Mutated", "Resource Passed")},
		{"empty string", "", sets.New[string]()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := NewDefaultConfiguration(false)
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
				Data:       map[string]string{"successEventActions": tt.value},
			}
			cfg.Load(cm)
			assert.Equal(t, tt.expected, cfg.GetSuccessEventActions())
		})
	}
}

func TestConfiguration_GetSuccessEventActions_NotSet(t *testing.T) {
	cfg := NewDefaultConfiguration(false)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
		Data:       map[string]string{},
	}
	cfg.Load(cm)
	assert.Equal(t, 0, cfg.GetSuccessEventActions().Len())
}

func TestConfiguration_GetMaxContextSize_KubernetesQuantityFormat(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		expected int64
	}{
		{"100Mi", "100Mi", 100 * 1024 * 1024},
		{"4Mi", "4Mi", 4 * 1024 * 1024},
		{"1Gi", "1Gi", 1024 * 1024 * 1024},
		{"500Ki", "500Ki", 500 * 1024},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := NewDefaultConfiguration(false)

			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kyverno",
					Namespace: "kyverno",
				},
				Data: map[string]string{
					"maxContextSize": tt.value,
				},
			}

			cfg.Load(cm)

			assert.Equal(t, tt.expected, cfg.GetMaxContextSize())
		})
	}
}

func TestConfiguration_GetUpdateRequestCleanupTTL_InvalidValue(t *testing.T) {
	cfg := NewDefaultConfiguration(false)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kyverno",
			Namespace: "kyverno",
		},
		Data: map[string]string{
			"updateRequestCleanupTTL": "invalid-ttl",
		},
	}

	cfg.Load(cm)

	// Should fall back to empty string on parse error
	assert.Equal(t, "", cfg.GetUpdateRequestCleanupTTL())
}

func TestConfiguration_GetUpdateRequestCleanupTTL_Unload(t *testing.T) {
	cfg := NewDefaultConfiguration(false)
	cfg.Load(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
		Data:       map[string]string{"updateRequestCleanupTTL": "1h"},
	})
	assert.Equal(t, "1h", cfg.GetUpdateRequestCleanupTTL())

	// unload should reset to empty string
	cfg.Load(nil)
	assert.Equal(t, "", cfg.GetUpdateRequestCleanupTTL())
}

func TestConfiguration_GetUpdateRequestThreshold(t *testing.T) {
	cfg := NewDefaultConfiguration(false)
	assert.Equal(t, int64(UpdateRequestThreshold), cfg.GetUpdateRequestThreshold())

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
		Data: map[string]string{
			"updateRequestThreshold": "500",
		},
	}
	cfg.Load(cm)
	assert.Equal(t, int64(500), cfg.GetUpdateRequestThreshold())

	// Invalid value falls back to default
	cmInvalid := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
		Data: map[string]string{
			"updateRequestThreshold": "invalid",
		},
	}
	cfg.Load(cmInvalid)
	assert.Equal(t, int64(UpdateRequestThreshold), cfg.GetUpdateRequestThreshold())
}

func TestConfiguration_Unload_ResetsUpdateRequestThresholdAndMatchConditions(t *testing.T) {
	cfg := NewDefaultConfiguration(false)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
		Data: map[string]string{
			"updateRequestThreshold": "250",
			"matchConditions":        `[{"name":"test-condition","expression":"true"}]`,
		},
	}
	cfg.Load(cm)
	assert.Equal(t, int64(250), cfg.GetUpdateRequestThreshold())
	assert.Len(t, cfg.GetMatchConditions(), 1)

	// Unload by passing nil
	cfg.Load(nil)
	assert.Equal(t, int64(UpdateRequestThreshold), cfg.GetUpdateRequestThreshold())
	assert.Nil(t, cfg.GetMatchConditions())
}

func TestConfiguration_IsGenerateLabelTrustedUsername(t *testing.T) {
	cfg := NewDefaultConfiguration(false)
	assert.False(t, cfg.IsGenerateLabelTrustedUsername(""))
	assert.False(t, cfg.IsGenerateLabelTrustedUsername("system:serviceaccount:custom-ns:controller-a"))

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
		Data: map[string]string{
			"generateLabelTrustedUsernames": " system:serviceaccount:custom-ns:controller-a , , system:serviceaccount:ops:controller-b , system:serviceaccount:custom-ns:controller-a ",
		},
	}
	cfg.Load(cm)
	assert.True(t, cfg.IsGenerateLabelTrustedUsername("system:serviceaccount:custom-ns:controller-a"))
	assert.True(t, cfg.IsGenerateLabelTrustedUsername("system:serviceaccount:ops:controller-b"))
	assert.False(t, cfg.IsGenerateLabelTrustedUsername("system:serviceaccount:attacker:spoof"))
	assert.False(t, cfg.IsGenerateLabelTrustedUsername(""))

	// Reloading with nil Data resets to empty
	cfg.Load(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
		Data:       nil,
	})
	assert.False(t, cfg.IsGenerateLabelTrustedUsername("system:serviceaccount:custom-ns:controller-a"))

	// Reloading without the key resets to empty
	cfg.Load(cm)
	cfg.Load(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kyverno", Namespace: "kyverno"},
		Data:       map[string]string{},
	})
	assert.False(t, cfg.IsGenerateLabelTrustedUsername("system:serviceaccount:custom-ns:controller-a"))

	// Reload and then unload via Load(nil) resets to empty
	cfg.Load(cm)
	assert.True(t, cfg.IsGenerateLabelTrustedUsername("system:serviceaccount:custom-ns:controller-a"))
	cfg.Load(nil)
	assert.False(t, cfg.IsGenerateLabelTrustedUsername("system:serviceaccount:custom-ns:controller-a"))
}

func TestConfiguration_GetDefaultRegistry(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "hostname only", value: "registry.example.com", want: "registry.example.com"},
		{name: "hostname with port", value: "registry.example.com:5000", want: "registry.example.com:5000"},
		{name: "localhost with port", value: "localhost:5000", want: "localhost:5000"},
		{name: "hostname with port and path", value: "registry.example.com:5000/myorg", want: "registry.example.com:5000/myorg"},
		{name: "invalid empty port", value: "registry.example.com:", want: "docker.io"},
		{name: "invalid non-numeric port", value: "registry.example.com:abc", want: "docker.io"},
		{name: "invalid out-of-range port", value: "registry.example.com:70000", want: "docker.io"},
		{name: "invalid hostname with port", value: "not a host:5000", want: "docker.io"},
		{name: "empty value", value: "", want: "docker.io"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := NewDefaultConfiguration(false)
			cfg.Load(&corev1.ConfigMap{Data: map[string]string{"defaultRegistry": tc.value}})
			assert.Equal(t, tc.want, cfg.GetDefaultRegistry())
		})
	}
}
