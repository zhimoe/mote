package tools

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

type fieldSpec struct {
	key       string
	path      string
	directKey bool
}

// SelectJSONPath evaluates dot paths, numeric indices, slices, and multi-field
// projections such as `data[0:5]`, `data.items[0:5].title`, `a, b`,
// `items[0:5].[a, b]`, and `items[0:5].{alias:path, ...}`.
func SelectJSONPath(root any, expr string) (any, bool) {
	expr = strings.TrimSpace(expr)
	if expr == "" || expr == "$" {
		return root, true
	}
	if rest, ok := strings.CutPrefix(expr, "$."); ok {
		expr = strings.TrimSpace(rest)
		if expr == "" {
			return root, true
		}
	}

	// Support top-level comma-separated multi-field selectors such as `a, b`
	// or `user.name, stats.score`.
	if parts, ok := splitTopLevel(expr, ','); ok && len(parts) > 1 {
		specs, valid := parseFieldSpecs(parts)
		if !valid {
			return nil, false
		}
		return projectFields(root, specs)
	}

	cur := root
	for i := 0; i < len(expr); {
		switch expr[i] {
		case '.', ' ', '\t', '\n', '\r':
			i++
			continue
		case '[':
			closeIdx := findMatchingDelimiter(expr, i, '[', ']')
			if closeIdx < 0 {
				return nil, false
			}
			inner := strings.TrimSpace(expr[i+1 : closeIdx])
			next, ok := evalBracket(cur, inner)
			if !ok {
				return nil, false
			}
			cur = next
			i = closeIdx + 1
			continue
		case '{':
			closeIdx := findMatchingDelimiter(expr, i, '{', '}')
			if closeIdx < 0 {
				return nil, false
			}
			inner := strings.TrimSpace(expr[i+1 : closeIdx])
			parts, ok := splitTopLevel(inner, ',')
			if !ok || len(parts) == 0 {
				return nil, false
			}
			specs, valid := parseFieldSpecs(parts)
			if !valid {
				return nil, false
			}
			next, ok := projectFields(cur, specs)
			if !ok {
				return nil, false
			}
			cur = next
			i = closeIdx + 1
			continue
		}

		end := i
		for end < len(expr) && expr[end] != '.' && expr[end] != '[' && expr[end] != '{' {
			end++
		}
		key := strings.TrimSpace(expr[i:end])
		if key == "" {
			return nil, false
		}
		next, ok := selectKey(cur, key)
		if !ok {
			return nil, false
		}
		cur = next
		i = end
	}
	return cur, true
}

func selectKey(cur any, key string) (any, bool) {
	switch typed := cur.(type) {
	case map[string]any:
		val, exists := typed[key]
		if !exists {
			return nil, false
		}
		return val, true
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
		return projected, true
	default:
		return nil, false
	}
}

func evalBracket(cur any, inner string) (any, bool) {
	if inner == "" {
		return nil, false
	}

	// Multi-field bracket projection: [a, b] or [a.b, c]
	if parts, ok := splitTopLevel(inner, ','); ok && len(parts) > 1 {
		specs, valid := parseFieldSpecs(parts)
		if !valid {
			return nil, false
		}
		return projectFields(cur, specs)
	}

	// Quoted single key lookup: ['foo.bar'] or ["foo"]
	if unquoted, quoted := unquoteKey(inner); quoted {
		return selectKey(cur, unquoted)
	}

	// Slice expression: [start:end], [:5], [2:], [:]
	if left, right, hasColon := strings.Cut(inner, ":"); hasColon {
		arr, ok := cur.([]any)
		if !ok {
			return nil, false
		}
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
			return []any{}, true
		}
		return arr[lo:hi], true
	}

	// Numeric array index: [0], [2]
	if idx, err := strconv.Atoi(inner); err == nil {
		arr, ok := cur.([]any)
		if !ok || idx < 0 || idx >= len(arr) {
			return nil, false
		}
		return arr[idx], true
	}

	// Single unquoted field name inside brackets: [title]
	return selectKey(cur, inner)
}

func parseFieldSpecs(parts []string) ([]fieldSpec, bool) {
	specs := make([]fieldSpec, 0, len(parts))
	for _, raw := range parts {
		item := strings.TrimSpace(raw)
		if item == "" {
			return nil, false
		}
		if left, right, ok := cutTopLevel(item, ':'); ok {
			alias := strings.TrimSpace(left)
			if unq, quoted := unquoteKey(alias); quoted {
				alias = unq
			}
			path := strings.TrimSpace(right)
			if alias == "" || path == "" {
				return nil, false
			}
			if unq, quoted := unquoteKey(path); quoted {
				specs = append(specs, fieldSpec{key: alias, path: unq, directKey: true})
			} else {
				specs = append(specs, fieldSpec{key: alias, path: path})
			}
			continue
		}
		if unq, quoted := unquoteKey(item); quoted {
			if unq == "" {
				return nil, false
			}
			specs = append(specs, fieldSpec{key: unq, path: unq, directKey: true})
			continue
		}
		specs = append(specs, fieldSpec{key: item, path: item})
	}
	return specs, len(specs) > 0
}

func projectFields(cur any, specs []fieldSpec) (any, bool) {
	if arr, ok := cur.([]any); ok {
		projected := make([]any, 0, len(arr))
		for _, elem := range arr {
			if val, ok := projectFieldsSingle(elem, specs); ok {
				projected = append(projected, val)
			}
		}
		if len(arr) > 0 && len(projected) == 0 {
			return nil, false
		}
		return projected, true
	}
	return projectFieldsSingle(cur, specs)
}

func projectFieldsSingle(cur any, specs []fieldSpec) (any, bool) {
	out := make(map[string]any, len(specs))
	for _, spec := range specs {
		var (
			val any
			ok  bool
		)
		if spec.directKey {
			val, ok = selectKey(cur, spec.path)
		} else {
			val, ok = SelectJSONPath(cur, spec.path)
		}
		if ok {
			out[spec.key] = val
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func findMatchingDelimiter(s string, start int, open, close byte) int {
	depth := 0
	var quote byte
	for i := start; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func splitTopLevel(s string, sep byte) ([]string, bool) {
	var parts []string
	bracketDepth, braceDepth := 0, 0
	var quote byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '[':
			bracketDepth++
		case ']':
			bracketDepth--
			if bracketDepth < 0 {
				return nil, false
			}
		case '{':
			braceDepth++
		case '}':
			braceDepth--
			if braceDepth < 0 {
				return nil, false
			}
		case sep:
			if bracketDepth == 0 && braceDepth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	if quote != 0 || bracketDepth != 0 || braceDepth != 0 {
		return nil, false
	}
	parts = append(parts, s[start:])
	return parts, true
}

func cutTopLevel(s string, sep byte) (string, string, bool) {
	bracketDepth, braceDepth := 0, 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '[':
			bracketDepth++
		case ']':
			bracketDepth--
		case '{':
			braceDepth++
		case '}':
			braceDepth--
		case sep:
			if bracketDepth == 0 && braceDepth == 0 {
				return s[:i], s[i+1:], true
			}
		}
	}
	return s, "", false
}

func unquoteKey(s string) (string, bool) {
	if len(s) < 2 {
		return "", false
	}
	q := s[0]
	if (q != '\'' && q != '"') || s[len(s)-1] != q {
		return "", false
	}
	if q == '"' {
		if unq, err := strconv.Unquote(s); err == nil {
			return unq, true
		}
	}
	inner := s[1 : len(s)-1]
	inner = strings.ReplaceAll(inner, `\'`, `'`)
	inner = strings.ReplaceAll(inner, `\\`, `\`)
	return inner, true
}

// SummarizeJSONStructure returns a compact schema summary (object keys, array
// lengths, and sample element fields) to guide recovery when a selector misses.
func SummarizeJSONStructure(v any, depth int) any {
	switch typed := v.(type) {
	case map[string]any:
		keys := slices.Sorted(maps.Keys(typed))
		if depth >= 2 {
			return formatJSONKeySummary("object", keys, 12)
		}
		const maxKeys = 20
		summary := make(map[string]any, min(len(keys), maxKeys)+1)
		for i, k := range keys {
			if i >= maxKeys {
				summary["..."] = fmt.Sprintf("+%d more keys", len(keys)-maxKeys)
				break
			}
			summary[k] = SummarizeJSONStructure(typed[k], depth+1)
		}
		return summary
	case []any:
		if len(typed) == 0 {
			return "array[0]"
		}
		if obj, ok := typed[0].(map[string]any); ok {
			keys := slices.Sorted(maps.Keys(obj))
			return fmt.Sprintf("array[%d] of %s", len(typed), formatJSONKeySummary("object", keys, 12))
		}
		return fmt.Sprintf("array[%d] of %s", len(typed), jsonValueTypeName(typed[0]))
	default:
		return jsonValueTypeName(v)
	}
}

func formatJSONKeySummary(prefix string, keys []string, maxShow int) string {
	if len(keys) == 0 {
		return prefix + "{}"
	}
	if len(keys) > maxShow {
		return fmt.Sprintf("%s{%s, ... (+%d more)}", prefix, strings.Join(keys[:maxShow], ", "), len(keys)-maxShow)
	}
	return fmt.Sprintf("%s{%s}", prefix, strings.Join(keys, ", "))
}

func jsonValueTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64, int, int64:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return "value"
	}
}
