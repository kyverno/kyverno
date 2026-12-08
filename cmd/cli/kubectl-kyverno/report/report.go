package report

import (
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/processor"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/openreports"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ComputePolicyReportResult converts an engine response and rule response into a policy report result,
// downgrading failures on audit-only validating policies to warnings when auditWarn is enabled.
func ComputePolicyReportResult(auditWarn bool, engineResponse engineapi.EngineResponse, ruleResponse engineapi.RuleResponse) openreportsv1alpha1.ReportResult {
	resource := engineResponse.Resource
	resorceRef := &corev1.ObjectReference{
		Kind:            resource.GetKind(),
		Name:            resource.GetName(),
		Namespace:       resource.GetNamespace(),
		UID:             resource.GetUID(),
		APIVersion:      resource.GetAPIVersion(),
		ResourceVersion: resource.GetResourceVersion(),
	}
	result := reportutils.ToPolicyReportResult(engineResponse.Policy(), ruleResponse, resorceRef)
	if auditWarn && result.Result == openreports.StatusFail && processor.IsAuditOnlyValidatingPolicy(engineResponse.Policy()) {
		result.Result = openreports.StatusWarn
	}
	return result
}

// ComputePolicyReportResultsPerPolicy groups computed report results by policy across all engine responses,
// taking audit-warn into account for validating policies.
func ComputePolicyReportResultsPerPolicy(auditWarn bool, engineResponses ...engineapi.EngineResponse) map[engineapi.GenericPolicy][]openreportsv1alpha1.ReportResult {
	results := map[engineapi.GenericPolicy][]openreportsv1alpha1.ReportResult{}
	for _, engineResponse := range engineResponses {
		if len(engineResponse.PolicyResponse.Rules) == 0 {
			continue
		}
		policy := engineResponse.Policy()
		for _, ruleResponse := range engineResponse.PolicyResponse.Rules {
			// TODO only validation is managed here ?
			// if ruleResponse.RuleType() != engineapi.Validation && ruleResponse.RuleType() != engineapi.ImageVerify {
			// 	continue
			// }
			results[policy] = append(results[policy], ComputePolicyReportResult(auditWarn, engineResponse, ruleResponse))
		}
	}
	if len(results) == 0 {
		return nil
	}
	return results
}

// ExceptionResult pairs a computed policy report result with the request endpoint
// of the engine response that produced it.
type ExceptionResult struct {
	Result          openreportsv1alpha1.ReportResult
	RequestEndpoint engineapi.RequestEndpoint
}

// ComputePolicyReportResultsForExceptions returns computed policy report results paired
// with their source EngineResponse RequestEndpoint for cluster-scoped policies.
func ComputePolicyReportResultsForExceptions(auditWarn bool, engineResponses ...engineapi.EngineResponse) []ExceptionResult {
	var results []ExceptionResult
	for _, engineResponse := range engineResponses {
		if len(engineResponse.PolicyResponse.Rules) == 0 {
			continue
		}
		policy := engineResponse.Policy()
		if policy != nil && policy.GetNamespace() != "" {
			continue
		}
		endpoint := engineResponse.RequestEndpoint()
		for _, ruleResponse := range engineResponse.PolicyResponse.Rules {
			results = append(results, ExceptionResult{
				Result:          ComputePolicyReportResult(auditWarn, engineResponse, ruleResponse),
				RequestEndpoint: endpoint,
			})
		}
	}
	return results
}

func ComputePolicyReports(auditWarn bool, engineResponses ...engineapi.EngineResponse) ([]openreportsv1alpha1.ClusterReport, []openreportsv1alpha1.Report) {
	var clustered []openreportsv1alpha1.ClusterReport
	var namespaced []openreportsv1alpha1.Report
	perPolicyResults := ComputePolicyReportResultsPerPolicy(auditWarn, engineResponses...)
	for policy, results := range perPolicyResults {
		if policy.GetNamespace() == "" {
			report := openreportsv1alpha1.ClusterReport{
				TypeMeta: metav1.TypeMeta{
					APIVersion: openreportsv1alpha1.SchemeGroupVersion.String(),
					Kind:       "ClusterReport",
				},
				Results: results,
				Summary: reportutils.CalculateSummary(results),
			}
			report.SetName(policy.GetName())
			clustered = append(clustered, report)
		} else {
			report := openreportsv1alpha1.Report{
				TypeMeta: metav1.TypeMeta{
					APIVersion: openreportsv1alpha1.SchemeGroupVersion.String(),
					Kind:       "Report",
				},
				Results: results,
				Summary: reportutils.CalculateSummary(results),
			}
			report.SetName(policy.GetName())
			report.SetNamespace(policy.GetNamespace())
			namespaced = append(namespaced, report)
		}
	}
	return clustered, namespaced
}

func MergeClusterReports(clustered []openreportsv1alpha1.ClusterReport) openreportsv1alpha1.ClusterReport {
	var results []openreportsv1alpha1.ReportResult
	for _, report := range clustered {
		results = append(results, report.Results...)
	}
	return openreportsv1alpha1.ClusterReport{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterReport",
			APIVersion: openreportsv1alpha1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "merged",
		},
		Results: results,
		Summary: reportutils.CalculateSummary(results),
	}
}
