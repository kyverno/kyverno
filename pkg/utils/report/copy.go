package report

import (
	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	"github.com/kyverno/kyverno/pkg/openreports"
)

func DeepCopy(report reportsv1.ReportInterface) reportsv1.ReportInterface {
	switch v := report.(type) {
	case *openreports.ReportAdapter:
		if v == nil || v.Report == nil {
			return nil
		}
		return &openreports.ReportAdapter{Report: v.DeepCopy()}
	case *openreports.ClusterReportAdapter:
		if v == nil || v.ClusterReport == nil {
			return nil
		}
		return &openreports.ClusterReportAdapter{ClusterReport: v.DeepCopy()}
	case *openreports.WgpolicyReportAdapter:
		if v == nil || v.PolicyReport == nil {
			return nil
		}
		return openreports.NewWGPolAdapter(v.DeepCopy())
	case *openreports.WgpolicyClusterReportAdapter:
		if v == nil || v.ClusterPolicyReport == nil {
			return nil
		}
		return openreports.NewWGCpolAdapter(v.DeepCopy())
	case *reportsv1.EphemeralReport:
		if v == nil {
			return nil
		}
		return v.DeepCopy()
	case *reportsv1.ClusterEphemeralReport:
		if v == nil {
			return nil
		}
		return v.DeepCopy()
	default:
		return nil
	}
}
