package resource

import (
	"errors"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/kyverno/pkg/sdk/extensions/cel/compiler"
	"github.com/stretchr/testify/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
)

func Test_impl_get_resource_string_string_string_string(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)

	ctx := Context{
		&ContextMock{
			GetResourceFunc: func(apiVersion, resource, namespace, name string) (*unstructured.Unstructured, error) {
				if apiVersion != "apps/v1" && resource != "deployments" {
					return nil, apierrors.NewNotFound(schema.GroupResource{
						Resource: resource,
					}, name)
				}
				return &unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": "apps/v1",
						"kind":       "Deployment",
						"metadata": map[string]any{
							"name":      name,
							"namespace": namespace,
						},
					},
				}, nil
			},
		},
	}

	tests := []struct {
		name string
		expr string
		want ref.Val
	}{
		{
			name: "basic_test",
			expr: `resource.get("apps/v1", "deployments", "default", "nginx")`,
			want: types.DefaultTypeAdapter.NativeToValue(map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata": map[string]any{
					"name":      "nginx",
					"namespace": "default",
				},
			}),
		},
		{
			name: "not_found_doesnt_error",
			expr: `resource.get("something/v1", "animals", "default", "nginx")`,
			want: types.NullValue,
		},
	}
	env, err := base.Extend(
		Lib(&ctx, "", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)

	for _, tt := range tests {
		ast, issues := env.Compile(tt.expr)
		assert.Nil(t, issues)
		assert.NotNil(t, ast)
		prog, err := env.Program(ast)
		assert.NoError(t, err)
		assert.NotNil(t, prog)

		out, _, err := prog.Eval(map[string]any{})
		assert.NoError(t, err)
		assert.Equal(t, out.Value(), tt.want.Value())
	}
}

func Test_impl_get_resource_string_string_string_string_error(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)
	env, err := base.Extend(
		Lib(nil, "default", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	tests := []struct {
		name string
		args []ref.Val
		want ref.Val
	}{{
		name: "not enough args",
		args: nil,
		want: types.NewErr("expected 5 arguments, got %d", 0),
	}, {
		name: "bad arg 1",
		args: []ref.Val{types.String("foo"), types.String("v1"), types.String("pods"), types.String("ns"), types.String("name")},
		want: types.NewErr("invalid arg 0: unsupported native conversion from string to 'resource.Context'"),
	}, {
		name: "bad arg 2",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.Bool(false), types.String("pods"), types.String("ns"), types.String("name")},
		want: types.NewErr("invalid arg 1: type conversion error from bool to 'string'"),
	}, {
		name: "bad arg 3",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.String("v1"), types.Bool(false), types.String("ns"), types.String("name")},
		want: types.NewErr("invalid arg 2: type conversion error from bool to 'string'"),
	}, {
		name: "bad arg 4",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.String("v1"), types.String("pods"), types.Bool(false), types.String("name")},
		want: types.NewErr("invalid arg 3: type conversion error from bool to 'string'"),
	}, {
		name: "bad arg 5",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.String("v1"), types.String("pods"), types.String("ns"), types.Bool(false)},
		want: types.NewErr("invalid arg 4: type conversion error from bool to 'string'"),
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &impl{}
			got := c.get_resource_string_string_string_string(tt.args...)
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_impl_list_resources_string_string_string(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)

	ctx := Context{
		&ContextMock{
			ListResourcesFunc: func(apiVersion, resource, namespace string, labels map[string]string) (*unstructured.UnstructuredList, error) {
				return &unstructured.UnstructuredList{
					Items: []unstructured.Unstructured{
						{
							Object: map[string]any{
								"apiVersion": "apps/v1",
								"kind":       "Deployment",
								"metadata": map[string]any{
									"name":      "nginx",
									"namespace": namespace,
								},
							},
						},
					},
				}, nil
			},
		},
	}

	env, err := base.Extend(
		Lib(&ctx, "", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	ast, issues := env.Compile(`resource.list("apps/v1", "deployments", "default")`)
	assert.Nil(t, issues)
	assert.NotNil(t, ast)
	prog, err := env.Program(ast)
	assert.NoError(t, err)
	assert.NotNil(t, prog)

	out, _, err := prog.Eval(map[string]any{})
	assert.NoError(t, err)
	object := out.Value().(map[string]any)
	assert.Equal(t, object["items"].([]any)[0].(map[string]any)["apiVersion"].(string), "apps/v1")
	assert.Equal(t, object["items"].([]any)[0].(map[string]any)["kind"].(string), "Deployment")
}

func Test_impl_list_resources_string_string_string_map(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)

	ctx := Context{
		&ContextMock{
			ListResourcesFunc: func(apiVersion, resource, namespace string, labels map[string]string) (*unstructured.UnstructuredList, error) {
				return &unstructured.UnstructuredList{
					Items: []unstructured.Unstructured{
						{
							Object: map[string]any{
								"apiVersion": "apps/v1",
								"kind":       "Deployment",
								"metadata": map[string]any{
									"name":      "nginx",
									"namespace": namespace,
									"labels": map[string]any{
										"app": "nginx",
									},
								},
							},
						},
					},
				}, nil
			},
		},
	}

	env, err := base.Extend(
		Lib(&ctx, "", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	ast, issues := env.Compile(`resource.list("apps/v1", "deployments", "default", {"app": "nginx"})`)
	assert.Nil(t, issues)
	assert.NotNil(t, ast)
	prog, err := env.Program(ast)
	assert.NoError(t, err)
	assert.NotNil(t, prog)

	out, _, err := prog.Eval(map[string]any{})
	assert.NoError(t, err)
	object := out.Value().(map[string]any)
	assert.Equal(t, object["items"].([]any)[0].(map[string]any)["apiVersion"].(string), "apps/v1")
	assert.Equal(t, object["items"].([]any)[0].(map[string]any)["kind"].(string), "Deployment")
}

func Test_impl_list_resources_string_string_string_error(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)
	env, err := base.Extend(
		cel.Variable("resource", ContextType),
		Lib(nil, "default", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	tests := []struct {
		name string
		args []ref.Val
		want ref.Val
	}{{
		name: "not enough args",
		args: nil,
		want: types.NewErr("expected 4 arguments, got %d", 0),
	}, {
		name: "bad arg 1",
		args: []ref.Val{types.String("foo"), types.String("v1"), types.String("pods"), types.String("name")},
		want: types.NewErr("invalid arg 0: unsupported native conversion from string to 'resource.Context'"),
	}, {
		name: "bad arg 2",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.Bool(false), types.String("pods"), types.String("name")},
		want: types.NewErr("invalid arg 1: type conversion error from bool to 'string'"),
	}, {
		name: "bad arg 3",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.String("v1"), types.Bool(false), types.String("name")},
		want: types.NewErr("invalid arg 2: type conversion error from bool to 'string'"),
	}, {
		name: "bad arg 4",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.String("v1"), types.String("pods"), types.Bool(false)},
		want: types.NewErr("invalid arg 3: type conversion error from bool to 'string'"),
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &impl{}
			got := c.list_resources_string_string_string(tt.args...)
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_post_resource_string_string_string_map(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)

	ctx := Context{
		&ContextMock{
			PostResourceFunc: func(apiVersion, resource, namespace string, payload map[string]any) (*unstructured.Unstructured, error) {
				assert.Equal(t, payload["apiVersion"].(string), "apps/v1")
				assert.Equal(t, payload["kind"].(string), "Deployment")
				assert.Equal(t, payload["metadata"].(map[string]any)["name"], "name")
				assert.Equal(t, payload["metadata"].(map[string]any)["namespace"], "namespace")
				return &unstructured.Unstructured{
					Object: payload,
				}, nil
			},
		},
	}

	env, err := base.Extend(
		Lib(&ctx, "", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	ast, issues := env.Compile(`
resource.post(
	"apps/v1",
	"deployments",
	"default",
	{
		"apiVersion": dyn("apps/v1"),
		"kind":       dyn("Deployment"),
		"metadata": dyn({
			"name":      "name",
			"namespace": "namespace",
		}),
	}
)`)
	assert.Nil(t, issues)
	assert.NotNil(t, ast)
	prog, err := env.Program(ast)
	assert.NoError(t, err)
	assert.NotNil(t, prog)

	out, _, err := prog.Eval(map[string]any{})
	assert.NoError(t, err)
	object := out.Value().(map[string]any)
	assert.Equal(t, object["apiVersion"].(string), "apps/v1")
	assert.Equal(t, object["kind"].(string), "Deployment")
	assert.Equal(t, object["metadata"].(map[string]any)["name"], "name")
	assert.Equal(t, object["metadata"].(map[string]any)["namespace"], "namespace")
}

func Test_impl_post_resource_string_string_string_map_error(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)
	env, err := base.Extend(
		cel.Variable("resource", ContextType),
		Lib(nil, "default", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	tests := []struct {
		name string
		args []ref.Val
		want ref.Val
	}{{
		name: "not enough args",
		args: nil,
		want: types.NewErr("expected 5 arguments, got %d", 0),
	}, {
		name: "bad arg 1",
		args: []ref.Val{types.String("foo"), types.String("v1"), types.String("pods"), types.String("ns"), types.NewMapType(types.StringType, types.AnyType)},
		want: types.NewErr("invalid arg 0: unsupported native conversion from string to 'resource.Context'"),
	}, {
		name: "bad arg 2",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.Bool(false), types.String("pods"), types.String("ns"), types.NewMapType(types.StringType, types.AnyType)},
		want: types.NewErr("invalid arg 1: type conversion error from bool to 'string'"),
	}, {
		name: "bad arg 3",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.String("v1"), types.Bool(false), types.String("ns"), types.NewMapType(types.StringType, types.AnyType)},
		want: types.NewErr("invalid arg 2: type conversion error from bool to 'string'"),
	}, {
		name: "bad arg 4",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.String("v1"), types.String("pods"), types.Bool(false), types.NewMapType(types.StringType, types.AnyType)},
		want: types.NewErr("invalid arg 3: type conversion error from bool to 'string'"),
	}, {
		name: "bad arg 5",
		args: []ref.Val{env.CELTypeAdapter().NativeToValue(Context{}), types.String("v1"), types.String("pods"), types.String("ns"), types.Bool(false)},
		want: types.NewErr("invalid arg 4: type conversion error from bool to '*structpb.Struct'"),
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &impl{}
			got := c.post_resource_string_string_string_map(tt.args...)
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_impl_post_resource_string_string_map_error(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)
	env, err := base.Extend(
		cel.Variable("resource", ContextType),
		Lib(nil, "default", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	tests := []struct {
		name string
		args []ref.Val
		want ref.Val
	}{{
		name: "not enough args",
		args: nil,
		want: types.NewErr("expected 4 arguments, got %d", 0),
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &impl{}
			got := c.post_resource_string_string_map(tt.args...)
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_impl_list_resources_forbidden_error(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)

	ctx := Context{
		&ContextMock{
			ListResourcesFunc: func(apiVersion, resource, namespace string, labels map[string]string) (*unstructured.UnstructuredList, error) {
				return nil, apierrors.NewForbidden(
					schema.GroupResource{Group: "apps", Resource: "deployments"},
					"",
					errors.New("User cannot list resource"),
				)
			},
		},
	}

	env, err := base.Extend(
		Lib(&ctx, "", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	ast, issues := env.Compile(`resource.list("apps/v1", "deployments", "default")`)
	assert.Nil(t, issues)
	assert.NotNil(t, ast)
	prog, err := env.Program(ast)
	assert.NoError(t, err)
	assert.NotNil(t, prog)

	_, _, err = prog.Eval(map[string]any{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
}

func Test_impl_get_resource_forbidden_error(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)

	ctx := Context{
		&ContextMock{
			GetResourceFunc: func(apiVersion, resource, namespace, name string) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewForbidden(
					schema.GroupResource{Group: "apps", Resource: "deployments"},
					"nginx",
					errors.New("User cannot get resource"),
				)
			},
		},
	}

	env, err := base.Extend(
		Lib(&ctx, "", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	ast, issues := env.Compile(`resource.get("apps/v1", "deployments", "default", "nginx")`)
	assert.Nil(t, issues)
	assert.NotNil(t, ast)
	prog, err := env.Program(ast)
	assert.NoError(t, err)
	assert.NotNil(t, prog)

	_, _, err = prog.Eval(map[string]any{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
}

func Test_impl_post_resource_forbidden_error(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)

	ctx := Context{
		&ContextMock{
			PostResourceFunc: func(apiVersion, resource, namespace string, payload map[string]any) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewForbidden(
					schema.GroupResource{Group: "apps", Resource: "deployments"},
					"",
					errors.New("User cannot create resource"),
				)
			},
		},
	}

	env, err := base.Extend(
		Lib(&ctx, "", version.MajorMinor(1, 18)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, env)
	ast, issues := env.Compile(`
resource.post(
	"apps/v1",
	"deployments",
	"default",
	{
		"apiVersion": dyn("apps/v1"),
		"kind":       dyn("Deployment"),
		"metadata": dyn({
			"name":      "nginx",
			"namespace": "default",
		}),
	}
)`)
	assert.Nil(t, issues)
	assert.NotNil(t, ast)
	prog, err := env.Program(ast)
	assert.NoError(t, err)
	assert.NotNil(t, prog)

	_, _, err = prog.Eval(map[string]any{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
}

func Test_impl_convert_to_gvr_string_string(t *testing.T) {
	base, err := compiler.NewBaseEnv()
	assert.NoError(t, err)
	assert.NotNil(t, base)

	ctx := Context{
		&ContextMock{
			ToGVRFunc: func(apiVersion, kind string) (*schema.GroupVersionResource, error) {
				return &schema.GroupVersionResource{Version: "v1", Resource: "pods"}, nil
			},
			GetResourceFunc: func(apiVersion, resource, namespace, name string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": apiVersion,
						"kind":       "Pod",
						"metadata": map[string]any{
							"name":      name,
							"namespace": namespace,
						},
					},
				}, nil
			},
		},
	}

	tests := []struct {
		name      string
		namespace string
		expr      string
		want      ref.Val
	}{
		{
			name: "pascal",
			expr: `resource.ToGVR("v1", "Pod")`,
			want: types.DefaultTypeAdapter.NativeToValue(true),
		},
		{
			name: "camel",
			expr: `resource.toGVR("v1", "Pod")`,
			want: types.DefaultTypeAdapter.NativeToValue(true),
		},
		{
			name: "passed_to_get",
			expr: `resource.get(resource.ToGVR("v1", "Pod"), "default", "nginx").metadata.name`,
			want: types.String("nginx"),
		},
		{
			name:      "namespaced_passed_to_get",
			namespace: "default",
			expr:      `resource.get(resource.ToGVR("v1", "Pod"), "nginx").metadata.name`,
			want:      types.String("nginx"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := base.Extend(
				Lib(&ctx, tt.namespace, version.MajorMinor(1, 18)),
			)
			assert.NoError(t, err)
			expr := tt.expr
			if tt.want.Type() == types.BoolType {
				// the GVR is opaque to CEL, so check that it evaluates without error
				expr = expr + ` != null`
			}
			ast, issues := env.Compile(expr)
			assert.Nil(t, issues)
			prog, err := env.Program(ast)
			assert.NoError(t, err)
			out, _, err := prog.Eval(map[string]any{})
			assert.NoError(t, err)
			assert.Equal(t, tt.want, out)
		})
	}
}
