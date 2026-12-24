package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func boolPtr(b bool) *bool {
	return &b
}

func int32Ptr(i int32) *int32 {
	return &i
}

func newEndpointSlice(name, namespace, svcName string, readyStates ...*bool) *discoveryv1.EndpointSlice {
	endpoints := make([]discoveryv1.Endpoint, 0, len(readyStates))
	for _, ready := range readyStates {
		endpoints = append(endpoints, discoveryv1.Endpoint{
			Conditions: discoveryv1.EndpointConditions{
				Ready: ready,
			},
		})
	}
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
		Endpoints: endpoints,
	}
}

func TestAttemptCheckEndpoints_ListPath(t *testing.T) {
	tests := []struct {
		name    string
		objects []runtime.Object
		wantErr error
	}{
		{
			name:    "ready",
			objects: []runtime.Object{newEndpointSlice("svc-abc123", "default", "svc", boolPtr(true))},
			wantErr: nil,
		},
		{
			name:    "not-ready",
			objects: []runtime.Object{newEndpointSlice("svc-abc123", "default", "svc", boolPtr(false))},
			wantErr: errNoReadyEndpoints,
		},
		{
			name:    "nil-ready",
			objects: []runtime.Object{newEndpointSlice("svc-abc123", "default", "svc", nil)},
			wantErr: errNoReadyEndpoints,
		},
		{
			name:    "empty-slices",
			objects: nil,
			wantErr: errNoReadyEndpoints,
		},
		{
			name: "multiple-slices-other-service-ready-target-not-ready",
			objects: []runtime.Object{
				newEndpointSlice("other-svc-1", "default", "other-svc", boolPtr(true)),
				newEndpointSlice("svc-1", "default", "svc", boolPtr(false)),
			},
			wantErr: errNoReadyEndpoints,
		},
		{
			name: "multiple-slices-other-service-not-ready-target-ready",
			objects: []runtime.Object{
				newEndpointSlice("other-svc-1", "default", "other-svc", boolPtr(false)),
				newEndpointSlice("svc-1", "default", "svc", boolPtr(true)),
			},
			wantErr: nil,
		},
		{
			name:    "multiple-endpoints-later-ready",
			objects: []runtime.Object{newEndpointSlice("svc-1", "default", "svc", boolPtr(false), nil, boolPtr(true))},
			wantErr: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewClientset(tt.objects...)

			err := attemptCheckEndpoints(context.Background(), clientset, "svc", "default", nil)
			if err != tt.wantErr {
				t.Fatalf("expected error %v, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestAttemptCheckEndpoints_GetPath(t *testing.T) {
	tests := []struct {
		name         string
		objects      []runtime.Object
		sliceNames   []string
		failSliceGet string
		wantErr      error
	}{
		{
			name:       "ready",
			objects:    []runtime.Object{newEndpointSlice("svc-abc123", "default", "svc", boolPtr(true))},
			sliceNames: []string{"svc-abc123"},
			wantErr:    nil,
		},
		{
			name:       "not-ready",
			objects:    []runtime.Object{newEndpointSlice("svc-abc123", "default", "svc", boolPtr(false))},
			sliceNames: []string{"svc-abc123"},
			wantErr:    errNoReadyEndpoints,
		},
		{
			name:       "nil-ready",
			objects:    []runtime.Object{newEndpointSlice("svc-abc123", "default", "svc", nil)},
			sliceNames: []string{"svc-abc123"},
			wantErr:    errNoReadyEndpoints,
		},
		{
			name:       "multiple-endpoints-later-ready",
			objects:    []runtime.Object{newEndpointSlice("svc-abc123", "default", "svc", boolPtr(false), nil, boolPtr(true))},
			sliceNames: []string{"svc-abc123"},
			wantErr:    nil,
		},
		{
			name:         "get-error-on-one-slice-other-ready",
			objects:      []runtime.Object{newEndpointSlice("svc-ready", "default", "svc", boolPtr(true))},
			sliceNames:   []string{"svc-err", "svc-ready"},
			failSliceGet: "svc-err",
			wantErr:      nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewClientset(tt.objects...)
			if tt.failSliceGet != "" {
				clientset.PrependReactor("get", "endpointslices", func(action k8stesting.Action) (bool, runtime.Object, error) {
					getAction := action.(k8stesting.GetAction)
					if getAction.GetName() == tt.failSliceGet {
						return true, nil, errors.New("injected get error")
					}
					return false, nil, nil
				})
			}

			err := attemptCheckEndpoints(context.Background(), clientset, "svc", "default", tt.sliceNames)
			if err != tt.wantErr {
				t.Fatalf("expected error %v, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestCheckEndpointsStopsAtDeadline(t *testing.T) {
	clientset := fake.NewClientset()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := checkEndpoints(ctx, clientset, "missing", "default", 5*time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("checker exceeded the deadline while waiting to retry: %s", elapsed)
	}
	if attempts := len(clientset.Actions()); attempts > 3 {
		t.Fatalf("expected bounded retries before the deadline, got %d", attempts)
	}
}

func TestCheckEndpointsObservesReadySliceOnRetry(t *testing.T) {
	clientset := fake.NewClientset()
	checks := 0
	clientset.PrependReactor("list", "endpointslices", func(action k8stesting.Action) (bool, runtime.Object, error) {
		checks++
		return true, &discoveryv1.EndpointSliceList{Items: []discoveryv1.EndpointSlice{
			*newEndpointSlice("svc-1", "default", "svc", boolPtr(checks > 1)),
		}}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := checkEndpoints(ctx, clientset, "svc", "default", 5*time.Second); err != nil {
		t.Fatalf("expected ready endpoint on retry, got %v", err)
	}
	if checks != 2 {
		t.Fatalf("expected two readiness checks, got %d", checks)
	}
}

func TestDeleteWebhooks(t *testing.T) {
	const labelSelector = "webhook.kyverno.io/managed-by=kyverno"

	mwMatch := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "kyverno-resource-mutating-webhook-cfg",
			Labels: map[string]string{"webhook.kyverno.io/managed-by": "kyverno"},
		},
	}
	mwOther := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "other-mutating-webhook-cfg",
			Labels: map[string]string{"webhook.kyverno.io/managed-by": "other"},
		},
	}
	vwMatch := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "kyverno-resource-validating-webhook-cfg",
			Labels: map[string]string{"webhook.kyverno.io/managed-by": "kyverno"},
		},
	}
	vwOther := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "other-validating-webhook-cfg",
			Labels: map[string]string{"webhook.kyverno.io/managed-by": "other"},
		},
	}

	clientset := fake.NewClientset(mwMatch, mwOther, vwMatch, vwOther)

	if err := deleteWebhooks(context.Background(), clientset, labelSelector); err != nil {
		t.Fatalf("deleteWebhooks returned unexpected error: %v", err)
	}

	mws, err := clientset.AdmissionregistrationV1().MutatingWebhookConfigurations().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list mutating webhook configurations: %v", err)
	}
	if len(mws.Items) != 1 || mws.Items[0].Name != mwOther.Name {
		t.Fatalf("expected only %q to remain, got %v", mwOther.Name, mws.Items)
	}

	vws, err := clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list validating webhook configurations: %v", err)
	}
	if len(vws.Items) != 1 || vws.Items[0].Name != vwOther.Name {
		t.Fatalf("expected only %q to remain, got %v", vwOther.Name, vws.Items)
	}

	t.Run("propagates deletion errors", func(t *testing.T) {
		mwErr := errors.New("mw delete failed")
		vwErr := errors.New("vw delete failed")
		errClientset := fake.NewClientset(mwMatch.DeepCopy(), vwMatch.DeepCopy())
		errClientset.PrependReactor("delete", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, mwErr
		})
		errClientset.PrependReactor("delete", "validatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, vwErr
		})

		err := deleteWebhooks(context.Background(), errClientset, labelSelector)
		if !errors.Is(err, mwErr) || !errors.Is(err, vwErr) {
			t.Fatalf("expected joined error containing %v and %v, got %v", mwErr, vwErr, err)
		}
	})

	t.Run("propagates mutating webhook list error", func(t *testing.T) {
		listErr := errors.New("mw list failed")
		errClientset := fake.NewClientset()
		errClientset.PrependReactor("list", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, listErr
		})

		err := deleteWebhooks(context.Background(), errClientset, labelSelector)
		if !errors.Is(err, listErr) {
			t.Fatalf("expected error %v, got %v", listErr, err)
		}
	})

	t.Run("propagates validating webhook list error and keeps mutating webhook deletion", func(t *testing.T) {
		listErr := errors.New("vw list failed")
		errClientset := fake.NewClientset(mwMatch.DeepCopy(), vwMatch.DeepCopy())
		errClientset.PrependReactor("list", "validatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, listErr
		})

		err := deleteWebhooks(context.Background(), errClientset, labelSelector)
		if !errors.Is(err, listErr) {
			t.Fatalf("expected error %v, got %v", listErr, err)
		}

		mws, listMWErr := errClientset.AdmissionregistrationV1().MutatingWebhookConfigurations().List(context.Background(), metav1.ListOptions{})
		if listMWErr != nil {
			t.Fatalf("failed to list mutating webhook configurations: %v", listMWErr)
		}
		if len(mws.Items) != 0 {
			t.Fatalf("expected mutating webhook configurations to be deleted, got %v", mws.Items)
		}
	})

	t.Run("treats not found deletion errors as success", func(t *testing.T) {
		notFoundClientset := fake.NewClientset(mwMatch.DeepCopy(), vwMatch.DeepCopy())
		notFoundClientset.PrependReactor("delete", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(admissionregistrationv1.Resource("mutatingwebhookconfigurations"), mwMatch.Name)
		})
		notFoundClientset.PrependReactor("delete", "validatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(admissionregistrationv1.Resource("validatingwebhookconfigurations"), vwMatch.Name)
		})

		if err := deleteWebhooks(context.Background(), notFoundClientset, labelSelector); err != nil {
			t.Fatalf("expected nil error on NotFound, got %v", err)
		}
	})
}

func TestScaleDeploy(t *testing.T) {
	t.Run("invalid replicas", func(t *testing.T) {
		for _, replicas := range []int{-1, math.MaxInt32 + 1} {
			clientset := fake.NewClientset()
			if err := scaleDeploy(context.Background(), clientset, "kyverno", "app.kubernetes.io/part-of=kyverno", replicas); err == nil {
				t.Fatalf("expected error for replicas=%d, got nil", replicas)
			}
		}
	})

	t.Run("scales matching deployments only", func(t *testing.T) {
		for _, targetReplicas := range []int{0, 2} {
			t.Run(fmt.Sprintf("replicas=%d", targetReplicas), func(t *testing.T) {
				matchDeploy := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kyverno-admission-controller",
						Namespace: "kyverno",
						Labels:    map[string]string{"app.kubernetes.io/part-of": "kyverno"},
					},
					Spec: appsv1.DeploymentSpec{Replicas: int32Ptr(3)},
				}
				otherLabelDeploy := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "other-deploy",
						Namespace: "kyverno",
						Labels:    map[string]string{"app.kubernetes.io/part-of": "other"},
					},
					Spec: appsv1.DeploymentSpec{Replicas: int32Ptr(3)},
				}
				otherNSDeploy := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kyverno-other-ns",
						Namespace: "default",
						Labels:    map[string]string{"app.kubernetes.io/part-of": "kyverno"},
					},
					Spec: appsv1.DeploymentSpec{Replicas: int32Ptr(3)},
				}

				clientset := fake.NewClientset(matchDeploy, otherLabelDeploy, otherNSDeploy)
				var scaleUpdates []*autoscalingv1.Scale
				clientset.PrependReactor("update", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() != "scale" {
						return false, nil, nil
					}
					updateAction := action.(k8stesting.UpdateAction)
					scale := updateAction.GetObject().(*autoscalingv1.Scale)
					scaleUpdates = append(scaleUpdates, scale)
					obj, err := clientset.Tracker().Get(appsv1.SchemeGroupVersion.WithResource("deployments"), action.GetNamespace(), scale.Name)
					if err != nil {
						return true, nil, err
					}
					deploy := obj.(*appsv1.Deployment).DeepCopy()
					replicas := scale.Spec.Replicas
					deploy.Spec.Replicas = &replicas
					if err := clientset.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("deployments"), deploy, action.GetNamespace()); err != nil {
						return true, nil, err
					}
					return true, scale, nil
				})

				if err := scaleDeploy(context.Background(), clientset, "kyverno", "app.kubernetes.io/part-of=kyverno", targetReplicas); err != nil {
					t.Fatalf("scaleDeploy returned unexpected error: %v", err)
				}

				if len(scaleUpdates) != 1 || scaleUpdates[0].Name != matchDeploy.Name || scaleUpdates[0].ResourceVersion != "" {
					t.Fatalf("expected 1 UpdateScale call for %q without resourceVersion, got %+v", matchDeploy.Name, scaleUpdates)
				}

				gotMatch, err := clientset.AppsV1().Deployments("kyverno").Get(context.Background(), matchDeploy.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("failed to get matched deployment: %v", err)
				}
				if gotMatch.Spec.Replicas == nil || *gotMatch.Spec.Replicas != int32(targetReplicas) {
					t.Fatalf("expected matched deployment replicas to be %d, got %v", targetReplicas, gotMatch.Spec.Replicas)
				}

				gotOtherLabel, err := clientset.AppsV1().Deployments("kyverno").Get(context.Background(), otherLabelDeploy.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("failed to get other-label deployment: %v", err)
				}
				if gotOtherLabel.Spec.Replicas == nil || *gotOtherLabel.Spec.Replicas != 3 {
					t.Fatalf("expected other-label deployment replicas to remain 3, got %v", gotOtherLabel.Spec.Replicas)
				}

				gotOtherNS, err := clientset.AppsV1().Deployments("default").Get(context.Background(), otherNSDeploy.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("failed to get other-ns deployment: %v", err)
				}
				if gotOtherNS.Spec.Replicas == nil || *gotOtherNS.Spec.Replicas != 3 {
					t.Fatalf("expected other-ns deployment replicas to remain 3, got %v", gotOtherNS.Spec.Replicas)
				}
			})
		}
	})

	t.Run("propagates deployment list error", func(t *testing.T) {
		listErr := errors.New("deployment list failed")
		clientset := fake.NewClientset()
		clientset.PrependReactor("list", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, listErr
		})

		err := scaleDeploy(context.Background(), clientset, "kyverno", "app.kubernetes.io/part-of=kyverno", 0)
		if !errors.Is(err, listErr) {
			t.Fatalf("expected error %v, got %v", listErr, err)
		}
	})

	t.Run("continues scaling after update errors and joins distinct errors", func(t *testing.T) {
		errFirst := errors.New("first update failed")
		errSecond := errors.New("second update failed")
		deploy1 := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kyverno-admission-controller",
				Namespace: "kyverno",
				Labels:    map[string]string{"app.kubernetes.io/part-of": "kyverno"},
			},
			Spec: appsv1.DeploymentSpec{Replicas: int32Ptr(3)},
		}
		deploy2 := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kyverno-background-controller",
				Namespace: "kyverno",
				Labels:    map[string]string{"app.kubernetes.io/part-of": "kyverno"},
			},
			Spec: appsv1.DeploymentSpec{Replicas: int32Ptr(2)},
		}
		deploy3 := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kyverno-cleanup-controller",
				Namespace: "kyverno",
				Labels:    map[string]string{"app.kubernetes.io/part-of": "kyverno"},
			},
			Spec: appsv1.DeploymentSpec{Replicas: int32Ptr(1)},
		}
		clientset := fake.NewClientset(deploy1, deploy2, deploy3)
		clientset.PrependReactor("update", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "scale" {
				return false, nil, nil
			}
			scale := action.(k8stesting.UpdateAction).GetObject().(*autoscalingv1.Scale)
			switch scale.Name {
			case deploy1.Name:
				return true, nil, errFirst
			case deploy2.Name:
				return true, nil, errSecond
			default:
				obj, err := clientset.Tracker().Get(appsv1.SchemeGroupVersion.WithResource("deployments"), action.GetNamespace(), scale.Name)
				if err != nil {
					return true, nil, err
				}
				deploy := obj.(*appsv1.Deployment).DeepCopy()
				replicas := scale.Spec.Replicas
				deploy.Spec.Replicas = &replicas
				if err := clientset.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("deployments"), deploy, action.GetNamespace()); err != nil {
					return true, nil, err
				}
				return true, scale, nil
			}
		})

		err := scaleDeploy(context.Background(), clientset, "kyverno", "app.kubernetes.io/part-of=kyverno", 0)
		if !errors.Is(err, errFirst) || !errors.Is(err, errSecond) {
			t.Fatalf("expected joined error containing %v and %v, got %v", errFirst, errSecond, err)
		}

		gotDeploy3, getErr := clientset.AppsV1().Deployments("kyverno").Get(context.Background(), deploy3.Name, metav1.GetOptions{})
		if getErr != nil {
			t.Fatalf("failed to get %s: %v", deploy3.Name, getErr)
		}
		if gotDeploy3.Spec.Replicas == nil || *gotDeploy3.Spec.Replicas != 0 {
			t.Fatalf("expected %s replicas to be scaled to 0, got %v", deploy3.Name, gotDeploy3.Spec.Replicas)
		}
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCheckHTTP(t *testing.T) {
	t.Run("succeeds on 200 OK", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		if err := checkHTTP(ctx, srv.Client(), srv.URL, 5*time.Millisecond); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
	})

	t.Run("retries on non-200 status then succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		if err := checkHTTP(ctx, srv.Client(), srv.URL, 5*time.Millisecond); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		if got := attempts.Load(); got != 3 {
			t.Fatalf("expected 3 attempts, got %d", got)
		}
	})

	t.Run("retries on connection error then succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		client := &http.Client{
			Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if attempts.Add(1) < 3 {
					return nil, errors.New("connection refused")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}),
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		if err := checkHTTP(ctx, client, "http://localhost:8000/healthz", 5*time.Millisecond); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		if got := attempts.Load(); got != 3 {
			t.Fatalf("expected 3 attempts, got %d", got)
		}
	})

	t.Run("respects context timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		err := checkHTTP(ctx, srv.Client(), srv.URL, 5*time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})
}
