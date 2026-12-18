package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func boolPtr(b bool) *bool {
	return &b
}

func newEndpointSlice(name, namespace, svcName string, ready *bool) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "Service",
					Name: svcName,
				},
			},
		},
		Endpoints: []discoveryv1.Endpoint{
			{
				Conditions: discoveryv1.EndpointConditions{
					Ready: ready,
				},
			},
		},
	}
}

func TestAttemptCheckEndpoints_ListPath(t *testing.T) {
	tests := []struct {
		name    string
		ready   *bool
		wantErr error
	}{
		{name: "ready", ready: boolPtr(true), wantErr: nil},
		{name: "not-ready", ready: boolPtr(false), wantErr: errNoReadyEndpoints},
		{name: "nil-ready", ready: nil, wantErr: errNoReadyEndpoints},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			slice := newEndpointSlice("svc-abc123", "default", "svc", tt.ready)
			clientset := fake.NewClientset(slice)

			err := attemptCheckEndpoints(context.Background(), clientset, "svc", "default", nil)
			if err != tt.wantErr {
				t.Fatalf("expected error %v, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestAttemptCheckEndpoints_GetPath(t *testing.T) {
	tests := []struct {
		name    string
		ready   *bool
		wantErr error
	}{
		{name: "ready", ready: boolPtr(true), wantErr: nil},
		{name: "not-ready", ready: boolPtr(false), wantErr: errNoReadyEndpoints},
		{name: "nil-ready", ready: nil, wantErr: errNoReadyEndpoints},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			slice := newEndpointSlice("svc-abc123", "default", "svc", tt.ready)
			clientset := fake.NewClientset(slice)

			err := attemptCheckEndpoints(context.Background(), clientset, "svc", "default", []string{"svc-abc123"})
			if err != tt.wantErr {
				t.Fatalf("expected error %v, got %v", tt.wantErr, err)
			}
		})
	}
}

func newDeployment(name, namespace string, replicas int32, labels map[string]string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
		},
	}
}

func TestScaleDeployments(t *testing.T) {
	t.Parallel()

	labelMap := map[string]string{"app.kubernetes.io/part-of": "kyverno"}

	t.Run("scales matching deployments and ignores others", func(t *testing.T) {
		t.Parallel()

		clientset := fake.NewClientset(
			newDeployment("kyverno-admission-controller", "kyverno", 3, labelMap),
			newDeployment("kyverno-background-controller", "kyverno", 2, labelMap),
			newDeployment("unrelated", "kyverno", 4, map[string]string{"app": "other"}),
		)

		if err := scaleDeployments(context.Background(), clientset, "kyverno", "app.kubernetes.io/part-of=kyverno", 0); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}

		for _, name := range []string{"kyverno-admission-controller", "kyverno-background-controller"} {
			d, err := clientset.AppsV1().Deployments("kyverno").Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to get deployment %s: %v", name, err)
			}
			if d.Spec.Replicas == nil || *d.Spec.Replicas != 0 {
				t.Fatalf("expected %s replicas 0, got %v", name, d.Spec.Replicas)
			}
		}

		unrelated, err := clientset.AppsV1().Deployments("kyverno").Get(context.Background(), "unrelated", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get unrelated deployment: %v", err)
		}
		if unrelated.Spec.Replicas == nil || *unrelated.Spec.Replicas != 4 {
			t.Fatalf("expected unrelated replicas 4, got %v", unrelated.Spec.Replicas)
		}
	})

	t.Run("returns error when all deployment updates fail", func(t *testing.T) {
		t.Parallel()

		errForbidden := errors.New("forbidden")
		clientset := fake.NewClientset(
			newDeployment("kyverno-admission-controller", "kyverno", 3, labelMap),
			newDeployment("kyverno-background-controller", "kyverno", 2, labelMap),
		)
		clientset.PrependReactor("update", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errForbidden
		})

		err := scaleDeployments(context.Background(), clientset, "kyverno", "app.kubernetes.io/part-of=kyverno", 0)
		if !errors.Is(err, errForbidden) {
			t.Fatalf("expected error wrapping %v, got %v", errForbidden, err)
		}
		if !strings.Contains(err.Error(), "kyverno-admission-controller") || !strings.Contains(err.Error(), "kyverno-background-controller") {
			t.Fatalf("expected error to mention both failed deployments, got %v", err)
		}

		adm, _ := clientset.AppsV1().Deployments("kyverno").Get(context.Background(), "kyverno-admission-controller", metav1.GetOptions{})
		if *adm.Spec.Replicas != 3 {
			t.Fatalf("expected kyverno-admission-controller replicas unchanged at 3, got %d", *adm.Spec.Replicas)
		}
		bg, _ := clientset.AppsV1().Deployments("kyverno").Get(context.Background(), "kyverno-background-controller", metav1.GetOptions{})
		if *bg.Spec.Replicas != 2 {
			t.Fatalf("expected kyverno-background-controller replicas unchanged at 2, got %d", *bg.Spec.Replicas)
		}
	})

	t.Run("returns error on partial failure while scaling remaining deployments", func(t *testing.T) {
		t.Parallel()

		errForbidden := errors.New("forbidden")
		clientset := fake.NewClientset(
			newDeployment("kyverno-admission-controller", "kyverno", 3, labelMap),
			newDeployment("kyverno-background-controller", "kyverno", 2, labelMap),
		)
		clientset.PrependReactor("update", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
			updateAction := action.(k8stesting.UpdateAction)
			dep := updateAction.GetObject().(*appsv1.Deployment)
			if dep.Name == "kyverno-admission-controller" {
				return true, nil, errForbidden
			}
			return false, nil, nil
		})

		err := scaleDeployments(context.Background(), clientset, "kyverno", "app.kubernetes.io/part-of=kyverno", 0)
		if !errors.Is(err, errForbidden) {
			t.Fatalf("expected error wrapping %v, got %v", errForbidden, err)
		}
		if !strings.Contains(err.Error(), "kyverno-admission-controller") || strings.Contains(err.Error(), "kyverno-background-controller") {
			t.Fatalf("expected error to mention only failing deployment, got %v", err)
		}

		adm, _ := clientset.AppsV1().Deployments("kyverno").Get(context.Background(), "kyverno-admission-controller", metav1.GetOptions{})
		if *adm.Spec.Replicas != 3 {
			t.Fatalf("expected kyverno-admission-controller replicas unchanged at 3, got %d", *adm.Spec.Replicas)
		}
		bg, _ := clientset.AppsV1().Deployments("kyverno").Get(context.Background(), "kyverno-background-controller", metav1.GetOptions{})
		if *bg.Spec.Replicas != 0 {
			t.Fatalf("expected kyverno-background-controller scaled to 0, got %d", *bg.Spec.Replicas)
		}
	})

	t.Run("returns error when listing deployments fails", func(t *testing.T) {
		t.Parallel()

		errList := errors.New("list failed")
		clientset := fake.NewClientset()
		clientset.PrependReactor("list", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errList
		})

		err := scaleDeployments(context.Background(), clientset, "kyverno", "app.kubernetes.io/part-of=kyverno", 0)
		if !errors.Is(err, errList) {
			t.Fatalf("expected error wrapping %v, got %v", errList, err)
		}
	})

	t.Run("succeeds when no matching deployments exist", func(t *testing.T) {
		t.Parallel()

		clientset := fake.NewClientset()
		if err := scaleDeployments(context.Background(), clientset, "kyverno", "app.kubernetes.io/part-of=kyverno", 0); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
	})
}
