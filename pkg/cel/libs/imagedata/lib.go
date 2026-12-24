package imagedata

import (
	"fmt"
	"net/http"
	"reflect"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/ext"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/kyverno/sdk/extensions/cel/libs/versions"
	"k8s.io/apimachinery/pkg/util/version"
)

const libraryName = "kyverno.imagedata"

type lib struct {
	imagedataIface ContextInterface
	version        *version.Version
	keychains      []authn.Keychain
	nameOpts       []name.Option
	transport      http.RoundTripper
}

// Lib initializes the imagedata library. imagedataCtx is whatever implements the methods for
// interacting with an external image registry. keychains and nameOpts are the credentials and
// reference parsing options already chosen by the caller, and transport is the inner transport
// the multi-auth transport is built on for every fetch.
func Lib(imagedataCtx ContextInterface, v *version.Version, keychains []authn.Keychain, nameOpts []name.Option, transport http.RoundTripper) cel.EnvOption {
	if v == nil {
		panic(libraryName + ": library version must not be nil")
	}
	// create the cel lib env option
	return cel.Lib(&lib{imagedataIface: imagedataCtx, version: v, keychains: keychains, nameOpts: nameOpts, transport: transport})
}

func Latest() *version.Version {
	return versions.KyvernoLatest
}

func (*lib) LibraryName() string {
	return libraryName
}

func (c *lib) CompileOptions() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Variable("image", ContextType),
		ext.NativeTypes(reflect.TypeFor[Context]()),
		c.extendEnv,
	}
}

func (l *lib) ProgramOptions() []cel.ProgramOption {
	return []cel.ProgramOption{
		cel.Globals(
			map[string]any{
				"image": l.imagedataIface,
			},
		),
	}
}

func (c *lib) extendEnv(env *cel.Env) (*cel.Env, error) {
	impl := impl{
		Adapter:   env.CELTypeAdapter(),
		keychains: c.keychains,
		nameOpts:  c.nameOpts,
		transport: c.transport,
	}
	buildGetMetadataOverloads := func(suffix string) []cel.FunctionOpt {
		return []cel.FunctionOpt{
			cel.MemberOverload(
				fmt.Sprintf("imagedata_get_string_%s", suffix),
				[]*cel.Type{ContextType, types.StringType},
				types.DynType,
				cel.FunctionBinding(impl.get_imagedata_string),
			),
		}
	}
	// build our function overloads.
	//
	// GetMetadata returns the image descriptor as a map: the reference fields (image,
	// resolvedImage, registry, repository, tag, digest) and, for a single-platform image,
	// manifest and config. An index exposes its entries under platforms (reference, digest,
	// mediaType, size, platform.os/architecture/variant). A multi-entry index has no top-level
	// config or manifest; an index with one image entry may expose both and platforms.
	// If an index has more than 128 total entries or 32 platform entries, platforms is omitted
	// and platformsOmitted explains why. Policies requiring all entries must reject that case,
	// rather than treating missing platforms as a single-platform image. For example, with
	// variables.image set to image.GetMetadata(ref), a validation expression can use:
	//
	// !has(variables.image.platformsOmitted) &&
	//   (has(variables.image.platforms)
	//     ? variables.image.platforms.all(p, image.GetMetadata(p.reference).config.os == "linux")
	//     : variables.image.config.os == "linux")
	libraryDecls := map[string][]cel.FunctionOpt{
		"GetMetadata": buildGetMetadataOverloads("pascal"),
	}
	if c.version.AtLeast(version.MajorMinor(1, 18)) {
		libraryDecls["getMetadata"] = buildGetMetadataOverloads("camel")
	}
	// create env options corresponding to our function overloads
	options := make([]cel.EnvOption, 0, len(libraryDecls))
	for name, overloads := range libraryDecls {
		options = append(options, cel.Function(name, overloads...))
	}
	// extend environment with our function overloads
	return env.Extend(options...)
}
