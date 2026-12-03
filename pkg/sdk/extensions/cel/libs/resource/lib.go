package resource

import (
	"fmt"
	"reflect"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/ext"
	"github.com/kyverno/kyverno/pkg/sdk/extensions/cel/libs/versions"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
)

const libraryName = "kyverno.resource"

type lib struct {
	resourceIface ContextInterface
	namespace     string
	version       *version.Version
}

func Latest() *version.Version {
	return versions.KyvernoLatest
}

func Lib(resourceCtx ContextInterface, namespace string, v *version.Version) cel.EnvOption {
	if v == nil {
		panic(libraryName + ": library version must not be nil")
	}
	// create the cel lib env option
	return cel.Lib(&lib{resourceIface: resourceCtx, namespace: namespace, version: v})
}

func (*lib) LibraryName() string {
	return libraryName
}

func (l *lib) CompileOptions() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Variable("resource", ContextType),
		// ToGVR returns a *schema.GroupVersionResource through NativeToValue. Since
		// cel-go v0.31.0 only registered native types convert, so it is registered
		// here alongside Context.
		ext.NativeTypes(reflect.TypeFor[Context](), reflect.TypeFor[schema.GroupVersionResource]()),
		l.extendEnv,
	}
}

func (l *lib) ProgramOptions() []cel.ProgramOption {
	return []cel.ProgramOption{
		cel.Globals(
			map[string]any{
				"resource": l.resourceIface,
			},
		),
	}
}

func (l *lib) extendEnv(env *cel.Env) (*cel.Env, error) {
	if l.namespace != "" {
		return l.namespacedEnv(env)
	}

	return l.clusterEnv(env)
}

func (l *lib) namespacedEnv(env *cel.Env) (*cel.Env, error) {
	impl := namespacedImpl{
		namespace: l.namespace,
		Adapter:   env.CELTypeAdapter(),
	}
	buildlistOverloads := func(suffix string) []cel.FunctionOpt {
		return []cel.FunctionOpt{
			cel.MemberOverload(
				fmt.Sprintf("resource_list_string_string_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.list_resources_string_string),
			),
			cel.MemberOverload(
				fmt.Sprintf("resource_list_string_string_map_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType, types.NewMapType(types.StringType, types.StringType)},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.list_resources_string_string_map),
			),
			cel.MemberOverload(
				fmt.Sprintf("list_resources_gvr_%s", suffix),
				[]*cel.Type{ContextType, GVRType},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.list_resources_gvr),
			),
			cel.MemberOverload(
				fmt.Sprintf("list_resources_gvr_map_%s", suffix),
				[]*cel.Type{ContextType, GVRType, types.NewMapType(types.StringType, types.StringType)},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.list_resources_gvr_map),
			),
		}
	}
	buildGetOverloads := func(suffix string) []cel.FunctionOpt {
		return []cel.FunctionOpt{
			cel.MemberOverload(
				fmt.Sprintf("resource_get_string_string_string_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType, types.StringType},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.get_resource_string_string_string),
			),
			cel.MemberOverload(
				fmt.Sprintf("resource_get_gvr_string_%s", suffix),
				[]*cel.Type{ContextType, GVRType, types.StringType},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.get_resources_gvr_string),
			),
		}
	}
	buildPostOverloads := func(suffix string) []cel.FunctionOpt {
		return []cel.FunctionOpt{
			cel.MemberOverload(
				fmt.Sprintf("resource_post_string_string_map_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType, types.NewMapType(types.StringType, types.AnyType)},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.post_resource_string_string_map),
			),
		}
	}
	buildToGVROverloads := func(suffix string) []cel.FunctionOpt {
		return []cel.FunctionOpt{
			cel.MemberOverload(
				fmt.Sprintf("convert_to_gvr_string_string_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType},
				GVRType,
				cel.FunctionBinding(impl.convert_to_gvr_string_string),
			),
		}
	}
	// build our function overloads
	libraryDecls := map[string][]cel.FunctionOpt{
		"List":  buildlistOverloads("pascal"),
		"Get":   buildGetOverloads("pascal"),
		"Post":  buildPostOverloads("pascal"),
		"ToGVR": buildToGVROverloads("pascal"),
	}
	if l.version.AtLeast(version.MajorMinor(1, 18)) {
		libraryDecls["list"] = buildlistOverloads("camel")
		libraryDecls["get"] = buildGetOverloads("camel")
		libraryDecls["post"] = buildPostOverloads("camel")
		libraryDecls["toGVR"] = buildToGVROverloads("camel")
	}
	// create env options corresponding to our function overloads
	options := make([]cel.EnvOption, 0, len(libraryDecls))
	for name, overloads := range libraryDecls {
		options = append(options, cel.Function(name, overloads...))
	}
	// extend environment with our function overloads
	return env.Extend(options...)
}

func (l *lib) clusterEnv(env *cel.Env) (*cel.Env, error) {
	impl := impl{
		Adapter: env.CELTypeAdapter(),
	}
	buildListOverloads := func(suffix string) []cel.FunctionOpt {
		return []cel.FunctionOpt{
			cel.MemberOverload(
				fmt.Sprintf("resource_list_string_string_string_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType, types.StringType},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.list_resources_string_string_string),
			),
			cel.MemberOverload(
				fmt.Sprintf("resource_list_string_string_string_map_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType, types.StringType, types.NewMapType(types.StringType, types.StringType)},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.list_resources_string_string_string_map),
			),
			cel.MemberOverload(
				fmt.Sprintf("list_resources_gvr_string_%s", suffix),
				[]*cel.Type{ContextType, GVRType, types.StringType},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.list_resources_gvr_string),
			),
			cel.MemberOverload(
				fmt.Sprintf("list_resources_gvr_string_map_%s", suffix),
				[]*cel.Type{ContextType, GVRType, types.StringType, types.NewMapType(types.StringType, types.StringType)},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.list_resources_gvr_string_map),
			),
		}
	}
	buildGetOverloads := func(suffix string) []cel.FunctionOpt {
		return []cel.FunctionOpt{
			cel.MemberOverload(
				fmt.Sprintf("resource_get_string_string_string_string_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType, types.StringType, types.StringType},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.get_resource_string_string_string_string),
			),
			cel.MemberOverload(
				fmt.Sprintf("resource_get_gvr_string_string_%s", suffix),
				[]*cel.Type{ContextType, GVRType, types.StringType, types.StringType},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.get_resources_gvr_string_string),
			),
		}
	}
	buildPostOverloads := func(suffix string) []cel.FunctionOpt {
		return []cel.FunctionOpt{
			cel.MemberOverload(
				fmt.Sprintf("resource_post_string_string_string_map_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType, types.StringType, types.NewMapType(types.StringType, types.AnyType)},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.post_resource_string_string_string_map),
			),
			cel.MemberOverload(
				fmt.Sprintf("resource_post_string_string_map_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType, types.NewMapType(types.StringType, types.AnyType)},
				types.NewMapType(types.StringType, types.AnyType),
				cel.FunctionBinding(impl.post_resource_string_string_map),
			),
		}
	}
	buildToGVROverloads := func(suffix string) []cel.FunctionOpt {
		return []cel.FunctionOpt{
			cel.MemberOverload(
				fmt.Sprintf("convert_to_gvr_string_string_%s", suffix),
				[]*cel.Type{ContextType, types.StringType, types.StringType},
				GVRType,
				cel.FunctionBinding(impl.convert_to_gvr_string_string),
			),
		}
	}
	// build our function overloads
	libraryDecls := map[string][]cel.FunctionOpt{
		"List":  buildListOverloads("pascal"),
		"Get":   buildGetOverloads("pascal"),
		"Post":  buildPostOverloads("pascal"),
		"ToGVR": buildToGVROverloads("pascal"),
	}
	if l.version.AtLeast(version.MajorMinor(1, 18)) {
		libraryDecls["list"] = buildListOverloads("camel")
		libraryDecls["get"] = buildGetOverloads("camel")
		libraryDecls["post"] = buildPostOverloads("camel")
		libraryDecls["toGVR"] = buildToGVROverloads("camel")
	}
	// create env options corresponding to our function overloads
	options := make([]cel.EnvOption, 0, len(libraryDecls))
	for name, overloads := range libraryDecls {
		options = append(options, cel.Function(name, overloads...))
	}
	// extend environment with our function overloads
	return env.Extend(options...)
}
