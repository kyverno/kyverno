package compiler

import (
	"testing"

	"github.com/google/cel-go/common"
	"github.com/google/cel-go/parser"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
)

func TestReferencesVariables_RootQualified(t *testing.T) {
	for expression, want := range map[string]bool{
		`.variables.name == "a"`:           true,
		`.variables["name"] == "a"`:        true,
		`has(.variables.name)`:             true,
		`[1].all(variables, .variables.x)`: true,
		`object.variables == "a"`:          false,
		`.object.variables == "a"`:         false,
		`".variables.name" == object.name`: false,
	} {
		t.Run(expression, func(t *testing.T) {
			parsed, errs := parser.Parse(common.NewStringSource(expression, "matchCondition"))
			require.Empty(t, errs.GetErrors())
			assert.Equal(t, want, referencesVariables(parsed.Expr()))
		})
	}
}

func TestCompile_RootQualifiedVariablesInMAPMatchConditions(t *testing.T) {
	for _, tt := range []struct {
		name       string
		mapEnabled bool
	}{
		{name: "rejected when MAP generation is enabled", mapEnabled: true},
		{name: "compiles when MAP generation is disabled", mapEnabled: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, errs := NewCompiler().Compile(&v1beta1.MutatingPolicy{
				Spec: v1beta1.MutatingPolicySpec{
					Variables:       []admissionregistrationv1.Variable{{Name: "targetName", Expression: `"test"`}},
					MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "uses-variable", Expression: `.variables.targetName == "test"`}},
					AutogenConfiguration: &v1beta1.MutatingPolicyAutogenConfiguration{
						MutatingAdmissionPolicy: &v1beta1.MAPGenerationConfiguration{Enabled: ptr.To(tt.mapEnabled)},
					},
				},
			}, nil)
			if !tt.mapEnabled {
				assert.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.Equal(t, field.ErrorTypeForbidden, errs[0].Type)
			assert.Equal(t, "spec.matchConditions[0].expression", errs[0].Field)
		})
	}
}
