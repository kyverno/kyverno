package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/assert"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	k8sfield "k8s.io/apimachinery/pkg/util/validation/field"
)

// newPostResourceMocks converts the context file's postResources, in order.
func newPostResourceMocks(in []v1alpha1.PostResource) ([]libs.PostResourceMock, error) {
	mocks := make([]libs.PostResourceMock, 0, len(in))
	for i, postResource := range in {
		mock, err := newPostResourceMock(i, postResource)
		if err != nil {
			return nil, err
		}
		mocks = append(mocks, mock)
	}
	return mocks, nil
}

// newPostResourceMock converts a context file postResources entry into a mock for the
// fake context provider. Match uses the same assertion trees as checks[].match.
func newPostResourceMock(i int, in v1alpha1.PostResource) (libs.PostResourceMock, error) {
	field := fmt.Sprintf("postResources[%d]", i)
	if in.APIVersion == "" {
		return libs.PostResourceMock{}, fmt.Errorf("%s: apiVersion is required", field)
	}
	if in.Resource == "" {
		return libs.PostResourceMock{}, fmt.Errorf("%s: resource is required", field)
	}
	if in.Response == nil || in.Response.Value == nil {
		return libs.PostResourceMock{}, fmt.Errorf("%s: response is required", field)
	}
	response, err := toJSONObject(in.Response.Value)
	if err != nil {
		return libs.PostResourceMock{}, fmt.Errorf("%s: response: %w", field, err)
	}
	mock := libs.PostResourceMock{
		APIVersion: in.APIVersion,
		Resource:   in.Resource,
		Namespace:  in.Namespace,
		Response:   response,
	}
	if in.Match != nil && in.Match.Value != nil {
		if errs := assert.Validate(context.TODO(), k8sfield.NewPath(field, "match"), in.Match.Value); len(errs) > 0 {
			return libs.PostResourceMock{}, errs.ToAggregate()
		}
		assertion := assert.Parse(context.TODO(), in.Match.Value)
		// Each entry warns once per load, so a second context file w/ the same skip
		// still gets its own warning.
		var warned sync.Map
		warn := func(reason string) {
			if _, seen := warned.LoadOrStore(reason, struct{}{}); !seen {
				fmt.Fprintf(postResourceWarnings, "Warning: %s.match skipped: %s (if the field is optional, guard it w/ a has() expression)\n", field, reason)
			}
		}
		mock.Match = func(body map[string]any) (bool, error) {
			errs, err := assert.Assert(context.TODO(), nil, assertion, body, nil)
			if err != nil {
				// An expression that reads a field the body doesn't have can't match it.
				// Skip the mock so a later one can answer, but say so: the same error
				// comes from a typo'd field name, and a silent skip would hide that.
				if isMissingKey(err) {
					warn(err.Error())
					return false, nil
				}
				return false, err
			}
			// A plain key the body doesn't have comes back as a Required field error, not
			// an evaluation error. It's the same typo risk, so it gets the same warning.
			if missing := missingFields(errs); len(missing) > 0 {
				warn(missing.ToAggregate().Error())
			}
			return len(errs) == 0, nil
		}
	}
	return mock, nil
}

// isMissingKey reports whether a CEL evaluation error came from reading a map key
// that isn't there. The assert package flattens the CEL error into a field error,
// so the message is all that's left to check.
func isMissingKey(err error) bool {
	return strings.Contains(err.Error(), "no such key: ")
}

// missingFields returns the errors for keys in the match the body doesn't have.
func missingFields(errs k8sfield.ErrorList) k8sfield.ErrorList {
	return errs.Filter(func(err error) bool {
		var fieldErr *k8sfield.Error
		return !errors.As(err, &fieldErr) || fieldErr.Type != k8sfield.ErrorTypeRequired
	})
}

// postResourceWarnings is where skipped match warnings go. Tests swap it out.
var postResourceWarnings io.Writer = os.Stderr

// toJSONObject round-trips a decoded YAML value through JSON so numbers come back as
// int64 or float64, the types unstructured objects and CEL expect.
func toJSONObject(value any) (map[string]any, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := utiljson.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("must be an object")
	}
	return out, nil
}
