package assert

import (
	"context"
	"fmt"
	"reflect"

	"k8s.io/apimachinery/pkg/util/validation/field"
)

// Validate compiles every expression in an assertion tree without evaluating it, so a
// syntax error is reported up front instead of when (or if) the tree is asserted.
// Keys and values are read the same way Parse and Assert read them.
func Validate(ctx context.Context, path *field.Path, assertion any) field.ErrorList {
	var errs field.ErrorList
	switch getKind(assertion) {
	case reflect.Slice:
		valueOf := reflect.ValueOf(assertion)
		for i := 0; i < valueOf.Len(); i++ {
			errs = append(errs, Validate(ctx, path.Index(i), valueOf.Index(i).Interface())...)
		}
	case reflect.Map:
		iter := reflect.ValueOf(assertion).MapRange()
		for iter.Next() {
			key := iter.Key().Interface()
			child := path.Child(fmt.Sprint(key))
			if expression := parseExpression(ctx, key); expression != nil && expression.expression {
				if err := compile(expression.statement); err != nil {
					errs = append(errs, field.Invalid(child, key, err.Error()))
				}
			}
			errs = append(errs, Validate(ctx, child, iter.Value().Interface())...)
		}
	default:
		if expression := parseExpression(ctx, assertion); expression != nil && expression.expression {
			switch {
			case expression.foreachName != "":
				errs = append(errs, field.Invalid(path, assertion, "foreach is not supported on the RHS"))
			case expression.binding != "":
				errs = append(errs, field.Invalid(path, assertion, "binding is not supported on the RHS"))
			default:
				if err := compile(expression.statement); err != nil {
					errs = append(errs, field.Invalid(path, assertion, err.Error()))
				}
			}
		}
	}
	return errs
}

func compile(statement string) error {
	if _, err := DefaultCompiler.Compile(statement); err != nil {
		return fmt.Errorf("invalid expression %q: %w", statement, err)
	}
	return nil
}
