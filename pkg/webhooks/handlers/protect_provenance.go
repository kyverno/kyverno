package handlers

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/pkg/background/generate/provenance"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	admissionv1 "k8s.io/api/admission/v1"
)

// WithGenerateProvenanceProtection keeps generation annotations controller-owned on resource routes.
func (inner AdmissionHandler) WithGenerateProvenanceProtection(controllerUsernames ...string) AdmissionHandler {
	return func(ctx context.Context, logger logr.Logger, request AdmissionRequest, startTime time.Time) AdmissionResponse {
		if isControllerUsername(request.UserInfo.Username, controllerUsernames) {
			return inner(ctx, logger, request, startTime)
		}
		// Only protect provenance annotations on UPDATE. Consumers verify provenance via
		// provenance.Store.Verify() (HMAC-SHA256 bound to Kind/Name/UID), so copied or forged
		// stamps on CREATE fail closed while downstream controllers remain free to copy annotations.
		if request.Operation != admissionv1.Update {
			return inner(ctx, logger, request, startTime)
		}
		newResource, oldResource, err := admissionutils.ExtractResources(nil, request.AdmissionRequest)
		if err != nil {
			logger.Error(err, "failed to extract resources")
			return admissionutils.Response(request.UID, err)
		}
		newStamp, newStampSet := newResource.GetAnnotations()[provenance.Annotation]
		oldStamp, oldStampSet := oldResource.GetAnnotations()[provenance.Annotation]
		if newStampSet != oldStampSet || newStamp != oldStamp {
			logger.V(2).Info("access to Kyverno generate provenance is not authorized")
			return admissionutils.Response(request.UID, errors.New("Kyverno generate provenance can only be set by Kyverno"))
		}
		return inner(ctx, logger, request, startTime)
	}
}
