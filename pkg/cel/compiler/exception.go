package compiler

import (
	"slices"
	"strings"
	"time"

	"github.com/google/cel-go/cel"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

type Exception struct {
	Exception       *policiesv1beta1.PolicyException
	MatchConditions []cel.Program
	Validations     []Validation
	// Now is an optional evaluation clock, used by deterministic cache-expiry
	// tests. Production compilation leaves it nil and uses the API's clock.
	Now func() time.Time
}

// IsExpired rechecks a compiled exception at evaluation time. A cached compiled
// policy may outlive spec.expiresAt without any informer event to recompile it.
// A nil exception is left to the compiler's existing input validation path.
func (e Exception) IsExpired() bool {
	if e.Exception == nil {
		return false
	}
	if e.Now == nil {
		return e.Exception.IsExpired()
	}
	expiresAt := e.Exception.Spec.ExpiresAt
	return expiresAt != nil && e.Now().After(expiresAt.Time)
}

// CompileExceptions compiles each exception's match conditions, sorted by namespace/name so
// deterministic error ordering does not depend on informer cache order.
func CompileExceptions(env *cel.Env, exceptions []*policiesv1beta1.PolicyException) ([]Exception, field.ErrorList) {
	return compileExceptions(env, exceptions, false)
}

// CompileExceptionsWithValidations compiles each exception's match conditions and compensating
// controls, sorted by namespace/name: informer order is not guaranteed, and the first refusal
// supplies the reported message, so an unsorted list would vary that message between requests.
func CompileExceptionsWithValidations(env *cel.Env, exceptions []*policiesv1beta1.PolicyException) ([]Exception, field.ErrorList) {
	return compileExceptions(env, exceptions, true)
}

func compileExceptions(env *cel.Env, exceptions []*policiesv1beta1.PolicyException, withValidations bool) ([]Exception, field.ErrorList) {
	var allErrs field.ErrorList
	sorted := slices.Clone(exceptions)
	slices.SortFunc(sorted, func(a, b *policiesv1beta1.PolicyException) int {
		if ns := strings.Compare(a.GetNamespace(), b.GetNamespace()); ns != 0 {
			return ns
		}
		return strings.Compare(a.GetName(), b.GetName())
	})
	compiled := make([]Exception, 0, len(sorted))
	for _, polex := range sorted {
		// root the path at the exception, so an error in one is not reported as if it were in the
		// policy's own spec
		path := field.NewPath("exception").Key(polex.GetNamespace() + "/" + polex.GetName()).Child("spec")
		matchConditions, errs := CompileMatchConditions(path.Child("matchConditions"), env, polex.Spec.MatchConditions...)
		if errs != nil {
			return nil, append(allErrs, errs...)
		}
		exception := Exception{
			Exception:       polex,
			MatchConditions: matchConditions,
		}
		if withValidations {
			exception.Validations = make([]Validation, 0, len(polex.Spec.Validations))
			validationsPath := path.Child("validations")
			for i, rule := range polex.Spec.Validations {
				// an exception's own compensating-control validations are not traced (no Exceptions
				// layer exists on trace.Decision yet), so trace is always false here
				validation, errs := CompileValidation(validationsPath.Index(i), env, rule, false)
				if errs != nil {
					return nil, append(allErrs, errs...)
				}
				exception.Validations = append(exception.Validations, validation)
			}
		}
		compiled = append(compiled, exception)
	}
	return compiled, allErrs
}

// ExceptionOutcome holds the aggregated result of evaluating compiled PolicyExceptions.
type ExceptionOutcome struct {
	Matched       []*policiesv1beta1.PolicyException
	AllowedImages []string
	AllowedValues []string
	FullExemption bool
}

// EvaluateExceptions evaluates compiled PolicyExceptions in order, skipping expired
// exceptions and continuing past matchCondition errors so a later exception in
// sorted order can still grant a full exemption. If any exception grants a full
// exemption, deferred matchCondition errors are discarded and FullExemption is true;
// otherwise, the first matchCondition error (if any) is returned to preserve
// fail-closed behavior.
func EvaluateExceptions(
	exceptions []Exception,
	supportsPartial bool,
	matchFn func(Exception) (bool, error),
	acceptFn func(Exception) bool,
) (ExceptionOutcome, error) {
	outcome := ExceptionOutcome{
		Matched:       make([]*policiesv1beta1.PolicyException, 0),
		AllowedImages: make([]string, 0),
		AllowedValues: make([]string, 0),
	}
	var matchErr error
	for _, polex := range exceptions {
		// Compiled exceptions can expire without a policy or exception update.
		if polex.IsExpired() {
			continue
		}
		match, err := matchFn(polex)
		if err != nil {
			// Preserve the first error in sorted order in case no exception grants a full exemption.
			if matchErr == nil {
				matchErr = err
			}
			continue
		}
		if !match {
			continue
		}
		if acceptFn != nil && !acceptFn(polex) {
			continue
		}
		outcome.Matched = append(outcome.Matched, polex.Exception)
		if !supportsPartial || (len(polex.Exception.Spec.Images) == 0 && len(polex.Exception.Spec.AllowedValues) == 0) {
			outcome.FullExemption = true
		} else if !outcome.FullExemption {
			// partial scopes are irrelevant once a full exemption is granted
			outcome.AllowedImages = append(outcome.AllowedImages, polex.Exception.Spec.Images...)
			outcome.AllowedValues = append(outcome.AllowedValues, polex.Exception.Spec.AllowedValues...)
		}
	}
	if outcome.FullExemption {
		outcome.AllowedImages = nil
		outcome.AllowedValues = nil
		return outcome, nil
	}
	if matchErr != nil {
		return ExceptionOutcome{}, matchErr
	}
	return outcome, nil
}
