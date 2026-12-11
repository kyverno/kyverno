package metrics

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	kconfig "github.com/kyverno/kyverno/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func collectIVPOLVerifyCacheMetrics(t *testing.T, record func(ImageValidatingMetrics)) map[string]int64 {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	config := NewMetricsConfigManager(logr.Discard(), kconfig.NewDefaultMetricsConfiguration())
	require.NoError(t, config.initializeMetrics(provider))

	record(config.IVPOLMetrics())

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	cacheCounts := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, inst := range sm.Metrics {
			if inst.Name != "kyverno_image_verify_cache_requests" {
				continue
			}
			sum, ok := inst.Data.(metricdata.Sum[int64])
			require.True(t, ok, "unexpected data type %T", inst.Data)
			for _, dp := range sum.DataPoints {
				op, _ := dp.Attributes.Value("operation")
				res, _ := dp.Attributes.Value("result")
				cacheCounts[op.AsString()+":"+res.AsString()] = dp.Value
			}
		}
	}
	return cacheCounts
}

func TestImageValidatingMetrics_CacheRequests(t *testing.T) {
	cacheCounts := collectIVPOLVerifyCacheMetrics(t, func(m ImageValidatingMetrics) {
		ctx := context.Background()
		m.RecordCacheRequest(ctx, "signature", ImageVerifyCacheHit)
		m.RecordCacheRequest(ctx, "signature", ImageVerifyCacheNegativeHit)
		m.RecordCacheRequest(ctx, "attestation", ImageVerifyCacheMiss)
		m.RecordCacheRequest(ctx, "attestation", ImageVerifyCacheError)
	})

	assert.Equal(t, map[string]int64{
		"signature:hit":          1,
		"signature:negative_hit": 1,
		"attestation:miss":       1,
		"attestation:error":      1,
	}, cacheCounts)
}

func TestImageValidatingMetrics_NilCountersNoop(t *testing.T) {
	m := &imageValidatingMetrics{logger: logr.Discard()}
	assert.NotPanics(t, func() {
		m.RecordCacheRequest(context.Background(), "signature", ImageVerifyCacheHit)
	})
}
