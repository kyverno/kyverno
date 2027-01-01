package processor

import (
	"fmt"

	"github.com/go-git/go-billy/v5"
	clicontext "github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/context"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	gctxstore "github.com/kyverno/kyverno/pkg/globalcontext/store"
	celutils "github.com/kyverno/sdk/extensions/cel/utils"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/informers"
)

type staticEntry struct {
	value any
}

func (e *staticEntry) Get(projection string) (any, error) {
	if projection == "" {
		return e.value, nil
	}
	if m, ok := e.value.(map[string]any); ok {
		if v, found := m[projection]; found {
			return v, nil
		}
		return nil, fmt.Errorf("projection %q not found in global context entry", projection)
	}
	return nil, fmt.Errorf("projection %q requested on non-object value", projection)
}

func (e *staticEntry) Stop() {}

// CheckContextForCluster fails when the context file at contextPath sets postResources.
// Those mocks only work in offline evaluation, so a run against a cluster client (a Test
// w/ clusterResources, or apply --cluster) would ignore them. Callers that change
// anything before they build the provider (apply truncates its output file) run this
// first.
func CheckContextForCluster(f billy.Filesystem, contextPath string) error {
	if contextPath == "" {
		return nil
	}
	ctx, err := clicontext.Load(f, contextPath)
	if err != nil {
		return err
	}
	if len(ctx.ContextSpec.PostResources) > 0 {
		return fmt.Errorf("context file %s: postResources only work in offline evaluation, so they can't be used when the Test sets clusterResources or apply runs with --cluster; drop clusterResources from the Test, or run apply w/o --cluster", contextPath)
	}
	return nil
}

// CheckContextOffline fails when the context file at contextPath doesn't load or has an
// invalid postResources entry. NewContextProvider reports the same errors; this is for
// callers that have to know before they change anything.
func CheckContextOffline(f billy.Filesystem, contextPath string) error {
	if contextPath == "" {
		return nil
	}
	ctx, err := clicontext.Load(f, contextPath)
	if err != nil {
		return err
	}
	_, err = newPostResourceMocks(ctx.ContextSpec.PostResources)
	return err
}

func NewContextProvider(dclient dclient.Interface, restMapper meta.RESTMapper, f billy.Filesystem, contextPath string, registryAccess bool, isFake bool, globalContextEntries map[string]interface{}, httpMockIndex map[string]interface{}) (libs.Context, error) {
	if dclient != nil && !isFake {
		// The cluster-backed provider never reads the context file. postResources would be
		// silently ignored and resource.Post would hit the client instead, so refuse.
		if err := CheckContextForCluster(f, contextPath); err != nil {
			return nil, err
		}
		kubeClient := dclient.GetKubeClient()
		informerFactory := informers.NewSharedInformerFactory(kubeClient, 0)

		// TODO: informer exit, we rely on the fact that this is gonna be used in the cli
		// so the context and the informer will just die at the end of the command execution.
		// but maybe we can do better ?
		stopCh := make(chan struct{})
		informerFactory.Start(stopCh)
		informerFactory.WaitForCacheSync(stopCh)

		lister := informerFactory.Core().V1().Secrets().Lister()
		gStore := gctxstore.New(0)
		for name, data := range globalContextEntries {
			_ = gStore.Set(name, &staticEntry{value: data})
		}
		return libs.NewContextProvider(
			dclient,
			lister,
			gStore,
			restMapper,
			true,
		)
	}

	fakeContextProvider := libs.NewFakeContextProvider()
	if contextPath != "" {
		ctx, err := clicontext.Load(f, contextPath)
		if err != nil {
			return nil, err
		}

		for _, resource := range ctx.ContextSpec.Resources {
			gvk := resource.GroupVersionKind()
			mapping, err := restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
			if err != nil {
				return nil, err
			}
			if err := fakeContextProvider.AddResource(mapping.Resource, &resource); err != nil {
				return nil, err
			}
		}
		for _, imgData := range ctx.ContextSpec.Images {
			// the same conversion the image data loader applies, so that the keys handed to
			// image.GetMetadata (including platforms[].reference and platform.architecture)
			// match the ones of a loaded image
			asMap, err := celutils.GetValue(imgData)
			if err != nil {
				return nil, err
			}
			fakeContextProvider.AddImageData(imgData.Image, asMap)
		}
		mocks, err := newPostResourceMocks(ctx.ContextSpec.PostResources)
		if err != nil {
			return nil, err
		}
		for _, mock := range mocks {
			fakeContextProvider.AddPostResourceMock(mock)
		}
	}

	if len(globalContextEntries) > 0 {
		for name, data := range globalContextEntries {
			fakeContextProvider.AddGlobalReference(name, data)
		}
	}

	if len(httpMockIndex) > 0 {
		fakeContextProvider.SetHTTPMocks(httpMockIndex)
	}

	libs.LibraryContext = fakeContextProvider
	return fakeContextProvider, nil
}
