/*
Cleans up stale webhookconfigurations created by kyverno that were not cleanedup
*/
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/cmd/internal"
	wgpolicyk8sv1alpha2 "github.com/kyverno/kyverno/pkg/client/clientset/versioned/typed/policyreport/v1alpha2"
	"github.com/kyverno/kyverno/pkg/logging"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	managedByKyvernoLabelSelector string = "app.kubernetes.io/managed-by=kyverno"
)

func main() {
	// config
	appConfig := internal.NewConfiguration(
		internal.WithKubeconfig(),
		internal.WithKyvernoClient(),
		internal.WithDynamicClient(),
		internal.WithOpenreports(),
		internal.WithApiServerClient(),
		internal.WithEventsClient(),
		internal.WithMetadataClient(),
	)
	// parse flags
	internal.ParseFlags(appConfig)
	// setup logger
	// show version
	// start profiling
	// setup signals
	// setup maxprocs
	ctx, setup, sdown := internal.Setup(appConfig, "kyverno-init-controller", false)
	defer sdown()
	// Exit for unsupported version of kubernetes cluster
	if !kubeutils.HigherThanKubernetesVersion(setup.KubeClient.Discovery(), logging.GlobalLogger(), 1, 16, 0) {
		os.Exit(1)
	}
	run(ctx, setup)
}

func run(ctx context.Context, setup internal.SetupResult) {
	// Report legacy (non policies.kyverno.io) policy custom resources still present in
	// the cluster, and webhook configuration objects left over from an old Kyverno
	// install that no current code path creates or manages. These checks are observational
	// and run once per pod start. The log and event are not deduplicated: each event gets
	// a unique name (see emitDeprecationEvent), so an HA admission-controller deployment
	// with N replicas produces N events per rollout. This relies on normal Kubernetes
	// event garbage collection (default TTL) to age them out.
	checkLegacyPolicies(ctx, setup)
	markLegacyPoliciesUnsupported(ctx, setup)
	checkOrphanedWebhookConfigs(ctx, setup)

	if setup.OpenreportsClient != nil {
		logger := logging.WithName("kyvernopre/wgpolicyreport-cleanup")
		// The legacy wgpolicyk8s CRDs are intentionally absent when reports-server
		// serves that API through its aggregated APIService, so treat "not found"
		// as nothing to clean up rather than a fatal error.
		exists, err := kubeutils.CRDsExist(setup.ApiServerClient, "clusterpolicyreports.wgpolicyk8s.io", "policyreports.wgpolicyk8s.io")
		if err != nil {
			logger.Error(err, "error checking if reports CRDs are installed to clean them up")
			return
		}
		if exists {
			if err := cleanUpWgPolicyReports(logger, setup.KyvernoClient.Wgpolicyk8sV1alpha2()); err != nil {
				logger.Error(err, "error cleaning up reports belonging to wgpolicyk8s")
			}
		}
	}
}

func cleanUpWgPolicyReports(logger logr.Logger, wgpolicyClient wgpolicyk8sv1alpha2.Wgpolicyk8sV1alpha2Interface) error {
	polrs, err := wgpolicyClient.PolicyReports(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{
		LabelSelector: managedByKyvernoLabelSelector,
	})
	if err != nil {
		return err
	}

	cpolrs, err := wgpolicyClient.ClusterPolicyReports().List(context.Background(), metav1.ListOptions{
		LabelSelector: managedByKyvernoLabelSelector,
	})
	if err != nil {
		return err
	}

	for _, r := range polrs.Items {
		if err = wgpolicyClient.PolicyReports(r.Namespace).Delete(context.Background(), r.Name, metav1.DeleteOptions{}); err != nil {
			logger.Error(err, fmt.Sprintf("error cleaning up report %s after migrating to openreports", r.Name))
		}
	}

	for _, r := range cpolrs.Items {
		if err = wgpolicyClient.ClusterPolicyReports().Delete(context.Background(), r.Name, metav1.DeleteOptions{}); err != nil {
			logger.Error(err, fmt.Sprintf("error cleaning up report %s after migrating to openreports", r.Name))
		}
	}
	return nil
}
