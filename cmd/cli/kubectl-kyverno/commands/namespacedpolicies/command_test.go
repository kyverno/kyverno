package namespacedpolicies

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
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

func TestRun_ListsServedVersionNotStorageVersion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		versions []apiextensionsv1.CustomResourceDefinitionVersion
		listed   string
	}{
		{
			name: "stored v1beta1 but only v1 served",
			versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true},
				{Name: "v1beta1", Served: false, Storage: true},
			},
			listed: "v1",
		},
		{
			name: "several served prefers v1",
			versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1alpha1", Served: true},
				{Name: "v1beta1", Served: true, Storage: true},
				{Name: "v1", Served: true},
			},
			listed: "v1",
		},
		{
			name: "v1beta1 and v1alpha1 served prefers v1beta1",
			versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1alpha1", Served: true, Storage: true},
				{Name: "v1beta1", Served: true},
			},
			listed: "v1beta1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var crds []runtime.Object
			listKinds := map[schema.GroupVersionResource]string{}
			for _, k := range kinds {
				crd := crdFor(k.Kind, k.Plural)
				crd.Spec.Versions = tc.versions
				crds = append(crds, crd)
				// Only the expected version is registered, so listing any other one panics.
				listKinds[schema.GroupVersionResource{Group: policiesGroup, Version: tc.listed, Resource: k.Plural}] = k.Kind + "List"
			}
			o := obj("NamespacedValidatingPolicy", "tenant-a", "nvpol-1")
			o.SetAPIVersion(policiesGroup + "/" + tc.listed)
			dyn := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, o)
			var out bytes.Buffer
			err := run(context.Background(), &out, apiextensionsfake.NewSimpleClientset(crds...), dyn)
			require.Error(t, err)
			require.Contains(t, out.String(), "tenant-a/nvpol-1")
		})
	}
}

func TestRun_FailsWhenNoVersionServed(t *testing.T) {
	crd := crdFor("NamespacedValidatingPolicy", "namespacedvalidatingpolicies")
	crd.Spec.Versions = []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1beta1", Storage: true}}
	err := run(context.Background(), &bytes.Buffer{}, apiextensionsfake.NewSimpleClientset(crd),
		fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds()))
	require.ErrorContains(t, err, "no served version")
}

func TestRun_SkipsPoliciesOwnedByOtherControllers(t *testing.T) {
	withMode := func(o *unstructured.Unstructured, mode string) *unstructured.Unstructured {
		require.NoError(t, unstructured.SetNestedField(o.Object, mode, "spec", "evaluation", "mode"))
		return o
	}
	t.Run("only foreign policies pass", func(t *testing.T) {
		dyn := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds(),
			withMode(obj("NamespacedValidatingPolicy", "tenant-a", "envoy"), "Envoy"),
			withMode(obj("NamespacedValidatingPolicy", "tenant-a", "http"), "HTTP"),
		)
		var out bytes.Buffer
		err := run(context.Background(), &out, apiextensionsfake.NewSimpleClientset(allCRDs()...), dyn)
		require.NoError(t, err)
	})
	t.Run("Kyverno-owned modes are counted", func(t *testing.T) {
		dyn := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds(),
			withMode(obj("NamespacedValidatingPolicy", "tenant-a", "envoy"), "Envoy"),
			withMode(obj("NamespacedValidatingPolicy", "tenant-a", "json"), "JSON"),
			withMode(obj("NamespacedValidatingPolicy", "tenant-a", "kube"), "Kubernetes"),
			obj("NamespacedValidatingPolicy", "tenant-a", "default"),
		)
		var out bytes.Buffer
		err := run(context.Background(), &out, apiextensionsfake.NewSimpleClientset(allCRDs()...), dyn)
		require.Error(t, err)
		require.Contains(t, err.Error(), "found 3 namespaced policy resource")
		require.NotContains(t, out.String(), "tenant-a/envoy")
	})
}

// TestRun_APIErrorsFailClosed checks that an API error while reading CRDs or listing policies fails the
// check instead of being treated as "no namespaced policies". Only NotFound on the CRD means "none".
func TestRun_APIErrorsFailClosed(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "test"}, "x", errors.New("denied"))
	tests := []struct {
		name    string
		crdGet  error
		list    error
		wantErr bool
	}{
		{name: "forbidden CRD get", crdGet: forbidden, wantErr: true},
		{name: "failed policy list", list: forbidden, wantErr: true},
		{name: "CRD not found is success", crdGet: apierrors.NewNotFound(schema.GroupResource{Resource: "customresourcedefinitions"}, "x")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := apiextensionsfake.NewSimpleClientset(allCRDs()...)
			if tt.crdGet != nil {
				api.PrependReactor("get", "customresourcedefinitions", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.crdGet
				})
			}
			dyn := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds())
			if tt.list != nil {
				dyn.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.list
				})
			}
			var out bytes.Buffer
			err := run(context.Background(), &out, api, dyn)
			if tt.wantErr {
				require.Error(t, err)
				require.True(t, apierrors.IsForbidden(errors.Unwrap(err)), "the API error is returned: %v", err)
				require.NotContains(t, out.String(), "no namespaced policy resources found")
				return
			}
			require.NoError(t, err)
			require.Contains(t, out.String(), "no namespaced policy resources found")
		})
	}
}
