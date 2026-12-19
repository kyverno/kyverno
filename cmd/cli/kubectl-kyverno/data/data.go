package data

import (
	"embed"
	"encoding/json"
	"io/fs"
	"sync"

	"k8s.io/client-go/restmapper"
)

const crdsFolder = "crds"

//go:embed crds
var crdsFs embed.FS

//go:embed api-group-resources.json
var apiGroupResources []byte

// APIGroupResource for --crd flag
var _apiGroupResources = sync.OnceValues(func() ([]*restmapper.APIGroupResources, error) {
	var decoded []*restmapper.APIGroupResources
	if err := json.Unmarshal(apiGroupResources, &decoded); err != nil {
		return nil, err
	}
	bundled, err := bundledCRDGroupResources()
	if err != nil {
		return nil, err
	}
	out := make([]*restmapper.APIGroupResources, 0, len(decoded)+len(bundled))
	out = append(out, decoded...)
	out = append(out, bundled...)
	return out, nil
})

func Crds() (fs.FS, error) {
	return fs.Sub(crdsFs, crdsFolder)
}

func APIGroupResources() ([]*restmapper.APIGroupResources, error) {
	return _apiGroupResources()
}

type crdProcessor struct {
	apiGroupResources []*restmapper.APIGroupResources
	mutex             sync.RWMutex
}

func NewCRDProcessor(resources []*restmapper.APIGroupResources) *crdProcessor {
	return &crdProcessor{
		apiGroupResources: resources,
	}
}

func (p *crdProcessor) UpdateResourceGroups(resources []*restmapper.APIGroupResources) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.apiGroupResources = resources
}

func (p *crdProcessor) GetResourceGroups() []*restmapper.APIGroupResources {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.apiGroupResources == nil {
		return nil
	}
	return p.apiGroupResources
}
