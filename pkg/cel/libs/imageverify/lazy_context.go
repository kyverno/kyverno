package imageverify

import (
	"context"
	"sync"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/sdk/extensions/imagedataloader"
)

type lazyImageContext struct {
	once   sync.Once
	newCtx func() (imagedataloader.ImageContext, error)
	ctx    imagedataloader.ImageContext
	err    error
}

// NewLazyImageContext returns an ImageContext that calls newCtx the first time it
// is used, so evaluations that never fetch an image don't create one.
func NewLazyImageContext(newCtx func() (imagedataloader.ImageContext, error)) imagedataloader.ImageContext {
	return &lazyImageContext{newCtx: newCtx}
}

func (l *lazyImageContext) get() (imagedataloader.ImageContext, error) {
	l.once.Do(func() {
		l.ctx, l.err = l.newCtx()
	})
	return l.ctx, l.err
}

func (l *lazyImageContext) AddImages(ctx context.Context, images []string, authOpts []remote.Option, nameOpts []name.Option) error {
	c, err := l.get()
	if err != nil {
		return err
	}
	return c.AddImages(ctx, images, authOpts, nameOpts)
}

func (l *lazyImageContext) Get(ctx context.Context, image string, authOpts []remote.Option, nameOpts []name.Option) (*imagedataloader.ImageData, error) {
	c, err := l.get()
	if err != nil {
		return nil, err
	}
	return c.Get(ctx, image, authOpts, nameOpts)
}
