package globalcontext

import (
	"context"
	"regexp"

	"github.com/go-logr/logr"
	kyvernov2beta1 "github.com/kyverno/kyverno/api/kyverno/v2beta1"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/deprecations"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

var projectionPath = regexp.MustCompile(`^spec\.projections\[\d+\]$`)

// DenyVersion is the only served version whose validation failures deny the request; v2beta1 and v2
// are stable-tier, so their failures are returned as warnings.
const DenyVersion = "v2alpha1"

// Validate checks global context entry is valid. version is the request's API version: validation
// errors deny the request for v2alpha1 only and are warnings for v2beta1 and v2.
func Validate(ctx context.Context, logger logr.Logger, gctx *kyvernov2beta1.GlobalContextEntry, version string) ([]string, error) {
	var warnings []string
	errs := gctx.Validate()

	// gctx.Validate() only checks projection structure (exactly one of jmesPath/expression
	// set, JMESPath compiles); CEL compilation cannot live in api/ (pkg/cel/compiler
	// already imports api/kyverno/v2beta1), so it is checked here, the single webhook path.
	path := field.NewPath("spec", "projections")
	var jmesPathFields []string
	for i, p := range gctx.Spec.Projections {
		if p.JMESPath != "" {
			jmesPathFields = append(jmesPathFields, path.Index(i).Child("jmesPath").String())
		}
		if p.Expression == "" {
			continue
		}
		if _, compileErrs := compiler.CompileGlobalContextProjection(path.Index(i).Child("expression"), p.Expression); len(compileErrs) > 0 {
			errs = append(errs, compileErrs...)
		}
	}
	if len(jmesPathFields) > 0 {
		warnings = append(warnings, deprecations.BuildProjectionWarning(jmesPathFields).Message)
	}

	if version == DenyVersion {
		// The apiserver prunes jmesPath from v2alpha1 requests before admission; reject it here too if it ever arrives.
		for i, p := range gctx.Spec.Projections {
			if p.JMESPath != "" && p.Expression == "" {
				errs = append(errs, field.Required(path.Index(i).Child("expression"), "A projection entry requires an expression"))
			}
		}
		// v2alpha1 has no jmesPath, so a projection without expression needs only expression.
		// v2beta1's "neither field set" error is the Required error on the projection itself
		// (spec.projections[i]), not on a child field.
		for _, e := range errs {
			if e.Type == field.ErrorTypeRequired && projectionPath.MatchString(e.Field) {
				e.Field += ".expression"
				e.Detail = "A projection entry requires an expression"
			}
		}
		return warnings, errs.ToAggregate()
	}
	for _, e := range errs {
		warnings = append(warnings, "validation: "+e.Error())
	}
	return warnings, nil
}
