package variables

import (
	"fmt"
	"maps"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/store"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

type Variables struct {
	values    *v1alpha1.ValuesSpec
	variables map[string]string
}

func (v Variables) Subresources() []v1alpha1.Subresource {
	if v.values == nil {
		return nil
	}
	if len(v.values.Subresources) == 0 {
		return nil
	}
	return v.values.Subresources
}

func (v Variables) NamespaceSelectors() map[string]Labels {
	if v.values == nil {
		return nil
	}
	out := map[string]Labels{}
	for _, n := range v.values.NamespaceSelectors {
		out[n.Name] = n.Labels
	}
	// Give precedence to namespaces
	for _, n := range v.values.Namespaces {
		out[n.Name] = n.Labels
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (v Variables) Namespace(name string) *corev1.Namespace {
	if v.values == nil {
		return nil
	}
	// Give precedence to namespaces
	for _, n := range v.values.Namespaces {
		if n.Name == name {
			return &n
		}
	}
	for _, n := range v.values.NamespaceSelectors {
		if n.Name == name {
			return &corev1.Namespace{
				TypeMeta: metav1.TypeMeta{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "Namespace",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:   name,
					Labels: n.Labels,
				},
			}
		}
	}
	return nil
}

// GlobalOperation returns the admission operation declared via the
// `request.operation` global value, or an empty string if unset.
func (v Variables) GlobalOperation() string {
	if v.values == nil {
		return ""
	}
	op, _ := extractOperation(v.values.GlobalValues)
	return op
}

// extractOperation extracts `request.operation` from a values map,
// checking the nested `request.operation` path before the flat key.
func extractOperation(values map[string]interface{}) (string, bool) {
	if reqMap, ok := values["request"].(map[string]interface{}); ok {
		if op, ok := reqMap["operation"].(string); ok {
			return op, true
		}
	}
	if op, ok := values["request.operation"].(string); ok {
		return op, true
	}
	return "", false
}

// applyOperationOverride updates the effective `request.operation` in dst,
// keeping nested and flat representations consistent without mutating caller maps.
func applyOperationOverride(dst map[string]interface{}, op string) {
	if reqMap, ok := dst["request"].(map[string]interface{}); ok {
		cloned := maps.Clone(reqMap)
		cloned["operation"] = op
		dst["request"] = cloned
		delete(dst, "request.operation")
		return
	}
	dst["request.operation"] = op
}

func (v Variables) ComputeVariables(s *store.Store, policy, resource, kind string, kindMap sets.Set[string], variables ...string) (map[string]interface{}, error) {
	resourceValues := map[string]interface{}{}
	// first apply global values
	if v.values != nil {
		for k, val := range v.values.GlobalValues {
			resourceValues[k] = val
		}
		if op, ok := extractOperation(v.values.GlobalValues); ok {
			applyOperationOverride(resourceValues, op)
		}
	}
	// apply resource values
	if v.values != nil {
		for _, p := range v.values.Policies {
			if p.Name != policy {
				continue
			}
			for _, r := range p.Resources {
				if r.Name != resource {
					continue
				}
				for k, val := range r.Values {
					if k == "request" {
						if newReq, ok := val.(map[string]interface{}); ok {
							if existingReq, ok := resourceValues["request"].(map[string]interface{}); ok {
								merged := maps.Clone(existingReq)
								maps.Copy(merged, newReq)
								resourceValues["request"] = merged
								continue
							}
						}
					}
					resourceValues[k] = val
				}
				if op, ok := extractOperation(r.Values); ok {
					applyOperationOverride(resourceValues, op)
				}
			}
		}
	}
	// apply variable
	for k, val := range v.variables {
		resourceValues[k] = val
	}
	if op, ok := v.variables["request.operation"]; ok {
		applyOperationOverride(resourceValues, op)
	}
	// make sure `request.operation` is set and normalized
	op, ok := extractOperation(resourceValues)
	if !ok {
		op = "CREATE"
	}
	applyOperationOverride(resourceValues, op)
	// skipping the variable check for non matching kind
	// TODO remove dependency to store
	if kindMap.Has(kind) && len(variables) > 0 && len(resourceValues) == 0 && s.HasPolicies() {
		return nil, fmt.Errorf("policy `%s` have variables. pass the values for the variables for resource `%s` using set/values_file flag", policy, resource)
	}
	return resourceValues, nil
}

func (v Variables) SetInStore(s *store.Store) {
	storePolicies := []store.Policy{}
	if v.values != nil {
		for _, p := range v.values.Policies {
			sp := store.Policy{
				Name: p.Name,
			}
			for _, r := range p.Rules {
				sr := store.Rule{
					Name:          r.Name,
					Values:        r.Values,
					ForEachValues: r.ForeachValues,
				}
				sp.Rules = append(sp.Rules, sr)
			}
			storePolicies = append(storePolicies, sp)
		}
	}
	s.SetPolicies(storePolicies...)
}
