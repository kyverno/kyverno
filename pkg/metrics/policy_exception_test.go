package metrics

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func gaugePoints(t *testing.T, reader sdkmetric.Reader, name string) []metricdata.DataPoint[int64] {
	t.Helper()
	var rm metricdata.ResourceMetrics
	assert.NoError(t, reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, inst := range sm.Metrics {
			if inst.Name == name {
				return inst.Data.(metricdata.Gauge[int64]).DataPoints
			}
		}
	}
	return nil
}

func TestPolicyExceptionMetrics_InfoAndExpiresAt(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	m := &policyExceptionMetrics{logger: logr.Discard()}
	expires := time.Unix(1893456000, 0)
	// current drives the callback so a second collect can simulate a deleted exception.
	current := []string{"a", "b"}
	m.callback = func(ctx context.Context, observer metric.Observer) error {
		for _, name := range current {
			m.ObserveInfo(ctx, observer, "ns", name, "ValidatingPolicy", "pol")
		}
		m.ObserveExpiresAt(ctx, observer, "ns", "a", expires)
		return nil
	}
	m.init(meter)

	info := gaugePoints(t, reader, "kyverno_policy_exception_info")
	assert.Len(t, info, 2)
	for _, dp := range info {
		assert.Equal(t, int64(1), dp.Value)
		assert.Equal(t, 4, dp.Attributes.Len())
		v, _ := attrValue(dp, "policy_kind")
		assert.Equal(t, "ValidatingPolicy", v)
	}
	exp := gaugePoints(t, reader, "kyverno_policy_exception_expires_at")
	assert.Len(t, exp, 1)
	assert.Equal(t, expires.Unix(), exp[0].Value)
	assert.Equal(t, 2, exp[0].Attributes.Len())

	// Stale series disappear once the callback stops observing them.
	current = []string{"b"}
	info = gaugePoints(t, reader, "kyverno_policy_exception_info")
	assert.Len(t, info, 1)
	name, _ := attrValue(info[0], "exception_name")
	assert.Equal(t, "b", name)
}

func TestPolicyExceptionMetrics_ReinitReregistersCallback(t *testing.T) {
	t.Parallel()
	newMeter := func() (sdkmetric.Reader, metric.Meter) {
		reader := sdkmetric.NewManualReader()
		return reader, sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	}
	m := &policyExceptionMetrics{logger: logr.Discard()}
	_, meter1 := newMeter()
	m.init(meter1)
	// The controller registers after the first init, as in production.
	_, err := m.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		m.ObserveInfo(ctx, observer, "ns", "a", "ValidatingPolicy", "pol")
		return nil
	})
	assert.NoError(t, err)

	// A meter-provider re-init must carry the stored callback to the new meter.
	reader2, meter2 := newMeter()
	m.init(meter2)
	assert.Len(t, gaugePoints(t, reader2, "kyverno_policy_exception_info"), 1)
}
