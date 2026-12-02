package namespacedpolicies

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

func listKinds() map[schema.GroupVersionResource]string {
	out := map[schema.GroupVersionResource]string{}
	for _, k := range kinds {
		out[schema.GroupVersionResource{Group: policiesGroup, Version: "v1beta1", Resource: k.Plural}] = k.Kind + "List"
	}
	return out
}

func crdFor(kind, plural string) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + policiesGroup},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group:    policiesGroup,
			Names:    apiextensionsv1.CustomResourceDefinitionNames{Plural: plural, Kind: kind},
			Scope:    apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1beta1", Served: true, Storage: true}},
		},
	}
}

func allCRDs() []runtime.Object {
	var crds []runtime.Object
	for _, k := range kinds {
		crds = append(crds, crdFor(k.Kind, k.Plural))
	}
	return crds
}

func obj(kind, ns, name string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{}
	o.SetAPIVersion(policiesGroup + "/v1beta1")
	o.SetKind(kind)
	o.SetNamespace(ns)
	o.SetName(name)
	return o
}

func TestRun_NoCRDs(t *testing.T) {
	var out bytes.Buffer
	err := run(context.Background(), &out, apiextensionsfake.NewSimpleClientset(),
		fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds()))
	require.NoError(t, err)
	require.Contains(t, out.String(), "no namespaced policy resources found")
}

func TestRun_CRDsNoInstances(t *testing.T) {
	var out bytes.Buffer
	err := run(context.Background(), &out, apiextensionsfake.NewSimpleClientset(allCRDs()...),
		fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds()))
	require.NoError(t, err)
}

func TestRun_FailsWhenInstancesExist(t *testing.T) {
	dyn := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds(),
		obj("NamespacedValidatingPolicy", "tenant-a", "nvpol-1"),
		obj("NamespacedValidatingPolicy", "tenant-b", "nvpol-2"),
		obj("NamespacedDeletingPolicy", "tenant-a", "ndpol-1"),
	)
	var out bytes.Buffer
	err := run(context.Background(), &out, apiextensionsfake.NewSimpleClientset(allCRDs()...), dyn)
	require.Error(t, err)
	require.Contains(t, err.Error(), "found 3 namespaced policy resource")
	require.Contains(t, out.String(), "NamespacedValidatingPolicy: 2")
	require.Contains(t, out.String(), "tenant-a/nvpol-1")
	require.Contains(t, out.String(), "NamespacedDeletingPolicy: 1")
}

func TestCommandIsHidden(t *testing.T) {
	require.True(t, Command().Hidden)
}

func TestSettingHintsMatchChartValues(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "charts", "kyverno", "values.yaml"))
	require.NoError(t, err)
	require.Contains(t, string(raw), "acknowledgeNamespacedPoliciesNotEnforced:")
	require.Contains(t, string(raw), "namespacedPolicies:")
	require.Equal(t, "upgrade.acknowledgeNamespacedPoliciesNotEnforced=true", acknowledgeSettingHint)
	require.Equal(t, "features.namespacedPolicies.enabled=true", enableSettingHint)
}
