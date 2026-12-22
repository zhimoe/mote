package tools

import (
	"strconv"
	"strings"
)

// SelectJSONPath evaluates dot paths, numeric indices, and slices such as
// `data[0:5]` or `data.items[0:5].title`.
func SelectJSONPath(root any, expr string) (any, bool) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return root, true
	}
	cur := root
	for i := 0; i < len(expr); {
		if expr[i] == '.' {
			i++
			continue
		}
		if expr[i] == '[' {
			closeIdx := strings.IndexByte(expr[i+1:], ']')
			if closeIdx < 0 {
				return nil, false
			}
			inner := strings.TrimSpace(expr[i+1 : i+1+closeIdx])
			arr, ok := cur.([]any)
			if !ok {
				return nil, false
			}
			if left, right, hasColon := strings.Cut(inner, ":"); hasColon {
				startIdx := 0
				if s := strings.TrimSpace(left); s != "" {
					n, err := strconv.Atoi(s)
					if err != nil || n < 0 {
						return nil, false
					}
					startIdx = n
				}
				endIdx := len(arr)
				if s := strings.TrimSpace(right); s != "" {
					n, err := strconv.Atoi(s)
					if err != nil || n < 0 {
						return nil, false
					}
					endIdx = n
				}
				lo := min(startIdx, len(arr))
				hi := min(endIdx, len(arr))
				if lo >= hi {
					cur = []any{}
				} else {
					cur = arr[lo:hi]
				}
			} else {
				idx, err := strconv.Atoi(inner)
				if err != nil || idx < 0 || idx >= len(arr) {
					return nil, false
				}
				cur = arr[idx]
			}
			i += closeIdx + 2
			continue
		}
		end := i
		for end < len(expr) && expr[end] != '.' && expr[end] != '[' {
			end++
		}
		key := expr[i:end]
		if key == "" {
			return nil, false
		}
		switch typed := cur.(type) {
		case map[string]any:
			val, exists := typed[key]
			if !exists {
				return nil, false
			}
			cur = val
		case []any:
			projected := make([]any, 0, len(typed))
			for _, elem := range typed {
				if obj, ok := elem.(map[string]any); ok {
					if val, exists := obj[key]; exists {
						projected = append(projected, val)
					}
				}
			}
			if len(typed) > 0 && len(projected) == 0 {
				return nil, false
			}
			cur = projected
		default:
			return nil, false
		}
		i = end
	}
	return cur, true
}
