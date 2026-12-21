package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/assert"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	utiljson "k8s.io/apimachinery/pkg/util/json"
)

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
		assertion := assert.Parse(context.TODO(), in.Match.Value)
		mock.Match = func(body map[string]any) (bool, error) {
			errs, err := assert.Assert(context.TODO(), nil, assertion, body, nil)
			if err != nil {
				return false, err
			}
			return len(errs) == 0, nil
		}
	}
	return mock, nil
}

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
