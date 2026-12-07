package compiler

import (
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/sdk/extensions/cel/utils"
)

// ConvertAuditAnnotationValue maps CEL null to an omitted annotation value.
func ConvertAuditAnnotationValue(value ref.Val) (string, error) {
	if value == types.NullValue {
		return "", nil
	}
	return utils.ConvertToNative[string](value)
}
