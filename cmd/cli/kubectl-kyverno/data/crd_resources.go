package data

import (
	"io/fs"
	"sync"

	yaml "go.yaml.in/yaml/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/restmapper"
)

// bundledCRDDiscovery holds only the discovery fields needed from a bundled CRD, so loading the
// embedded CRDs does not decode their full OpenAPI schemas.
type bundledCRDDiscovery struct {
	Spec bundledCRDSpec `yaml:"spec"`
}

type bundledCRDSpec struct {
	Group    string              `yaml:"group"`
	Scope    string              `yaml:"scope"`
	Names    bundledCRDNames     `yaml:"names"`
	Versions []bundledCRDVersion `yaml:"versions"`
}

type bundledCRDNames struct {
	Kind     string `yaml:"kind"`
	Plural   string `yaml:"plural"`
	Singular string `yaml:"singular"`
}

type bundledCRDVersion struct {
	Name    string `yaml:"name"`
	Served  bool   `yaml:"served"`
	Storage bool   `yaml:"storage"`
}

// bundledCRDGroupResources builds RESTMapper resources from the CRDs bundled with the CLI
// (Kyverno policy, exception, report and CLI kinds), so offline scope checks can resolve their
// scope without loading them from a cluster.
var bundledCRDGroupResources = sync.OnceValues(func() ([]*restmapper.APIGroupResources, error) {
	paths, err := fs.Glob(crdsFs, crdsFolder+"/*.yaml")
	if err != nil {
		return nil, err
	}
	discoveryPaths, err := fs.Glob(crdsFs, discoveryCrdsFolder+"/*.yaml")
	if err != nil {
		return nil, err
	}
	paths = append(paths, discoveryPaths...)
	out := make([]*restmapper.APIGroupResources, 0, len(paths))
	for _, p := range paths {
		data, err := crdsFs.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var crd bundledCRDDiscovery
		if err := yaml.Unmarshal(data, &crd); err != nil {
			return nil, err
		}
		out = append(out, apiGroupResourcesFromBundledCRD(&crd))
	}
	return out, nil
})

func apiGroupResourcesFromBundledCRD(crd *bundledCRDDiscovery) *restmapper.APIGroupResources {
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
			Namespaced:   crd.Spec.Scope == "Namespaced",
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
