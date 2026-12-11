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

func DeleteReport(ctx context.Context, report reportsv1.ReportInterface, client versioned.Interface, orClient openreportsclient.OpenreportsV1alpha1Interface) error {
	switch v := report.(type) {
	case *openreports.ReportAdapter:
		if v == nil || v.Report == nil {
			return errNilReport
		}
		return orClient.Reports(v.GetNamespace()).Delete(ctx, v.GetName(), metav1.DeleteOptions{})
	case *openreports.ClusterReportAdapter:
		if v == nil || v.ClusterReport == nil {
			return errNilReport
		}
		return orClient.ClusterReports().Delete(ctx, v.GetName(), metav1.DeleteOptions{})
	case *openreports.WgpolicyClusterReportAdapter:
		if v == nil || v.ClusterPolicyReport == nil {
			return errNilReport
		}
		return client.Wgpolicyk8sV1alpha2().ClusterPolicyReports().Delete(ctx, v.GetName(), metav1.DeleteOptions{})
	case *openreports.WgpolicyReportAdapter:
		if v == nil || v.PolicyReport == nil {
			return errNilReport
		}
		return client.Wgpolicyk8sV1alpha2().PolicyReports(v.GetNamespace()).Delete(ctx, v.GetName(), metav1.DeleteOptions{})
	case *reportsv1.EphemeralReport:
		if v == nil {
			return errNilReport
		}
		return client.ReportsV1().EphemeralReports(v.GetNamespace()).Delete(ctx, v.GetName(), metav1.DeleteOptions{})
	case *reportsv1.ClusterEphemeralReport:
		if v == nil {
			return errNilReport
		}
		return client.ReportsV1().ClusterEphemeralReports().Delete(ctx, v.GetName(), metav1.DeleteOptions{})
	default:
		return errors.New("unknow type")
	}
}
