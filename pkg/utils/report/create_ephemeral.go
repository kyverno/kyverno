package report

import (
	"context"
	"errors"
	"strings"

	"github.com/kyverno/kyverno/api/kyverno"
	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func IsPolicyReportable(pol metav1.Object) bool {
	if pol == nil { // invalid behavior
		return false
	}
	labels := pol.GetLabels()
	if _, ok := labels[kyverno.LabelExcludeReporting]; ok {
		return false
	}
	return true
}

// IsNamespaceTerminationError checks if the error is due to namespace being terminated
func IsNamespaceTerminationError(err error) bool {
	if err == nil {
		return false
	}

	// Check if it's a forbidden error from Kubernetes API
	if !apierrors.IsForbidden(err) {
		return false
	}

	// Check if the error message indicates namespace termination (case-insensitive)
	errMsg := strings.ToLower(err.Error())
	return strings.Contains(errMsg, "unable to create new content in namespace") &&
		strings.Contains(errMsg, "because it is being terminated")
}

func CreateEphemeralReport(ctx context.Context, report reportsv1.ReportInterface, client versioned.Interface) (reportsv1.ReportInterface, error) {
	switch v := report.(type) {
	case *reportsv1.EphemeralReport:
		if v == nil {
			return nil, errNilReport
		}
		created, err := client.ReportsV1().EphemeralReports(v.GetNamespace()).Create(ctx, v, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		if created == nil {
			return nil, errNilAPIResult
		}
		return created, nil
	case *reportsv1.ClusterEphemeralReport:
		if v == nil {
			return nil, errNilReport
		}
		created, err := client.ReportsV1().ClusterEphemeralReports().Create(ctx, v, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
		if created == nil {
			return nil, errNilAPIResult
		}
		return created, nil
	default:
		return nil, errors.New("unknow type")
	}
}
