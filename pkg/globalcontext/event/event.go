package event

import (
	kyvernov2beta1 "github.com/kyverno/kyverno/api/kyverno/v2beta1"
	"github.com/kyverno/kyverno/pkg/event"
	corev1 "k8s.io/api/core/v1"
)

const (
	source = "globalcontext-controller"
	action = "Retrying"

	deprecationAction = "Deprecated"
	invalidAction     = "NotServed"
)

func NewErrorEvent(regarding corev1.ObjectReference, err error) event.Info {
	return event.Info{
		Regarding: regarding,
		Source:    source,
		Reason:    event.PolicyError,
		Message:   err.Error(),
		Action:    action,
		Type:      corev1.EventTypeWarning,
	}
}

// ObjectReference returns the Event reference for gce. Kind and apiVersion are set explicitly
// because objects from a lister have an empty TypeMeta, which leaves the Event undiscoverable.
func ObjectReference(gce *kyvernov2beta1.GlobalContextEntry) corev1.ObjectReference {
	return corev1.ObjectReference{
		APIVersion: kyvernov2beta1.SchemeGroupVersion.String(),
		Kind:       "GlobalContextEntry",
		Name:       gce.Name,
		Namespace:  gce.Namespace,
		UID:        gce.UID,
	}
}

// NewDeprecationEvent returns a Warning Event reporting that the entry still uses a deprecated field.
func NewDeprecationEvent(regarding corev1.ObjectReference, message string) event.Info {
	return event.Info{
		Regarding: regarding,
		Source:    source,
		Reason:    event.DeprecatedFieldPresent,
		Message:   message,
		Action:    deprecationAction,
		Type:      corev1.EventTypeWarning,
	}
}

// NewInvalidEntryEvent returns a Warning Event reporting that the controller refused to serve the entry.
func NewInvalidEntryEvent(regarding corev1.ObjectReference, err error) event.Info {
	return event.Info{
		Regarding: regarding,
		Source:    source,
		Reason:    event.GlobalContextEntryInvalid,
		Message:   err.Error(),
		Action:    invalidAction,
		Type:      corev1.EventTypeWarning,
	}
}
