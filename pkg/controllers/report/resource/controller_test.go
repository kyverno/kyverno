package resource

import (
	"context"
	"fmt"
	"sort"
	"testing"

	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	restmapperutils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	"gotest.tools/v3/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func matchResourcesFor(group, version, resource string) *admissionregistrationv1.MatchResources {
	return &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{group},
						APIVersions: []string{version},
						Resources:   []string{resource},
					},
				},
			},
		},
	}
}

// TestKindsFromPolicyAndAutogen verifies that kindsFromPolicyAndAutogen aggregates kinds from a
// policy's own match constraints with every autogen'd config's match constraints - this is the fix
// for #17369: the IVPol/NIVPol branches of updateDynamicWatchers previously only looked at a policy's
// own match constraints and never picked up autogen'd targets (built-in controllers, or custom-CRD
// extraction-mode targets), so background-scan never watched/scanned them.
func TestKindsFromPolicyAndAutogen(t *testing.T) {
	restMapper, err := restmapperutils.GetRESTMapper(nil)
	assert.NilError(t, err)

	tests := []struct {
		name                    string
		matchConstraints        *admissionregistrationv1.MatchResources
		autogenMatchConstraints []*admissionregistrationv1.MatchResources
		wantKinds               []string
	}{
		{
			name:                    "no autogen configs, only base kinds",
			matchConstraints:        matchResourcesFor("", "v1", "pods"),
			autogenMatchConstraints: nil,
			wantKinds:               []string{"v1/Pod"},
		},
		{
			name:             "autogen'd kinds are included alongside the base kind",
			matchConstraints: matchResourcesFor("", "v1", "pods"),
			autogenMatchConstraints: []*admissionregistrationv1.MatchResources{
				matchResourcesFor("apps", "v1", "deployments"),
				matchResourcesFor("apps", "v1", "statefulsets"),
			},
			wantKinds: []string{"v1/Pod", "apps/v1/Deployment", "apps/v1/StatefulSet"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kinds := kindsFromPolicyAndAutogen(tt.matchConstraints, tt.autogenMatchConstraints, restMapper)
			sort.Strings(kinds)
			want := append([]string{}, tt.wantKinds...)
			sort.Strings(want)
			assert.DeepEqual(t, kinds, want)
		})
	}
}

func TestListResourceHashesPaginates(t *testing.T) {
	objects := []unstructured.Unstructured{
		{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"uid": "uid-a", "name": "config-a", "namespace": "namespace-a", "resourceVersion": "11",
			},
			"data": map[string]interface{}{"value": "a"},
		}},
		{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"uid": "uid-b", "name": "config-b", "namespace": "namespace-b", "resourceVersion": "12",
			},
			"data": map[string]interface{}{"value": "b"},
		}},
	}
	calls := 0
	list := func(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		calls++
		if calls > len(objects) {
			return nil, fmt.Errorf("unexpected LIST call %d", calls)
		}
		wantContinue := ""
		if calls == 2 {
			wantContinue = "next"
		}
		if opts.Limit != 500 || opts.Continue != wantContinue {
			return nil, fmt.Errorf("LIST options = %+v, want limit=500 and continue=%q", opts, wantContinue)
		}
		page := &unstructured.UnstructuredList{
			Items: []unstructured.Unstructured{objects[calls-1]},
		}
		page.SetResourceVersion("100")
		if calls == 1 {
			page.SetContinue("next")
		}
		return page, nil
	}

	hashes, rv, err := listResourceHashes(t.Context(), list)
	assert.NilError(t, err)
	assert.Equal(t, calls, 2)
	assert.Equal(t, rv, "100")
	assert.Equal(t, len(hashes), 2)
	for _, obj := range objects {
		assert.DeepEqual(t, hashes[obj.GetUID()], Resource{
			Hash:      reportutils.CalculateResourceHash(obj),
			Name:      obj.GetName(),
			Namespace: obj.GetNamespace(),
		})
	}
}

func TestListResourceHashesRestartsExpiredSnapshot(t *testing.T) {
	expired := false
	list := func(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		if opts.Limit != 500 {
			return nil, fmt.Errorf("LIST limit = %d, want 500", opts.Limit)
		}
		if opts.Continue != "" {
			expired = true
			return nil, apierrors.NewResourceExpired("expired continuation")
		}
		page := &unstructured.UnstructuredList{}
		var obj unstructured.Unstructured
		if expired {
			page.SetResourceVersion("20")
			obj.SetUID("new")
		} else {
			page.SetResourceVersion("10")
			page.SetContinue("next")
			obj.SetUID("old")
		}
		page.Items = []unstructured.Unstructured{obj}
		return page, nil
	}

	hashes, rv, err := listResourceHashes(t.Context(), list)
	assert.NilError(t, err)
	if rv != "20" || len(hashes) != 1 || hashes["new"].Hash == "" {
		t.Fatalf("expected only the new resource hash at version 20, got %v at %q", hashes, rv)
	}
}
