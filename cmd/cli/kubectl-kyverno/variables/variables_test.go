package variables

import (
	"reflect"
	"testing"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/store"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/values"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestVariables_Subresources(t *testing.T) {
	tests := []struct {
		name      string
		values    *v1alpha1.ValuesSpec
		variables map[string]string
		want      []v1alpha1.Subresource
	}{{
		name:      "nil values",
		values:    nil,
		variables: nil,
		want:      nil,
	}, {
		name: "nil subresources",
		values: &v1alpha1.ValuesSpec{
			Subresources: nil,
		},
		variables: nil,
		want:      nil,
	}, {
		name: "empty subresources",
		values: &v1alpha1.ValuesSpec{
			Subresources: []v1alpha1.Subresource{},
		},
		variables: nil,
		want:      nil,
	}, {
		name: "subresources",
		values: &v1alpha1.ValuesSpec{
			Subresources: []v1alpha1.Subresource{{}},
		},
		variables: nil,
		want:      []v1alpha1.Subresource{{}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := Variables{
				values:    tt.values,
				variables: tt.variables,
			}
			if got := v.Subresources(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Variables.Subresources() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVariables_NamespaceSelectors(t *testing.T) {
	vals, err := values.Load(nil, "../_testdata/values/limit-configmap-for-sa.yaml")
	assert.NoError(t, err)
	tests := []struct {
		name      string
		values    *v1alpha1.ValuesSpec
		variables map[string]string
		want      map[string]Labels
	}{{
		name:      "nil",
		values:    nil,
		variables: nil,
		want:      nil,
	}, {
		name:      "empty",
		values:    &v1alpha1.ValuesSpec{},
		variables: nil,
		want:      nil,
	}, {
		name:      "values",
		values:    &vals.ValuesSpec,
		variables: nil,
		want: map[string]map[string]string{
			"test1": {
				"foo.com/managed-state": "managed",
			},
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := Variables{
				values:    tt.values,
				variables: tt.variables,
			}
			if got := v.NamespaceSelectors(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Variables.NamespaceSelectors() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVariables_SetInStore(t *testing.T) {
	vals, err := values.Load(nil, "../_testdata/values/limit-configmap-for-sa.yaml")
	assert.NoError(t, err)
	vals.ValuesSpec.Policies = append(vals.ValuesSpec.Policies, v1alpha1.Policy{
		Name: "limit-configmap-for-sa",
		Rules: []v1alpha1.Rule{{
			Name: "rule",
			Values: map[string]interface{}{
				"foo": "bar",
			},
			ForeachValues: map[string][]interface{}{
				"baz": nil,
			},
		}},
	})
	tests := []struct {
		name      string
		values    *v1alpha1.ValuesSpec
		variables map[string]string
	}{{
		name:      "nil",
		values:    nil,
		variables: nil,
	}, {
		name:      "empty",
		values:    &v1alpha1.ValuesSpec{},
		variables: nil,
	}, {
		name:      "values",
		values:    &vals.ValuesSpec,
		variables: nil,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s store.Store
			v := Variables{
				values:    tt.values,
				variables: tt.variables,
			}
			v.SetInStore(&s)
		})
	}
}

func TestVariables_ComputeVariables(t *testing.T) {
	loadValues := func(path string) *v1alpha1.ValuesSpec {
		t.Helper()
		vals, err := values.Load(nil, path)
		assert.NoError(t, err)
		return &vals.ValuesSpec
	}
	type fields struct {
		values    *v1alpha1.ValuesSpec
		variables map[string]string
	}
	type args struct {
		policy    string
		resource  string
		kind      string
		kindMap   sets.Set[string]
		variables []string
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    map[string]interface{}
		wantErr bool
	}{
		{
			name: "nil",
			args: args{
				"limit-configmap-for-sa",
				"any-configmap-name-good",
				"ConfigMap",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request.operation": "CREATE",
			},
			wantErr: false,
		},
		{
			name: "values",
			fields: fields{
				loadValues("../_testdata/values/limit-configmap-for-sa.yaml"),
				nil,
			},
			args: args{
				"limit-configmap-for-sa",
				"any-configmap-name-good",
				"ConfigMap",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request.operation": "UPDATE",
			},
			wantErr: false,
		}, {
			name: "values",
			fields: fields{
				loadValues("../_testdata/values/limit-configmap-for-sa.yaml"),
				nil,
			},
			args: args{
				"test",
				"any-configmap-name-good",
				"ConfigMap",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request.operation": "CREATE",
			},
			wantErr: false,
		}, {
			name: "values",
			fields: fields{
				loadValues("../_testdata/values/global-values.yaml"),
				nil,
			},
			args: args{
				"test",
				"any-configmap-name-good",
				"ConfigMap",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"baz":               "jee",
				"foo":               "bar",
				"request.operation": "CREATE",
			},
			wantErr: false,
		}, {
			name: "values and variables",
			fields: fields{
				loadValues("../_testdata/values/global-values.yaml"),
				map[string]string{
					"request.operation": "DELETE",
				},
			},
			args: args{
				"test",
				"any-configmap-name-good",
				"ConfigMap",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"baz":               "jee",
				"foo":               "bar",
				"request.operation": "DELETE",
			},
			wantErr: false,
		},
		{
			name: "resource value overrides nested globalValues operation",
			fields: fields{
				&v1alpha1.ValuesSpec{
					GlobalValues: map[string]interface{}{
						"request": map[string]interface{}{
							"operation": "UPDATE",
						},
					},
					Policies: []v1alpha1.Policy{{
						Name: "test-policy",
						Resources: []v1alpha1.Resource{{
							Name: "test-pod",
							Values: map[string]interface{}{
								"request.operation": "DELETE",
							},
						}},
					}},
				},
				nil,
			},
			args: args{
				"test-policy",
				"test-pod",
				"Pod",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request": map[string]interface{}{
					"operation": "DELETE",
				},
			},
			wantErr: false,
		},
		{
			name: "set variable overrides nested globalValues operation",
			fields: fields{
				&v1alpha1.ValuesSpec{
					GlobalValues: map[string]interface{}{
						"request": map[string]interface{}{
							"operation": "UPDATE",
						},
					},
				},
				map[string]string{
					"request.operation": "DELETE",
				},
			},
			args: args{
				"test-policy",
				"test-pod",
				"Pod",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request": map[string]interface{}{
					"operation": "DELETE",
				},
			},
			wantErr: false,
		},
		{
			name: "nested resource value overrides flat globalValues operation",
			fields: fields{
				&v1alpha1.ValuesSpec{
					GlobalValues: map[string]interface{}{
						"request.operation": "UPDATE",
					},
					Policies: []v1alpha1.Policy{{
						Name: "test-policy",
						Resources: []v1alpha1.Resource{{
							Name: "test-pod",
							Values: map[string]interface{}{
								"request": map[string]interface{}{
									"operation": "DELETE",
								},
							},
						}},
					}},
				},
				nil,
			},
			args: args{
				"test-policy",
				"test-pod",
				"Pod",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request": map[string]interface{}{
					"operation": "DELETE",
				},
			},
			wantErr: false,
		},
		{
			name: "conflicting flat and nested keys in resource values resolve deterministically",
			fields: fields{
				&v1alpha1.ValuesSpec{
					Policies: []v1alpha1.Policy{{
						Name: "test-policy",
						Resources: []v1alpha1.Resource{{
							Name: "test-pod",
							Values: map[string]interface{}{
								"request": map[string]interface{}{
									"operation": "DELETE",
								},
								"request.operation": "UPDATE",
							},
						}},
					}},
				},
				nil,
			},
			args: args{
				"test-policy",
				"test-pod",
				"Pod",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request": map[string]interface{}{
					"operation": "DELETE",
				},
			},
			wantErr: false,
		},
		{
			name: "unrelated dotted keys remain flat",
			fields: fields{
				&v1alpha1.ValuesSpec{
					GlobalValues: map[string]interface{}{
						"a.b": "global-val",
						"request": map[string]interface{}{
							"operation": "UPDATE",
						},
					},
					Policies: []v1alpha1.Policy{{
						Name: "test-policy",
						Resources: []v1alpha1.Resource{{
							Name: "test-pod",
							Values: map[string]interface{}{
								"c.d":               "resource-val",
								"request.operation": "DELETE",
							},
						}},
					}},
				},
				nil,
			},
			args: args{
				"test-policy",
				"test-pod",
				"Pod",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"a.b": "global-val",
				"c.d": "resource-val",
				"request": map[string]interface{}{
					"operation": "DELETE",
				},
			},
			wantErr: false,
		},
		{
			name: "nested nil operation falls back to CREATE without duplicate flat key",
			fields: fields{
				&v1alpha1.ValuesSpec{
					GlobalValues: map[string]interface{}{
						"request": map[string]interface{}{
							"operation": nil,
							"namespace": "default",
						},
					},
				},
				nil,
			},
			args: args{
				"test-policy",
				"test-pod",
				"Pod",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request": map[string]interface{}{
					"operation": "CREATE",
					"namespace": "default",
				},
			},
			wantErr: false,
		},
		{
			name: "nested non-string operation falls back to CREATE without duplicate flat key",
			fields: fields{
				&v1alpha1.ValuesSpec{
					GlobalValues: map[string]interface{}{
						"request": map[string]interface{}{
							"operation": 123,
						},
					},
				},
				nil,
			},
			args: args{
				"test-policy",
				"test-pod",
				"Pod",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request": map[string]interface{}{
					"operation": "CREATE",
				},
			},
			wantErr: false,
		},
		{
			name: "nested nil operation falls back to flat operation",
			fields: fields{
				&v1alpha1.ValuesSpec{
					GlobalValues: map[string]interface{}{
						"request": map[string]interface{}{
							"operation": nil,
						},
						"request.operation": "UPDATE",
					},
				},
				nil,
			},
			args: args{
				"test-policy",
				"test-pod",
				"Pod",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request": map[string]interface{}{
					"operation": "UPDATE",
				},
			},
			wantErr: false,
		},
		{
			name: "flat globalValues operation normalized into nested resource request map",
			fields: fields{
				&v1alpha1.ValuesSpec{
					GlobalValues: map[string]interface{}{
						"request.operation": "UPDATE",
					},
					Policies: []v1alpha1.Policy{{
						Name: "test-policy",
						Resources: []v1alpha1.Resource{{
							Name: "test-pod",
							Values: map[string]interface{}{
								"request": map[string]interface{}{
									"userInfo": map[string]interface{}{
										"username": "alice",
									},
								},
							},
						}},
					}},
				},
				nil,
			},
			args: args{
				"test-policy",
				"test-pod",
				"Pod",
				nil,
				nil,
			},
			want: map[string]interface{}{
				"request": map[string]interface{}{
					"operation": "UPDATE",
					"userInfo": map[string]interface{}{
						"username": "alice",
					},
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s store.Store
			v := Variables{
				values:    tt.fields.values,
				variables: tt.fields.variables,
			}
			got, err := v.ComputeVariables(&s, tt.args.policy, tt.args.resource, tt.args.kind, tt.args.kindMap, tt.args.variables...)
			if (err != nil) != tt.wantErr {
				t.Errorf("Variables.ComputeVariables() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Variables.ComputeVariables() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVariables_GlobalOperation(t *testing.T) {
	tests := []struct {
		name   string
		values *v1alpha1.ValuesSpec
		want   string
	}{
		{
			name:   "nil values",
			values: nil,
			want:   "",
		},
		{
			name: "nested request operation",
			values: &v1alpha1.ValuesSpec{
				GlobalValues: map[string]interface{}{
					"request": map[string]interface{}{
						"operation": "UPDATE",
					},
				},
			},
			want: "UPDATE",
		},
		{
			name: "flat request.operation fallback",
			values: &v1alpha1.ValuesSpec{
				GlobalValues: map[string]interface{}{
					"request.operation": "DELETE",
				},
			},
			want: "DELETE",
		},
		{
			name: "nested takes precedence over flat",
			values: &v1alpha1.ValuesSpec{
				GlobalValues: map[string]interface{}{
					"request": map[string]interface{}{
						"operation": "UPDATE",
					},
					"request.operation": "DELETE",
				},
			},
			want: "UPDATE",
		},
		{
			name: "nested nil falls back to flat",
			values: &v1alpha1.ValuesSpec{
				GlobalValues: map[string]interface{}{
					"request": map[string]interface{}{
						"operation": nil,
					},
					"request.operation": "DELETE",
				},
			},
			want: "DELETE",
		},
		{
			name: "nested non-string returns empty string when flat unset",
			values: &v1alpha1.ValuesSpec{
				GlobalValues: map[string]interface{}{
					"request": map[string]interface{}{
						"operation": 123,
					},
				},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := Variables{
				values: tt.values,
			}
			if got := v.GlobalOperation(); got != tt.want {
				t.Errorf("Variables.GlobalOperation() = %q, want %q", got, tt.want)
			}
		})
	}
}
