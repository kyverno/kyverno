package compiler

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestExpressionsUseIdent_RootQualified: the namespaced policy checks must find a
// library referenced by its root-qualified name.
func TestExpressionsUseIdent_RootQualified(t *testing.T) {
	detectors := map[string]func(...string) bool{
		"http":           ExpressionsUseHTTP,
		GlobalContextKey: ExpressionsUseGlobalContext,
	}
	for lib, uses := range detectors {
		for _, expression := range []string{
			"." + lib + `.Get("a") == null`,
			`[1].all(i, .` + lib + `.Get("a") == null)`,
		} {
			assert.True(t, uses(expression), expression)
		}
		for _, expression := range []string{
			`object.` + lib + ` == null`,
			`.object.` + lib + ` == null`,
			`".` + lib + `.Get('a')" == ""`,
		} {
			assert.False(t, uses(expression), expression)
		}
	}
}
