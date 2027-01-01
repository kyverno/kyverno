package report

import (
	"context"
	"errors"

	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	"github.com/kyverno/kyverno/pkg/openreports"
	openreportsclient "github.com/openreports/reports-api/pkg/client/clientset/versioned/typed/openreports.io/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func UpdateReport(ctx context.Context, report reportsv1.ReportInterface, client versioned.Interface, orClient openreportsclient.OpenreportsV1alpha1Interface) (reportsv1.ReportInterface, error) {
	switch v := report.(type) {
	case *openreports.ReportAdapter:
		if v == nil || v.Report == nil {
			return nil, errNilReport
		}
		updated, err := orClient.Reports(v.GetNamespace()).Update(ctx, v.Report, metav1.UpdateOptions{})
		if err != nil {
			return nil, err
		}
		if updated == nil {
			return nil, errNilAPIResult
		}
		return &openreports.ReportAdapter{Report: updated}, nil
	case *openreports.ClusterReportAdapter:
		if v == nil || v.ClusterReport == nil {
			return nil, errNilReport
		}
		updated, err := orClient.ClusterReports().Update(ctx, v.ClusterReport, metav1.UpdateOptions{})
		if err != nil {
			return nil, err
		}
		if updated == nil {
			return nil, errNilAPIResult
		}
		return &openreports.ClusterReportAdapter{ClusterReport: updated}, nil
	case *openreports.WgpolicyClusterReportAdapter:
		if v == nil || v.ClusterPolicyReport == nil {
			return nil, errNilReport
		}
		wgpolr, err := client.Wgpolicyk8sV1alpha2().ClusterPolicyReports().Update(ctx, v.ClusterPolicyReport, metav1.UpdateOptions{})
		if err != nil {
			return nil, err
		}
		if wgpolr == nil {
			return nil, errNilAPIResult
		}
		return openreports.NewWGCpolAdapter(wgpolr), nil
	case *openreports.WgpolicyReportAdapter:
		if v == nil || v.PolicyReport == nil {
			return nil, errNilReport
		}
		wgpolr, err := client.Wgpolicyk8sV1alpha2().PolicyReports(v.GetNamespace()).Update(ctx, v.PolicyReport, metav1.UpdateOptions{})
		if err != nil {
			return nil, err
		}
		if wgpolr == nil {
			return nil, errNilAPIResult
		}
		return openreports.NewWGPolAdapter(wgpolr), nil
	case *reportsv1.EphemeralReport:
		if v == nil {
			return nil, errNilReport
		}
		updated, err := client.ReportsV1().EphemeralReports(v.GetNamespace()).Update(ctx, v, metav1.UpdateOptions{})
		if err != nil {
			return nil, err
		}
		if updated == nil {
			return nil, errNilAPIResult
		}
		return updated, nil
	case *reportsv1.ClusterEphemeralReport:
		if v == nil {
			return nil, errNilReport
		}
		updated, err := client.ReportsV1().ClusterEphemeralReports().Update(ctx, v, metav1.UpdateOptions{})
		if err != nil {
			return nil, err
		}
		if updated == nil {
			return nil, errNilAPIResult
		}
		return updated, nil
	default:
		return nil, errors.New("unknow type")
	}
}
