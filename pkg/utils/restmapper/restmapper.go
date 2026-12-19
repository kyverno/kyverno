package restmapper

import (
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/discovery/cached/memory"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/restmapper"
)

func GetRESTMapper(client dclient.Interface) (meta.RESTMapper, error) {
	if client != nil && client.Discovery() != nil && client.Discovery().RESTMapper() != nil {
		return client.Discovery().RESTMapper(), nil
	}

	var restMapper meta.RESTMapper

	// check that it is not a fake client
	isFake := false
	if client != nil {
		if kc := client.GetKubeClient(); kc == nil {
			isFake = true
		} else if _, ok := kc.(*kubefake.Clientset); ok {
			isFake = true
		}
	}

	if client != nil && !isFake {
		dc := client.GetKubeClient().Discovery()
		cachedDiscovery := memory.NewMemCacheClient(dc)
		restMapper = restmapper.NewDeferredDiscoveryRESTMapper(cachedDiscovery)
	} else {
		baseResources, err := data.APIGroupResources()
		if err != nil {
			return nil, err
		}
		var suppliedResources []*restmapper.APIGroupResources
		if processor := data.GetProcessor(); processor != nil {
			suppliedResources = processor.GetResourceGroups()
		}
		restMapper = restmapper.NewDiscoveryRESTMapper(data.MergeAPIGroupResources(baseResources, suppliedResources))
	}
	return restMapper, nil
}
