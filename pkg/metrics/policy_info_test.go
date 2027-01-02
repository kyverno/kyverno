package metrics

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

func TestPolicyInfoMetrics_InfoAndReady(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	m := &policyInfoMetrics{logger: logr.Discard()}
	// current drives the callback so a second collect can simulate a deleted policy.
	current := map[string]bool{"a": true, "b": false}
	m.callback = func(ctx context.Context, observer metric.Observer) error {
		for name, ready := range current {
			m.ObserveInfo(ctx, observer, "ValidatingPolicy", "ns", name, "Deny", "true")
			m.ObserveReady(ctx, observer, "ValidatingPolicy", "ns", name, ready)
		}
		return nil
	}
	m.init(meter)

	info := gaugePoints(t, reader, "kyverno_policy_info")
	assert.Len(t, info, 2)
	for _, dp := range info {
		assert.Equal(t, int64(1), dp.Value)
		assert.Equal(t, 5, dp.Attributes.Len())
		for label, want := range map[string]string{
			"policy_kind":            "ValidatingPolicy",
			"policy_namespace":       "ns",
			"policy_validation_mode": "Deny",
			"policy_background_mode": "true",
		} {
			got, _ := attrValue(dp, label)
			assert.Equal(t, want, got, label)
		}
	}
	ready := map[string]int64{}
	for _, dp := range gaugePoints(t, reader, "kyverno_policy_ready") {
		assert.Equal(t, 3, dp.Attributes.Len())
		name, _ := attrValue(dp, "policy_name")
		ready[name] = dp.Value
	}
	assert.Equal(t, map[string]int64{"a": 1, "b": 0}, ready)

	// Stale series disappear once the callback stops observing them.
	delete(current, "a")
	assert.Len(t, gaugePoints(t, reader, "kyverno_policy_info"), 1)
	assert.Len(t, gaugePoints(t, reader, "kyverno_policy_ready"), 1)
}

func TestPolicyInfoMetrics_ReinitReregistersCallback(t *testing.T) {
	t.Parallel()
	newMeter := func() (sdkmetric.Reader, metric.Meter) {
		reader := sdkmetric.NewManualReader()
		return reader, sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	}
	m := &policyInfoMetrics{logger: logr.Discard()}
	_, meter1 := newMeter()
	m.init(meter1)
	// The controller registers after the first init, as in production.
	_, err := m.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		m.ObserveInfo(ctx, observer, "GeneratingPolicy", "", "a", "", "")
		return nil
	})
	assert.NoError(t, err)

	// A meter-provider re-init must carry the stored callback to the new meter.
	reader2, meter2 := newMeter()
	m.init(meter2)
	assert.Len(t, gaugePoints(t, reader2, "kyverno_policy_info"), 1)
}

func TestPolicyInfoMetrics_RegisterCallbackBeforeInit(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	m := &policyInfoMetrics{logger: logr.Discard()}

	reg, err := m.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		m.ObserveInfo(ctx, observer, "ValidatingPolicy", "ns", "a", "Deny", "true")
		return nil
	})
	assert.NoError(t, err)
	assert.Nil(t, reg)

	m.init(meter)
	assert.Len(t, gaugePoints(t, reader, "kyverno_policy_info"), 1)
}
