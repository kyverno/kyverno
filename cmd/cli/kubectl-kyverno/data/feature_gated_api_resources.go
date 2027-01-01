package data

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/restmapper"
)

// featureGatedBuiltinAPIGroupResources adds built-in Kubernetes APIs that Kyverno supports but
// that are not served by the default kind cluster used to generate api-group-resources.json
// because they require enabling a feature gate or runtime-config version. Keep the supported
// admissionregistration.k8s.io versions in sync with policy/load.go.
var featureGatedBuiltinAPIGroupResources = []*restmapper.APIGroupResources{{
	Group: metav1.APIGroup{
		Name: "admissionregistration.k8s.io",
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: "admissionregistration.k8s.io/v1", Version: "v1"},
			{GroupVersion: "admissionregistration.k8s.io/v1alpha1", Version: "v1alpha1"},
			{GroupVersion: "admissionregistration.k8s.io/v1beta1", Version: "v1beta1"},
		},
	},
	VersionedResources: map[string][]metav1.APIResource{
		"v1":       mutatingAdmissionPolicyAPIResources(),
		"v1alpha1": mutatingAdmissionPolicyAPIResources(),
		"v1beta1":  mutatingAdmissionPolicyAPIResources(),
	},
}}

func mutatingAdmissionPolicyAPIResources() []metav1.APIResource {
	verbs := metav1.Verbs{"create", "delete", "deletecollection", "get", "list", "patch", "update", "watch"}
	return []metav1.APIResource{
		{
			Name:         "mutatingadmissionpolicies",
			SingularName: "mutatingadmissionpolicy",
			Namespaced:   false,
			Kind:         "MutatingAdmissionPolicy",
			Verbs:        verbs,
			Categories:   []string{"api-extensions"},
		},
		{
			Name:         "mutatingadmissionpolicybindings",
			SingularName: "mutatingadmissionpolicybinding",
			Namespaced:   false,
			Kind:         "MutatingAdmissionPolicyBinding",
			Verbs:        verbs,
			Categories:   []string{"api-extensions"},
		},
	}
}
