package variables

import (
	"slices"
	"strings"
)

// unflatten converts a map with flat dot-path keys into a nested map.
// Existing nested entries take precedence over their flat equivalents,
// and existing non-map values are never overwritten.
func unflatten(in map[string]interface{}) map[string]interface{} {
	if in == nil {
		return nil
	}

	out := make(map[string]interface{}, len(in))
	var dottedKeys []string

	// Preserve existing nested and non-dotted entries.
	for k, v := range in {
		if !strings.Contains(k, ".") {
			out[k] = v
		} else {
			dottedKeys = append(dottedKeys, k)
		}
	}

	// Sort dotted keys so intermediate scalar vs map collisions resolve deterministically.
	slices.Sort(dottedKeys)

	// Convert dotted keys into nested maps.
	for _, k := range dottedKeys {
		v := in[k]
		parts := strings.Split(k, ".")
		cur := out

		for i, part := range parts {
			if i == len(parts)-1 {
				if _, exists := cur[part]; !exists {
					cur[part] = v
				}
				break
			}

			existing, exists := cur[part]
			if exists {
				next, ok := existing.(map[string]interface{})
				if !ok {
					// Preserve existing non-map scalar/nil value instead of overwriting it.
					break
				}
				cur = next
				continue
			}

			next := make(map[string]interface{})
			cur[part] = next
			cur = next
		}
	}

	return out
}
