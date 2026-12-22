package globalcontext

import (
	"context"
	"fmt"
	"strings"
	"testing"

	kyvernov2beta1 "github.com/kyverno/kyverno/api/kyverno/v2beta1"
	"github.com/kyverno/kyverno/pkg/logging"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	"gotest.tools/v3/assert"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func Test_Validate(t *testing.T) {
	type args struct {
		resource []byte
	}
	tc := []struct {
		name    string
		args    args
		want    int
		wantErr bool
	}{
		{
			name: "GlobalContextEntry with both KubernetesResource and APICall present",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"ingress"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"-----BEGIN CERTIFICATE-----\n-----REDACTED-----\n-----END CERTIFICATE-----"},"refreshInterval":"10ns"},"kubernetesResource":{"group":"apis/networking.k8s.io","version":"v1","resource":"ingresses","namespace":"apps"}}}`),
			},
			want:    0,
			wantErr: true,
		},
		{
			name: "GlobalContextEntry with neither KubernetesResource nor APICall present",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"ingress"},"spec":{}}`),
			},
			want:    0,
			wantErr: true,
		},
		{
			name: "GlobalContextEntry with only KubernetesResource present",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"gce-kubernetesresource"},"spec":{"kubernetesResource":{"group":"apis/networking.k8s.io","version":"v1","resource":"ingresses","namespace":"apps"}}}`),
			},
			want:    0,
			wantErr: false,
		},
		{
			name: "GlobalContextEntry with a core KubernetesResource present",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"gce-kubernetesresource"},"spec":{"kubernetesResource":{"version":"v1","resource":"namespaces"}}}`),
			},
			want:    0,
			wantErr: false,
		},
		{
			name: "GlobalContextEntry with only APICall present",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"gce-apicall"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"-----BEGIN CERTIFICATE-----\n-----REDACTED-----\n-----END CERTIFICATE-----"},"refreshInterval":"10ns"}}}`),
			},
			want:    0,
			wantErr: false,
		},
		{
			name: "GlobalContextEntry with an expression-only projection passes, apiVersion v2alpha1",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"gce-expression"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"-----BEGIN CERTIFICATE-----\n-----REDACTED-----\n-----END CERTIFICATE-----"},"refreshInterval":"10ns"},"projections":[{"name":"count","expression":"object.items.size()"}]}}`),
			},
			want:    0,
			wantErr: false,
		},
		{
			name: "GlobalContextEntry with an expression-only projection passes, apiVersion v2beta1",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2beta1","kind":"GlobalContextEntry","metadata":{"name":"gce-expression"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"-----BEGIN CERTIFICATE-----\n-----REDACTED-----\n-----END CERTIFICATE-----"},"refreshInterval":"10ns"},"projections":[{"name":"count","expression":"object.items.size()"}]}}`),
			},
			want:    0,
			wantErr: false,
		},
		{
			name: "GlobalContextEntry with an expression-only projection passes, apiVersion v2",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2","kind":"GlobalContextEntry","metadata":{"name":"gce-expression"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"-----BEGIN CERTIFICATE-----\n-----REDACTED-----\n-----END CERTIFICATE-----"},"refreshInterval":"10ns"},"projections":[{"name":"count","expression":"object.items.size()"}]}}`),
			},
			want:    0,
			wantErr: false,
		},
		{
			name: "GlobalContextEntry with a bad CEL expression fails compilation, apiVersion v2alpha1 (deny version)",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"gce-bad-expression"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"-----BEGIN CERTIFICATE-----\n-----REDACTED-----\n-----END CERTIFICATE-----"},"refreshInterval":"10ns"},"projections":[{"name":"count","expression":"object.items.sizee()"}]}}`),
			},
			want:    0,
			wantErr: true,
		},
		{
			name: "GlobalContextEntry with an http library call fails compilation (library scope excludes http)",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"gce-http-scope"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"-----BEGIN CERTIFICATE-----\n-----REDACTED-----\n-----END CERTIFICATE-----"},"refreshInterval":"10ns"},"projections":[{"name":"count","expression":"http.Get('x')"}]}}`),
			},
			want:    0,
			wantErr: true,
		},
		{
			name: "GlobalContextEntry with a globalContext library call fails compilation (library scope excludes globalContext)",
			args: args{
				resource: []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"gce-globalcontext-scope"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"-----BEGIN CERTIFICATE-----\n-----REDACTED-----\n-----END CERTIFICATE-----"},"refreshInterval":"10ns"},"projections":[{"name":"count","expression":"globalContext.Get('x')"}]}}`),
			},
			want:    0,
			wantErr: true,
		},
	}
	for _, c := range tc {
		t.Run(c.name, func(t *testing.T) {
			gctx, err := admissionutils.UnmarshalGlobalContextEntry(c.args.resource)
			assert.NilError(t, err)
			warnings, err := Validate(context.Background(), logging.GlobalLogger(), gctx, versionOf(gctx))
			if c.wantErr {
				assert.Assert(t, err != nil)
			} else {
				assert.NilError(t, err)
			}
			assert.Assert(t, len(warnings) == c.want)
		})
	}
}

// Test_Validate_BadExpressionReportsFieldPath pins the aggregate error's field path for a
// CEL compile failure on a projection expression: spec.projections[0].expression, matching
// the index/child path the compile loop in validate.go builds.
func Test_Validate_BadExpressionReportsFieldPath(t *testing.T) {
	resource := []byte(`{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"gce-bad-expression"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"-----BEGIN CERTIFICATE-----\n-----REDACTED-----\n-----END CERTIFICATE-----"},"refreshInterval":"10ns"},"projections":[{"name":"count","expression":"object.items.sizee()"}]}}`)
	gctx, err := admissionutils.UnmarshalGlobalContextEntry(resource)
	assert.NilError(t, err)
	_, err = Validate(context.Background(), logging.GlobalLogger(), gctx, versionOf(gctx))
	assert.Assert(t, err != nil)
	assert.Assert(t, strings.Contains(err.Error(), "spec.projections[0].expression"), "error should name the projection's field path, got: %v", err)
}

func versionOf(gctx *kyvernov2beta1.GlobalContextEntry) string {
	return schema.FromAPIVersionAndKind(gctx.APIVersion, gctx.Kind).Version
}

const jmesPathEntry = `{"apiVersion":"kyverno.io/%s","kind":"GlobalContextEntry","metadata":{"name":"gce-jp"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"x"},"refreshInterval":"10m"},"projections":[{"name":"count","jmesPath":"items | length(@)"}]}}`

// jmesPath is accepted on v2beta1 and v2 with a per-version removal warning.
func Test_Validate_JMESPathWarnsPerVersion(t *testing.T) {
	for _, version := range []string{"v2beta1", "v2"} {
		t.Run(version, func(t *testing.T) {
			gctx, err := admissionutils.UnmarshalGlobalContextEntry([]byte(fmt.Sprintf(jmesPathEntry, version)))
			assert.NilError(t, err)
			warnings, err := Validate(context.Background(), logging.GlobalLogger(), gctx, version)
			assert.NilError(t, err)
			assert.Equal(t, len(warnings), 1)
			assert.Assert(t, strings.Contains(warnings[0], "spec.projections[0].jmesPath is deprecated"), warnings[0])
			assert.Assert(t, strings.Contains(warnings[0], "planned for removal in 1.22"), warnings[0])
		})
	}
}

// Validation failures deny v2alpha1 requests but are warnings on v2beta1 and v2.
func Test_Validate_ErrorsDenyOnlyV2alpha1(t *testing.T) {
	const resource = `{"apiVersion":"kyverno.io/%s","kind":"GlobalContextEntry","metadata":{"name":"gce"},"spec":{"projections":[{"name":"gce","expression":"object.items.sizee()"}]}}`
	for version, wantErr := range map[string]bool{"v2alpha1": true, "v2beta1": false, "v2": false} {
		t.Run(version, func(t *testing.T) {
			gctx, err := admissionutils.UnmarshalGlobalContextEntry([]byte(fmt.Sprintf(resource, version)))
			assert.NilError(t, err)
			warnings, err := Validate(context.Background(), logging.GlobalLogger(), gctx, version)
			assert.Equal(t, err != nil, wantErr)
			if !wantErr {
				assert.Assert(t, len(warnings) > 0)
				for _, w := range warnings {
					assert.Assert(t, strings.HasPrefix(w, "validation: "), w)
				}
			}
		})
	}
}

// The v2alpha1 denial names only expression, since v2alpha1 has no jmesPath.
func Test_Validate_V2alpha1MissingExpressionMessage(t *testing.T) {
	const resource = `{"apiVersion":"kyverno.io/v2alpha1","kind":"GlobalContextEntry","metadata":{"name":"gce"},"spec":{"kubernetesResource":{"version":"v1","resource":"pods"},"projections":[{"name":"count"}]}}`
	gctx, err := admissionutils.UnmarshalGlobalContextEntry([]byte(resource))
	assert.NilError(t, err)
	_, err = Validate(context.Background(), logging.GlobalLogger(), gctx, "v2alpha1")
	assert.Assert(t, err != nil)
	assert.Assert(t, strings.Contains(err.Error(), "spec.projections[0].expression: Required value: A projection entry requires an expression"), err)
	assert.Assert(t, !strings.Contains(err.Error(), "jmesPath"), err)
}

const validSpecEntry = `{"apiVersion":"kyverno.io/%s","kind":"GlobalContextEntry","metadata":{"name":"gce-valid"},"spec":{"apiCall":{"service":{"url":"https://svc.kyverno/example","caBundle":"x"},"refreshInterval":"10m"},"projections":[{"name":"count",%s}]}}`

// With a valid resource config and projection name, an invalid CEL expression is the only problem:
// it denies v2alpha1 and is a warning naming the expression field on v2beta1 and v2.
func Test_Validate_InvalidCELOnly(t *testing.T) {
	for version, wantErr := range map[string]bool{"v2alpha1": true, "v2beta1": false, "v2": false} {
		t.Run(version, func(t *testing.T) {
			gctx, err := admissionutils.UnmarshalGlobalContextEntry([]byte(fmt.Sprintf(validSpecEntry, version, `"expression":"object.items.sizee()"`)))
			assert.NilError(t, err)
			assert.Equal(t, len(gctx.Validate()), 0)
			warnings, err := Validate(context.Background(), logging.GlobalLogger(), gctx, version)
			assert.Equal(t, err != nil, wantErr)
			if wantErr {
				return
			}
			assert.Equal(t, len(warnings), 1)
			assert.Assert(t, strings.Contains(warnings[0], "spec.projections[0].expression"), warnings[0])
		})
	}
}

// A raw v2alpha1 payload that still carries jmesPath is denied like the apply path; v2beta1 only warns.
func Test_Validate_V2alpha1RejectsJMESPath(t *testing.T) {
	gctx, err := admissionutils.UnmarshalGlobalContextEntry([]byte(fmt.Sprintf(validSpecEntry, "v2alpha1", `"jmesPath":"items | length(@)"`)))
	assert.NilError(t, err)
	_, err = Validate(context.Background(), logging.GlobalLogger(), gctx, "v2alpha1")
	assert.Assert(t, err != nil)
	assert.Assert(t, strings.Contains(err.Error(), "spec.projections[0].expression: Required value: A projection entry requires an expression"), err)

	gctx, err = admissionutils.UnmarshalGlobalContextEntry([]byte(fmt.Sprintf(validSpecEntry, "v2beta1", `"jmesPath":"items | length(@)"`)))
	assert.NilError(t, err)
	_, err = Validate(context.Background(), logging.GlobalLogger(), gctx, "v2beta1")
	assert.NilError(t, err)
}
