package metrics

import (
	"context"
	"strings"

	"github.com/go-logr/logr"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func GetImageValidatingMetrics() ImageValidatingMetrics {
	if metricsConfig == nil {
		return nil
	}

	return metricsConfig.IVPOLMetrics()
}

type ImageVerifyCacheResult string

const (
	ImageVerifyCacheHit         ImageVerifyCacheResult = "hit"
	ImageVerifyCacheNegativeHit ImageVerifyCacheResult = "negative_hit"
	ImageVerifyCacheMiss        ImageVerifyCacheResult = "miss"
	ImageVerifyCacheError       ImageVerifyCacheResult = "error"
)

type ImageValidatingMetrics interface {
	RecordDuration(ctx context.Context, seconds float64, status, ruleExecutionCause string, policy v1beta1.ImageValidatingPolicyLike, resource *unstructured.Unstructured, operation string)
	RecordResult(ctx context.Context, status, ruleExecutionCause string, policy v1beta1.ImageValidatingPolicyLike, resource *unstructured.Unstructured, operation string)
	RecordCacheRequest(ctx context.Context, operation string, result ImageVerifyCacheResult)
}

type imageValidatingMetrics struct {
	durationHistogram   metric.Float64Histogram
	resultCounter       metric.Int64Counter
	cacheRequestCounter metric.Int64Counter

	logger logr.Logger
}

func (m *imageValidatingMetrics) init(meter metric.Meter) {
	var err error

	m.durationHistogram, err = meter.Float64Histogram(
		"kyverno_image_validating_policy_execution_duration_seconds",
		metric.WithDescription("can be used to track the latencies (in seconds) associated with the execution/processing of individual validation policies when they evaluate incoming resource requests."),
	)
	if err != nil {
		m.logger.Error(err, "failed to register metric kyverno_image_validating_policy_execution_duration_seconds")
	}

	m.resultCounter, err = meter.Int64Counter(
		"kyverno_image_validating_policy_results",
		metric.WithDescription("can be used to track the results associated with the image validating policies applied in the user's cluster, at the level from rule to policy to admission requests."),
	)
	if err != nil {
		m.logger.Error(err, "failed to register metric kyverno_image_validating_policy_results")
	}

	m.cacheRequestCounter, err = meter.Int64Counter(
		"kyverno_image_verify_cache_requests",
		metric.WithDescription("can be used to track image verification cache lookups by operation (signature, attestation) and result (hit, negative_hit, miss, error)."),
	)
	if err != nil {
		m.logger.Error(err, "failed to register metric kyverno_image_verify_cache_requests")
	}
}

func (m *imageValidatingMetrics) RecordDuration(ctx context.Context, seconds float64, status, ruleExecutionCause string, policy v1beta1.ImageValidatingPolicyLike, resource *unstructured.Unstructured, operation string) {
	if m.durationHistogram == nil {
		return
	}

	name, _, backgroundMode, validationMode := GetCELPolicyInfos(policy)
	resourceKind, resourceNamespace := GetResourceKindAndNamespace(resource)

	m.durationHistogram.Record(ctx, seconds, metric.WithAttributes(
		attribute.String("policy_validation_mode", string(validationMode)),
		attribute.String("policy_background_mode", string(backgroundMode)),
		attribute.String("policy_name", name),
		attribute.String("policy_namespace", policy.GetNamespace()),
		attribute.String("resource_kind", resourceKind),
		attribute.String("resource_namespace", resourceNamespace),
		attribute.String("resource_request_operation", strings.ToLower(operation)),
		attribute.String("execution_cause", ruleExecutionCause),
		attribute.String("result", status),
	))
}

func (m *imageValidatingMetrics) RecordResult(ctx context.Context, status, ruleExecutionCause string, policy v1beta1.ImageValidatingPolicyLike, resource *unstructured.Unstructured, operation string) {
	if m.resultCounter == nil {
		return
	}

	name, _, backgroundMode, validationMode := GetCELPolicyInfos(policy)
	resourceKind, resourceNamespace := GetResourceKindAndNamespace(resource)

	m.resultCounter.Add(ctx, 1, metric.WithAttributes(
		attribute.String("policy_validation_mode", string(validationMode)),
		attribute.String("policy_background_mode", string(backgroundMode)),
		attribute.String("policy_name", name),
		attribute.String("policy_namespace", policy.GetNamespace()),
		attribute.String("resource_kind", resourceKind),
		attribute.String("resource_namespace", resourceNamespace),
		attribute.String("resource_request_operation", strings.ToLower(operation)),
		attribute.String("execution_cause", ruleExecutionCause),
		attribute.String("result", status),
	))
}

func (m *imageValidatingMetrics) RecordCacheRequest(ctx context.Context, operation string, result ImageVerifyCacheResult) {
	if m == nil || m.cacheRequestCounter == nil {
		return
	}
	m.cacheRequestCounter.Add(ctx, 1, metric.WithAttributes(
		attribute.String("operation", operation),
		attribute.String("result", string(result)),
	))
}
