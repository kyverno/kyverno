package compiler

import (
	"context"
	"maps"
)

// ExceptionTarget is what a PolicyException is matched against when that is not what the policy
// itself evaluates.
//
// Extraction-mode autogen evaluates a policy once per pod template of a custom workload, against a
// Pod synthesized from that template. An exception must still match the workload, the same way it
// does for the built-in pod controllers: autogen leaves an exception's metadata paths alone, so
// there object.metadata is the Deployment's own, never its pod template's. Matching the
// synthesized Pod instead would let a template claim any name or labels to borrow an exception,
// and would ignore the workload's real labels.
type ExceptionTarget struct {
	// Object and OldObject replace the object and oldObject variables.
	Object    map[string]any
	OldObject map[string]any
	// Request lazily builds the request variable. When nil, request is left unchanged.
	Request func() (map[string]any, error)
}

type exceptionTargetKey struct{}

// WithExceptionTarget returns a context whose exceptions are matched against target.
func WithExceptionTarget(ctx context.Context, target ExceptionTarget) context.Context {
	return context.WithValue(ctx, exceptionTargetKey{}, target)
}

// ExceptionActivation returns the activation to match exceptions with: data itself, unless ctx
// carries an ExceptionTarget, in which case a copy of data with the target's variables. data is
// never modified.
func ExceptionActivation(ctx context.Context, data map[string]any) (map[string]any, error) {
	target, ok := ctx.Value(exceptionTargetKey{}).(ExceptionTarget)
	if !ok {
		return data, nil
	}
	out := maps.Clone(data)
	// a nil map must reach CEL as null, not as a typed nil
	out[ObjectKey] = nilIfEmpty(target.Object)
	out[OldObjectKey] = nilIfEmpty(target.OldObject)
	if target.Request != nil {
		request, err := target.Request()
		if err != nil {
			return nil, err
		}
		out[RequestKey] = request
	}
	return out, nil
}

func nilIfEmpty(object map[string]any) any {
	if object == nil {
		return nil
	}
	return object
}
