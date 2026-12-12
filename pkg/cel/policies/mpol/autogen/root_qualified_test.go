package autogen

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestConvertPodToTemplateExpression_RootQualified: a root-qualified constructor
// is nested under the pod template like an unqualified one.
func TestConvertPodToTemplateExpression_RootQualified(t *testing.T) {
	want := `Object{spec: Object.spec{template: Object.spec.template{` +
		`spec: .Object.spec.template.spec{serviceAccountName: .object.metadata.name}}}}`
	for _, expression := range []string{
		`.Object{spec: .Object.spec{serviceAccountName: .object.metadata.name}}`,
		`. Object {spec: .Object.spec{serviceAccountName: .object.metadata.name}}`,
	} {
		got, ok := convertPodToTemplateExpression(expression, "deployments")
		assert.True(t, ok, expression)
		assert.Equal(t, want, got, expression)
	}
	assert.True(t, isNoOpPodObject(`(.Object{})`))
	for _, expression := range []string{
		`.ObjectX{}`,
		`.Object{}.spec`,
		`.Object{} + .Object{}`,
		`. /* unterminated`,
	} {
		_, ok := convertPodToTemplateExpression(expression, "deployments")
		assert.False(t, ok, expression)
		assert.False(t, isNoOpPodObject(expression), expression)
	}
}
