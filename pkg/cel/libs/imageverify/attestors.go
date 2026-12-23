package imageverify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/sdk/extensions/cel/utils"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// convertAttestors converts a CEL attestor list to Go. ImageValidatingPolicy
// passes native attestor values, which convert directly. A ValidatingPolicy
// passes CEL maps, which cel-go maps to struct fields by upper-camel-casing
// each key and ignoring json tags, so keys such as kms, ctlog, and tsaCerts
// can't reach KMS, CTLog, and TSACerts. For maps, this function decodes the
// JSON form instead, which honors the json tags and rejects unknown keys.
func convertAttestors(val ref.Val) ([]v1beta1.Attestor, error) {
	attestors, nativeErr := utils.ConvertToNative[[]v1beta1.Attestor](val)
	if nativeErr == nil {
		return attestors, nil
	}
	list, err := val.ConvertToNative(reflect.TypeFor[*structpb.ListValue]())
	if err != nil {
		return nil, nativeErr
	}
	data, err := protojson.Marshal(list.(*structpb.ListValue))
	if err != nil {
		return nil, fmt.Errorf("failed to encode attestors: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&attestors); err != nil {
		return nil, fmt.Errorf("invalid attestors: %w", err)
	}
	return attestors, nil
}
