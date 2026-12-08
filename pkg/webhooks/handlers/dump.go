package handlers

import (
	"context"
	"strings"
	"time"

	"github.com/go-logr/logr"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

func (inner AdmissionHandler) WithDump(
	enabled bool,
) AdmissionHandler {
	if !enabled {
		return inner
	}
	return inner.withDump().WithTrace("DUMP")
}

func (inner AdmissionHandler) withDump() AdmissionHandler {
	return func(ctx context.Context, logger logr.Logger, request AdmissionRequest, startTime time.Time) AdmissionResponse {
		response := inner(ctx, logger, request, startTime)
		dumpPayload(logger, request, response)
		return response
	}
}

func dumpPayload(
	logger logr.Logger,
	request AdmissionRequest,
	response AdmissionResponse,
) {
	reqPayload, err := newAdmissionRequestPayload(request)
	if err != nil {
		logger.Error(err, "Failed to extract resources")
	} else {
		logger = logger.WithValues("admission.response", response, "admission.request", reqPayload)
		logger.Info("admission request dump")
	}
}

// admissionRequestPayload holds a copy of the AdmissionRequest payload
type admissionRequestPayload struct {
	UID                types.UID                    `json:"uid"`
	Kind               metav1.GroupVersionKind      `json:"kind"`
	Resource           metav1.GroupVersionResource  `json:"resource"`
	SubResource        string                       `json:"subResource,omitempty"`
	RequestKind        *metav1.GroupVersionKind     `json:"requestKind,omitempty"`
	RequestResource    *metav1.GroupVersionResource `json:"requestResource,omitempty"`
	RequestSubResource string                       `json:"requestSubResource,omitempty"`
	Name               string                       `json:"name,omitempty"`
	Namespace          string                       `json:"namespace,omitempty"`
	Operation          string                       `json:"operation"`
	UserInfo           authenticationv1.UserInfo    `json:"userInfo"`
	Roles              []string                     `json:"roles"`
	ClusterRoles       []string                     `json:"clusterRoles"`
	Object             unstructured.Unstructured    `json:"object,omitempty"`
	OldObject          unstructured.Unstructured    `json:"oldObject,omitempty"`
	DryRun             *bool                        `json:"dryRun,omitempty"`
	Options            unstructured.Unstructured    `json:"options,omitempty"`
}

func newAdmissionRequestPayload(
	request AdmissionRequest,
) (*admissionRequestPayload, error) {
	newResource, oldResource, err := admissionutils.ExtractResources(nil, request.AdmissionRequest)
	if err != nil {
		return nil, err
	}
	options := new(unstructured.Unstructured)
	if request.Options.Raw != nil {
		options, err = kubeutils.BytesToUnstructured(request.Options.Raw)
		if err != nil {
			return nil, err
		}
	}
	return redactPayload(&admissionRequestPayload{
		UID:                request.UID,
		Kind:               request.Kind,
		Resource:           request.Resource,
		SubResource:        request.SubResource,
		RequestKind:        request.RequestKind,
		RequestResource:    request.RequestResource,
		RequestSubResource: request.RequestSubResource,
		Name:               request.Name,
		Namespace:          request.Namespace,
		Operation:          string(request.Operation),
		UserInfo:           request.UserInfo,
		Roles:              request.Roles,
		ClusterRoles:       request.ClusterRoles,
		Object:             newResource,
		OldObject:          oldResource,
		DryRun:             request.DryRun,
		Options:            *options,
	})
}

const (
	redactedValue         = "**REDACTED**"
	lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
)

func redactPayload(payload *admissionRequestPayload) (*admissionRequestPayload, error) {
	switch {
	case strings.EqualFold(payload.Kind.Kind, "Secret"):
		if payload.Object.Object != nil {
			obj, err := kubeutils.RedactSecret(&payload.Object)
			if err != nil {
				return nil, err
			}
			payload.Object = obj
		}
		if payload.OldObject.Object != nil {
			oldObj, err := kubeutils.RedactSecret(&payload.OldObject)
			if err != nil {
				return nil, err
			}
			payload.OldObject = oldObj
		}
	case strings.EqualFold(payload.Kind.Kind, "ConfigMap"):
		redactConfigMap(&payload.Object)
		redactConfigMap(&payload.OldObject)
	case strings.EqualFold(payload.Kind.Kind, "Pod"):
		redactPod(&payload.Object)
		redactPod(&payload.OldObject)
	}
	return payload, nil
}

func redactLastAppliedAnnotation(resource *unstructured.Unstructured) {
	if resource.Object == nil {
		return
	}
	annotations, found, err := unstructured.NestedMap(resource.Object, "metadata", "annotations")
	if err != nil || !found {
		return
	}
	if _, found := annotations[lastAppliedAnnotation]; !found {
		return
	}
	annotations[lastAppliedAnnotation] = redactedValue
	_ = unstructured.SetNestedMap(resource.Object, annotations, "metadata", "annotations")
}

func redactConfigMap(resource *unstructured.Unstructured) {
	if resource.Object == nil {
		return
	}
	redactLastAppliedAnnotation(resource)
	for _, field := range []string{"data", "binaryData"} {
		values, found, err := unstructured.NestedMap(resource.Object, field)
		if err != nil || !found {
			continue
		}
		for key := range values {
			values[key] = redactedValue
		}
		if err := unstructured.SetNestedMap(resource.Object, values, field); err != nil {
			continue
		}
	}
}

func redactPod(resource *unstructured.Unstructured) {
	if resource.Object == nil {
		return
	}
	redactLastAppliedAnnotation(resource)
	for _, field := range []string{"containers", "initContainers", "ephemeralContainers"} {
		containers, found, err := unstructured.NestedSlice(resource.Object, "spec", field)
		if err != nil || !found {
			continue
		}
		for _, container := range containers {
			object, ok := container.(map[string]interface{})
			if !ok {
				continue
			}
			env, found, err := unstructured.NestedSlice(object, "env")
			if err != nil || !found {
				continue
			}
			for _, entry := range env {
				variable, ok := entry.(map[string]interface{})
				if !ok {
					continue
				}
				if _, found := variable["value"]; found {
					variable["value"] = redactedValue
				}
			}
			if err := unstructured.SetNestedSlice(object, env, "env"); err != nil {
				continue
			}
		}
		if err := unstructured.SetNestedSlice(resource.Object, containers, "spec", field); err != nil {
			continue
		}
	}
}
