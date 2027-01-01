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

var (
	errNilReport    = errors.New("report cannot be nil")
	errNilAPIResult = errors.New("API client returned nil report")
)

func CreatePermanentReport(ctx context.Context, report reportsv1.ReportInterface, client versioned.Interface, orClient openreportsclient.OpenreportsV1alpha1Interface) (reportsv1.ReportInterface, error) {
	switch v := report.(type) {
	case *openreports.ReportAdapter:
		if v == nil || v.Report == nil {
			return nil, errNilReport
		}
		created, err := orClient.Reports(v.GetNamespace()).Create(ctx, v.Report, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		if created == nil {
			return nil, errNilAPIResult
		}
		return &openreports.ReportAdapter{Report: created}, nil
	case *openreports.ClusterReportAdapter:
		if v == nil || v.ClusterReport == nil {
			return nil, errNilReport
		}
		created, err := orClient.ClusterReports().Create(ctx, v.ClusterReport, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		if created == nil {
			return nil, errNilAPIResult
		}
		return &openreports.ClusterReportAdapter{ClusterReport: created}, nil
	case *openreports.WgpolicyReportAdapter:
		if v == nil || v.PolicyReport == nil {
			return nil, errNilReport
		}
		created, err := client.Wgpolicyk8sV1alpha2().PolicyReports(v.GetNamespace()).Create(ctx, v.PolicyReport, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		if created == nil {
			return nil, errNilAPIResult
		}
		return openreports.NewWGPolAdapter(created), nil
	case *openreports.WgpolicyClusterReportAdapter:
		if v == nil || v.ClusterPolicyReport == nil {
			return nil, errNilReport
		}
		created, err := client.Wgpolicyk8sV1alpha2().ClusterPolicyReports().Create(ctx, v.ClusterPolicyReport, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		if created == nil {
			return nil, errNilAPIResult
		}
		return openreports.NewWGCpolAdapter(created), nil
	default:
		return nil, errors.New("unknow type")
	}
}
