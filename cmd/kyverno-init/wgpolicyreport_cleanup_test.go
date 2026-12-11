package main

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/api/policyreport/v1alpha2"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

var managedByKyverno = map[string]string{"app.kubernetes.io/managed-by": "kyverno"}

func polr(ns, name string, labels map[string]string) *v1alpha2.PolicyReport {
	return &v1alpha2.PolicyReport{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels}}
}

func cpolr(name string, labels map[string]string) *v1alpha2.ClusterPolicyReport {
	return &v1alpha2.ClusterPolicyReport{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

func TestCleanUpWgPolicyReports(t *testing.T) {
	t.Parallel()
	client := fake.NewSimpleClientset(
		polr("a", "managed-a", managedByKyverno),
		polr("b", "managed-b", managedByKyverno),
		polr("a", "unmanaged", nil),
		cpolr("managed-cluster", managedByKyverno),
		cpolr("unmanaged-cluster", map[string]string{"app.kubernetes.io/managed-by": "other"}),
	)
	wg := client.Wgpolicyk8sV1alpha2()
	require.NoError(t, cleanUpWgPolicyReports(logr.Discard(), wg))

	polrs, err := wg.PolicyReports(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, polrs.Items, 1)
	assert.Equal(t, "unmanaged", polrs.Items[0].Name)

	cpolrs, err := wg.ClusterPolicyReports().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, cpolrs.Items, 1)
	assert.Equal(t, "unmanaged-cluster", cpolrs.Items[0].Name)
}

func TestCleanUpWgPolicyReportsListError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		resource string
	}{
		{"policyreports", "policyreports"},
		{"clusterpolicyreports", "clusterpolicyreports"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := fake.NewSimpleClientset()
			client.PrependReactor("list", tt.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("boom")
			})
			assert.Error(t, cleanUpWgPolicyReports(logr.Discard(), client.Wgpolicyk8sV1alpha2()))
		})
	}
}

func TestCleanUpWgPolicyReportsDeleteError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		resource string
		failName string
	}{
		{"policyreports", "policyreports", "managed-a"},
		{"clusterpolicyreports", "clusterpolicyreports", "managed-cluster-a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := fake.NewSimpleClientset(
				polr("a", "managed-a", managedByKyverno),
				polr("b", "managed-b", managedByKyverno),
				polr("a", "unmanaged", nil),
				cpolr("managed-cluster-a", managedByKyverno),
				cpolr("managed-cluster-b", managedByKyverno),
				cpolr("unmanaged-cluster", nil),
			)
			client.PrependReactor("delete", tt.resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
				if a.(k8stesting.DeleteAction).GetName() == tt.failName {
					return true, nil, errors.New("boom")
				}
				return false, nil, nil
			})
			wg := client.Wgpolicyk8sV1alpha2()
			require.NoError(t, cleanUpWgPolicyReports(logr.Discard(), wg))

			wantPolr := []string{"unmanaged"}
			wantCpolr := []string{"unmanaged-cluster"}
			if tt.resource == "policyreports" {
				wantPolr = []string{"managed-a", "unmanaged"} // managed-b must still be deleted
			} else {
				wantCpolr = []string{"managed-cluster-a", "unmanaged-cluster"} // managed-cluster-b must still be deleted
			}
			polrs, err := wg.PolicyReports(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			var gotPolr []string
			for _, r := range polrs.Items {
				gotPolr = append(gotPolr, r.Name)
			}
			assert.ElementsMatch(t, wantPolr, gotPolr)
			cpolrs, err := wg.ClusterPolicyReports().List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			var gotCpolr []string
			for _, r := range cpolrs.Items {
				gotCpolr = append(gotCpolr, r.Name)
			}
			assert.ElementsMatch(t, wantCpolr, gotCpolr)
		})
	}
}
