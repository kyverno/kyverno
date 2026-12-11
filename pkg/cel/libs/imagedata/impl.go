package imagedata

import (
	"context"
	"net/http"

	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/kyverno/pkg/registryconfig"
	"github.com/kyverno/sdk/extensions/cel/utils"
)

type impl struct {
	types.Adapter
	keychains []authn.Keychain
	nameOpts  []name.Option
	transport http.RoundTripper
}

func (c *impl) get_imagedata_string(args ...ref.Val) ref.Val {
	if len(args) != 2 {
		return types.NewErr("expected 2 arguments, got %d", len(args))
	}
	if self, err := utils.ConvertToNative[Context](args[0]); err != nil {
		return types.WrapErr(err)
	} else if image, err := utils.ConvertToNative[string](args[1]); err != nil {
		return types.WrapErr(err)
	} else {
		// the implementation of the context uses a cache which poses a problem. if policy-A
		// made an image fetch it would be cached. and policy-B whose credentials would've made
		// it fail the registry fetch becomes capable of reading this image. to mitigate against
		// this, we leave remote opts empty in case the policy didn't specify its own credentials.
		// i.e: any policy apart from ivpol with spec.credentials (any other policy type cannot
		// specify their own credentials). which will make the cache fallback on the global options.
		var opts []remote.Option
		if c.keychains != nil {
			if opts, _, err = registryconfig.RemoteOptions(context.Background(), image, c.nameOpts, c.transport, c.keychains...); err != nil {
				return types.NewErr("failed to parse image reference: %v", err)
			}
		}
		globalRef, err := self.GetImageData(image, opts)
		if err != nil {
			return types.NewErr("failed to get image data: %v", err)
		}
		return c.NativeToValue(globalRef)
	}
}
