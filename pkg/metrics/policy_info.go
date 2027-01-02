package metrics

import (
	"context"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

func GetPolicyInfoMetrics() PolicyInfoMetrics {
	if metricsConfig == nil {
		return nil
	}
	return metricsConfig.PolicyInfoMetrics()
}

// PolicyInfoMetrics reports an inventory of policies.kyverno.io policies and their readiness.
// Both instruments are gauges recomputed from informer state at scrape time, so every
// replica reports the same series and deleted policies disappear from the first scrape after the informer observes the delete.
type PolicyInfoMetrics interface {
	// ObserveInfo reports one series (value 1) per policy. The modes are empty for kinds that don't have them.
	ObserveInfo(ctx context.Context, observer metric.Observer, kind, namespace, name, validationMode, backgroundMode string)
	// ObserveReady reports status.conditionStatus.ready as 0 or 1.
	ObserveReady(ctx context.Context, observer metric.Observer, kind, namespace, name string, ready bool)
	RegisterCallback(f metric.Callback) (metric.Registration, error)
}

type policyInfoMetrics struct {
	infoMetric  metric.Int64ObservableGauge
	readyMetric metric.Int64ObservableGauge
	meter       metric.Meter
	callback    metric.Callback

	logger logr.Logger
}

func (m *policyInfoMetrics) init(meter metric.Meter) {
	var err error

	m.infoMetric, err = meter.Int64ObservableGauge(
		"kyverno_policy_info",
		metric.WithDescription("inventory of policies.kyverno.io policies, one series (value 1) per policy; reported identically by every replica, take the max across instances rather than summing"),
	)
	if err != nil {
		m.logger.Error(err, "Failed to create instrument, kyverno_policy_info")
	}

	m.readyMetric, err = meter.Int64ObservableGauge(
		"kyverno_policy_ready",
		metric.WithDescription("whether a policies.kyverno.io policy is ready (1) or not (0), only for policies with status.conditionStatus.ready set; reported identically by every replica, take the max across instances rather than summing"),
	)
	if err != nil {
		m.logger.Error(err, "Failed to create instrument, kyverno_policy_ready")
	}

	m.meter = meter

	if m.callback != nil {
		if _, err := m.meter.RegisterCallback(m.callback, m.infoMetric, m.readyMetric); err != nil {
			m.logger.Error(err, "failed to register callback for policy info metrics")
		}
	}
}

func (m *policyInfoMetrics) ObserveInfo(ctx context.Context, observer metric.Observer, kind, namespace, name, validationMode, backgroundMode string) {
	if m.infoMetric == nil {
		return
	}
	observer.ObserveInt64(m.infoMetric, 1, metric.WithAttributes(
		attribute.String("policy_kind", kind),
		attribute.String("policy_namespace", namespace),
		attribute.String("policy_name", name),
		attribute.String("policy_validation_mode", validationMode),
		attribute.String("policy_background_mode", backgroundMode),
	))
}

func (m *policyInfoMetrics) ObserveReady(ctx context.Context, observer metric.Observer, kind, namespace, name string, ready bool) {
	if m.readyMetric == nil {
		return
	}
	var value int64
	if ready {
		value = 1
	}
	observer.ObserveInt64(m.readyMetric, value, metric.WithAttributes(
		attribute.String("policy_kind", kind),
		attribute.String("policy_namespace", namespace),
		attribute.String("policy_name", name),
	))
}

func (m *policyInfoMetrics) RegisterCallback(f metric.Callback) (metric.Registration, error) {
	m.callback = f
	if m.meter == nil {
		return nil, nil
	}

	return m.meter.RegisterCallback(f, m.infoMetric, m.readyMetric)
}
