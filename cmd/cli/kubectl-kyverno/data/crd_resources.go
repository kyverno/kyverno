package data

import (
	"io/fs"
	"sync"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/yaml"
)

// bundledCRDGroupResources builds RESTMapper resources from the CRDs bundled with the CLI
// (Kyverno policy, exception, report and CLI kinds), so offline scope checks can resolve their
// scope without loading them from a cluster.
var bundledCRDGroupResources = sync.OnceValues(func() ([]*restmapper.APIGroupResources, error) {
	paths, err := fs.Glob(crdsFs, crdsFolder+"/*.yaml")
	if err != nil {
		return nil, err
	}
	out := make([]*restmapper.APIGroupResources, 0, len(paths))
	for _, p := range paths {
		data, err := crdsFs.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(data, &crd); err != nil {
			return nil, err
		}
		out = append(out, apiGroupResourcesFromBundledCRD(&crd))
	}
	return out, nil
})

func apiGroupResourcesFromBundledCRD(crd *apiextensionsv1.CustomResourceDefinition) *restmapper.APIGroupResources {
	group := metav1.APIGroup{Name: crd.Spec.Group}
	versioned := make(map[string][]metav1.APIResource, len(crd.Spec.Versions))
	for _, v := range crd.Spec.Versions {
		if !v.Served {
			continue
		}
		gv := schema.GroupVersion{Group: crd.Spec.Group, Version: v.Name}.String()
		group.Versions = append(group.Versions, metav1.GroupVersionForDiscovery{GroupVersion: gv, Version: v.Name})
		if v.Storage || group.PreferredVersion.Version == "" {
			group.PreferredVersion = metav1.GroupVersionForDiscovery{GroupVersion: gv, Version: v.Name}
		}
		versioned[v.Name] = []metav1.APIResource{{
			Name:         crd.Spec.Names.Plural,
			SingularName: crd.Spec.Names.Singular,
			Namespaced:   crd.Spec.Scope == apiextensionsv1.NamespaceScoped,
			Kind:         crd.Spec.Names.Kind,
			Verbs:        metav1.Verbs{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"},
			Group:        crd.Spec.Group,
			Version:      v.Name,
		}}
	}
	return &restmapper.APIGroupResources{
		Group:              group,
		VersionedResources: versioned,
	}
}
