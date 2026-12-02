package engine

import (
	"github.com/kyverno/kyverno/pkg/toggle"
	ctrl "sigs.k8s.io/controller-runtime"
)

// namespacedPoliciesEnabled is a variable so tests can override it.
var namespacedPoliciesEnabled = toggle.EnableNamespacedPolicies.Enabled

// dropNamespaced reports whether req is a namespaced policy while namespaced policies are disabled.
func dropNamespaced(req ctrl.Request) bool {
	return req.NamespacedName.Namespace != "" && !namespacedPoliciesEnabled()
}
