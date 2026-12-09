package metrics

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

func GetPolicyExceptionMetrics() PolicyExceptionMetrics {
	if metricsConfig == nil {
		return nil
	}
	return metricsConfig.PolicyExceptionMetrics()
}

// PolicyExceptionMetrics reports an inventory of policies.kyverno.io PolicyExceptions.
// Both instruments are gauges recomputed from informer state at scrape time, so every
// replica reports the same series and deleted exceptions disappear from the first scrape after the informer observes the delete.
// Labels are object identifiers only; never label with match conditions or images.
type PolicyExceptionMetrics interface {
	// ObserveInfo reports one series (value 1) per exception and referenced policy.
	ObserveInfo(ctx context.Context, observer metric.Observer, namespace, name, policyKind, policyName string)
	// ObserveExpiresAt reports the exception expiry as Unix seconds.
	ObserveExpiresAt(ctx context.Context, observer metric.Observer, namespace, name string, expiresAt time.Time)
	RegisterCallback(f metric.Callback) (metric.Registration, error)
}

type policyExceptionMetrics struct {
	infoMetric      metric.Int64ObservableGauge
	expiresAtMetric metric.Int64ObservableGauge
	meter           metric.Meter
	callback        metric.Callback

	logger logr.Logger
}

func (m *policyExceptionMetrics) init(meter metric.Meter) {
	var err error

	// No unit is set: the Prometheus exporter runs WithoutUnits, so the name stays as written.
	m.infoMetric, err = meter.Int64ObservableGauge(
		"kyverno_policy_exception_info",
		metric.WithDescription("inventory of PolicyExceptions, one series (value 1) per exception and referenced policy; reported identically by every replica, take the max across instances rather than summing"),
	)
	if err != nil {
		m.logger.Error(err, "Failed to create instrument, kyverno_policy_exception_info")
	}

	m.expiresAtMetric, err = meter.Int64ObservableGauge(
		"kyverno_policy_exception_expires_at",
		metric.WithDescription("expiry time of a PolicyException as Unix seconds, only for exceptions with spec.expiresAt set; reported identically by every replica, take the max across instances rather than summing"),
	)
	if err != nil {
		m.logger.Error(err, "Failed to create instrument, kyverno_policy_exception_expires_at")
	}

	m.meter = meter

	if m.callback != nil {
		if _, err := m.meter.RegisterCallback(m.callback, m.infoMetric, m.expiresAtMetric); err != nil {
			m.logger.Error(err, "failed to register callback for policy exception metrics")
		}
	}
}

func (m *policyExceptionMetrics) ObserveInfo(ctx context.Context, observer metric.Observer, namespace, name, policyKind, policyName string) {
	if m.infoMetric == nil {
		return
	}
	observer.ObserveInt64(m.infoMetric, 1, metric.WithAttributes(
		attribute.String("exception_namespace", namespace),
		attribute.String("exception_name", name),
		attribute.String("policy_kind", policyKind),
		attribute.String("policy_name", policyName),
	))
}

func (m *policyExceptionMetrics) ObserveExpiresAt(ctx context.Context, observer metric.Observer, namespace, name string, expiresAt time.Time) {
	if m.expiresAtMetric == nil {
		return
	}
	observer.ObserveInt64(m.expiresAtMetric, expiresAt.Unix(), metric.WithAttributes(
		attribute.String("exception_namespace", namespace),
		attribute.String("exception_name", name),
	))
}

func (m *policyExceptionMetrics) RegisterCallback(f metric.Callback) (metric.Registration, error) {
	if m.meter == nil {
		return nil, nil
	}

	m.callback = f
	return m.meter.RegisterCallback(f, m.infoMetric, m.expiresAtMetric)
}
