package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func nsPolicyRequest(group, kind string, op admissionv1.Operation, oldObj, newObj string) admissionv1.AdmissionRequest {
	return admissionv1.AdmissionRequest{
		Kind:      metav1.GroupVersionKind{Group: group, Version: "v1beta1", Kind: kind},
		Namespace: "tenant-a",
		Name:      "p",
		Operation: op,
		OldObject: runtime.RawExtension{Raw: []byte(oldObj)},
		Object:    runtime.RawExtension{Raw: []byte(newObj)},
	}
}

func TestDecideNamespacedPolicyWrite(t *testing.T) {
	const (
		spec      = `{"metadata":{"name":"p"},"spec":{"validations":[{"expression":"true"}],"evaluation":{"mode":"Kubernetes"}}}`
		specKeys  = `{"spec":{"evaluation":{"mode":"Kubernetes"},"validations":[{"expression":"true"}]},"metadata":{"name":"p"}}`
		specLabel = `{"metadata":{"name":"p","labels":{"a":"b"},"finalizers":[]},"spec":{"validations":[{"expression":"true"}],"evaluation":{"mode":"Kubernetes"}}}`
		specNew   = `{"metadata":{"name":"p"},"spec":{"validations":[{"expression":"false"}],"evaluation":{"mode":"Kubernetes"}}}`
	)
	tests := []struct {
		name    string
		enabled bool
		request admissionv1.AdmissionRequest
		deny    bool
		// allowed means success without delegating to the inner handler
		allowed bool
	}{
		{name: "enabled allows create", enabled: true, request: nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", admissionv1.Create, "", spec)},
		{name: "enabled allows spec update", enabled: true, request: nsPolicyRequest(policiesGroup, "NamespacedMutatingPolicy", admissionv1.Update, spec, specNew)},
		{name: "disabled denies create nvpol", request: nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", admissionv1.Create, "", spec), deny: true},
		{name: "disabled denies create nmpol", request: nsPolicyRequest(policiesGroup, "NamespacedMutatingPolicy", admissionv1.Create, "", spec), deny: true},
		{name: "disabled denies create ngpol", request: nsPolicyRequest(policiesGroup, "NamespacedGeneratingPolicy", admissionv1.Create, "", spec), deny: true},
		{name: "disabled denies create nivpol", request: nsPolicyRequest(policiesGroup, "NamespacedImageValidatingPolicy", admissionv1.Create, "", spec), deny: true},
		{name: "disabled denies create ndpol", request: nsPolicyRequest(policiesGroup, "NamespacedDeletingPolicy", admissionv1.Create, "", spec), deny: true},
		{name: "disabled denies spec update", request: nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", admissionv1.Update, spec, specNew), deny: true},
		{name: "disabled allows metadata-only update", request: nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", admissionv1.Update, spec, specLabel), allowed: true},
		{name: "disabled allows re-apply with reordered keys", request: nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", admissionv1.Update, spec, specKeys), allowed: true},
		{name: "disabled denies update with undecodable old object", request: nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", admissionv1.Update, "{", spec), deny: true},
		{name: "disabled allows delete", request: nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", admissionv1.Delete, spec, "")},
		{name: "disabled ignores cluster-scoped kind", request: nsPolicyRequest(policiesGroup, "ValidatingPolicy", admissionv1.Create, "", spec)},
		{name: "disabled ignores CEL PolicyException", request: nsPolicyRequest(policiesGroup, "PolicyException", admissionv1.Create, "", spec)},
		{name: "disabled ignores policy owned by another controller", request: nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", admissionv1.Create, "", `{"spec":{"evaluation":{"mode":"Envoy"}}}`)},
		{name: "disabled denies JSON mode policy", request: nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", admissionv1.Create, "", `{"spec":{"evaluation":{"mode":"JSON"}}}`), deny: true},
		{name: "disabled ignores same kind name in another group", request: nsPolicyRequest("example.com", "NamespacedValidatingPolicy", admissionv1.Create, "", spec)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allowed, err := decideNamespacedPolicyWrite(tt.request, tt.enabled)
			assert.Equal(t, tt.allowed, allowed)
			if tt.deny {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.request.Kind.Kind)
				assert.Contains(t, err.Error(), "features.namespacedPolicies.enabled=true")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestWithNamespacedPolicyDenialChain checks the decorator short-circuits a denied request,
// delegates a delete, answers an unchanged-spec update itself, and is never reached by subresource requests when chained inside
// WithSubResourceFilter() as server.go does.
func TestWithNamespacedPolicyDenialChain(t *testing.T) {
	tests := []struct {
		name        string
		subResource string
		operation   admissionv1.Operation
		// oldObj and newObj default to the same spec
		oldObj, newObj string
		wantInner      bool
		wantAllowed    bool
	}{
		{name: "create denied without reaching inner", operation: admissionv1.Create, wantAllowed: false},
		{name: "delete delegates to inner", operation: admissionv1.Delete, wantInner: true, wantAllowed: true},
		{name: "unchanged-spec update is allowed without reaching inner", operation: admissionv1.Update, wantAllowed: true},
		// different specs, so only the subresource filter running first can allow it; the base-resource
		// request below is the denial control
		{name: "status subresource is answered by the subresource filter", subResource: "status", operation: admissionv1.Update, oldObj: `{"spec":{"a":1}}`, newObj: `{"spec":{"a":2}}`, wantAllowed: true},
		{name: "same spec change on the base resource is denied", operation: admissionv1.Update, oldObj: `{"spec":{"a":1}}`, newObj: `{"spec":{"a":2}}`, wantAllowed: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var innerCalled bool
			inner := AdmissionHandler(func(ctx context.Context, logger logr.Logger, request AdmissionRequest, startTime time.Time) AdmissionResponse {
				innerCalled = true
				return AdmissionResponse{Allowed: true}
			})
			handler := inner.withNamespacedPolicyDenial(func() bool { return false }).WithSubResourceFilter()
			oldObj, newObj := tt.oldObj, tt.newObj
			if oldObj == "" {
				oldObj, newObj = `{"spec":{}}`, `{"spec":{}}`
			}
			req := nsPolicyRequest(policiesGroup, "NamespacedValidatingPolicy", tt.operation, oldObj, newObj)
			req.SubResource = tt.subResource
			resp := handler(context.TODO(), logr.Discard(), AdmissionRequest{AdmissionRequest: req}, time.Now())
			assert.Equal(t, tt.wantInner, innerCalled)
			assert.Equal(t, tt.wantAllowed, resp.Allowed)
		})
	}
}
