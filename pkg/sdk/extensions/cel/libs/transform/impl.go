package transform

import (
	"fmt"

	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/kyverno/pkg/sdk/extensions/cel/utils"
)

type impl struct {
	types.Adapter
}

func (c *impl) list_of_objects_to_map(args ...ref.Val) ref.Val {
	if len(args) < 4 {
		return types.WrapErr(fmt.Errorf("listObjToMap must take 4 arguments, %d were passed", len(args)))
	}
	list1, err := utils.ConvertToNative[[]any](args[0])
	if err != nil {
		return types.WrapErr(err)
	}
	list2, err := utils.ConvertToNative[[]any](args[1])
	if err != nil {
		return types.WrapErr(err)
	}
	keyName, err := utils.ConvertToNative[string](args[2])
	if err != nil {
		return types.WrapErr(err)
	}
	valueName, err := utils.ConvertToNative[string](args[3])
	if err != nil {
		return types.WrapErr(err)
	}
	if len(list1) != len(list2) {
		return types.WrapErr(fmt.Errorf("listObjToMap must take lists of equal length. list1: %d, list2: %d", len(list1), len(list2)))
	}
	ret := make(map[string]any)
	for i, entry := range list1 {
		entry1, err := entryToStringMap(entry)
		if err != nil {
			return types.WrapErr(err)
		}

		k, ok := entry1[keyName].(string)
		if !ok {
			return types.WrapErr(fmt.Errorf("the passed key name cannot be handled as a string in the key object list"))
		}

		entry2, err := entryToStringMap(list2[i])
		if err != nil {
			return types.WrapErr(fmt.Errorf("object cannot be handled as a map string to any in the value object list"))
		}

		ret[k] = entry2[valueName]
	}
	return c.NativeToValue(ret)
}

// Lists built with the CEL "+" operator surface their maps as
// map[ref.Val]ref.Val instead of map[string]any, so normalize every shape
// before reading fields.
func entryToStringMap(entry any) (map[string]any, error) {
	if m, ok := entry.(map[string]any); ok {
		return m, nil
	}
	if m, ok := entry.(map[any]any); ok {
		return refValMapToGoMap(m)
	}
	if m, ok := entry.(map[ref.Val]ref.Val); ok {
		resultMap := make(map[string]any, len(m))
		for k, v := range m {
			keyStr, ok := k.Value().(string)
			if !ok {
				return nil, fmt.Errorf("failed to convert key to a string, %+T", k.Value())
			}
			resultMap[keyStr] = v.Value()
		}
		return resultMap, nil
	}
	return nil, fmt.Errorf("object cannot be handled as a map, %+T", entry)
}

func refValMapToGoMap(ifaceMap map[any]any) (map[string]any, error) {
	resultMap := make(map[string]any, len(ifaceMap))
	for k, v := range ifaceMap {
		keyStr, ok := k.(string)
		if !ok {
			return nil, fmt.Errorf("failed to convert key to a string, %+T", k)
		}
		resultMap[keyStr] = v
	}
	return resultMap, nil
}
