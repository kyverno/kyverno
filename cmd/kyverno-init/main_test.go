package main

import (
	"context"
	"errors"
	"testing"
	"time"

	reports "github.com/kyverno/kyverno/api/policyreport/v1alpha2"
	"github.com/kyverno/kyverno/cmd/internal"
	kyvernofake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	openreports "github.com/openreports/reports-api/pkg/client/clientset/versioned/typed/openreports.io/v1alpha1"
	"github.com/stretchr/testify/require"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apifake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestRunWithoutLeaderElection(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		enabled, installed   bool
		failLookup, failList bool
	}{
		{name: "OpenReports disabled", installed: true},
		{name: "report CRDs absent", enabled: true},
		{name: "report cleanup", enabled: true, installed: true},
		{name: "CRD lookup fails", enabled: true, installed: true, failLookup: true},
		{name: "cluster report list fails", enabled: true, installed: true, failList: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube := kubefake.NewClientset()
			metadata := metadatafake.NewSimpleMetadataClient(metadatafake.NewTestScheme())
			dynamic := newLegacyDynamicClient(newLegacyPolicy("Policy", "default", "legacy"))
			api := apifake.NewSimpleClientset()
			if tc.installed {
				for _, name := range []string{"clusterpolicyreports.wgpolicyk8s.io", "policyreports.wgpolicyk8s.io"} {
					require.NoError(t, api.Tracker().Add(&apiextensions.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}}))
				}
			}
			labels := map[string]string{"app.kubernetes.io/managed-by": "kyverno"}
			kyverno := kyvernofake.NewSimpleClientset(
				&reports.PolicyReport{ObjectMeta: metav1.ObjectMeta{Name: "report", Namespace: "default", Labels: labels}},
				&reports.ClusterPolicyReport{ObjectMeta: metav1.ObjectMeta{Name: "cluster-report", Labels: labels}},
			)
			if tc.failLookup {
				api.PrependReactor("get", "customresourcedefinitions", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("CRD lookup failed")
				})
			}
			if tc.failList {
				// Fail the second list after the namespaced report has already been found.
				kyverno.PrependReactor("list", "clusterpolicyreports", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("cluster report list failed")
				})
			}
			setup := internal.SetupResult{
				KubeClient:           kube,
				LeaderElectionClient: kube,
				MetadataClient:       metadata,
				DynamicClient:        dynamic,
				ApiServerClient:      api,
				KyvernoClient:        kyverno,
			}
			if tc.enabled {
				setup.OpenreportsClient = &openreports.OpenreportsV1alpha1Client{}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				run(ctx, setup)
				close(done)
			}()
			select {
			case <-done:
				require.NoError(t, ctx.Err())
			case <-ctx.Done():
				t.Fatal("kyverno-init did not finish before the deadline")
			}
			for _, action := range kube.Actions() {
				require.NotEqual(t, "leases", action.GetResource().Resource)
			}
			require.True(t, hasAction(metadata.Actions(), "list", "policies"))
			require.True(t, hasAction(dynamic.Actions(), "patch", "policies/status"))
			require.True(t, hasAction(kube.Actions(), "get", "validatingwebhookconfigurations"))
			require.True(t, hasAction(kube.Actions(), "get", "mutatingwebhookconfigurations"))
			require.Equal(t, tc.enabled, hasAction(api.Actions(), "get", "customresourcedefinitions"))
			switch {
			case tc.failList:
				require.True(t, hasAction(kyverno.Actions(), "list", "policyreports"))
				require.True(t, hasAction(kyverno.Actions(), "list", "clusterpolicyreports"))
				for _, action := range kyverno.Actions() {
					require.Equal(t, "list", action.GetVerb())
				}
			case tc.enabled && tc.installed && !tc.failLookup:
				require.True(t, hasAction(kyverno.Actions(), "delete", "policyreports"))
				require.True(t, hasAction(kyverno.Actions(), "delete", "clusterpolicyreports"))
			default:
				require.Empty(t, kyverno.Actions())
			}
		})
	}
}

func hasAction(actions []k8stesting.Action, verb, resource string) bool {
	for _, action := range actions {
		if action.Matches(verb, resource) {
			return true
		}
	}
	return false
}
