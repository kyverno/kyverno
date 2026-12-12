package variables

import "strings"

// unflatten converts a map with flat dot-path keys into a nested map.
// Existing nested entries take precedence over their flat equivalents.
func unflatten(in map[string]interface{}) map[string]interface{} {
	if in == nil {
		return nil
	}

	out := make(map[string]interface{}, len(in))

	// Preserve existing nested entries.
	for k, v := range in {
		if !strings.Contains(k, ".") {
			out[k] = v
		}
	}

	// Convert dotted keys into nested maps.
	for k, v := range in {
		if !strings.Contains(k, ".") {
			continue
		}

		parts := strings.Split(k, ".")
		cur := out

		for i, part := range parts {
			if i == len(parts)-1 {
				if _, exists := cur[part]; !exists {
					cur[part] = v
				}
				break
			}

			next, ok := cur[part].(map[string]interface{})
			if !ok {
				next = make(map[string]interface{})
				cur[part] = next
			}

			cur = next
		}
	}

	return out
}
