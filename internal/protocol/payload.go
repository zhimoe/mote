package protocol

import (
	"slices"
	"strings"
)

func TextPayload(text string) map[string]any { return map[string]any{"text": text} }

// ExtractToolPaths extracts workspace file paths touched or read by built-in
// coding tools (including unified diffs in apply_patch). When mutationsOnly is
// true, read-only tools such as read_file and list_dir are ignored.
func ExtractToolPaths(toolName string, args map[string]any, mutationsOnly bool) []string {
	if len(args) == 0 {
		return nil
	}
	var out []string
	add := func(raw string) {
		p := strings.TrimSpace(raw)
		if p != "" && p != "/dev/null" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	switch toolName {
	case "read_file", "list_dir":
		if !mutationsOnly {
			if p, ok := args["path"].(string); ok {
				add(p)
			}
		}
	case "write_file", "edit_file", "delete_file":
		if p, ok := args["path"].(string); ok {
			add(p)
		}
	case "move_file":
		for _, key := range []string{"destination", "to", "source", "from"} {
			if p, ok := args[key].(string); ok {
				add(p)
			}
		}
	case "apply_patch":
		if patch, ok := args["patch"].(string); ok {
			for line := range strings.SplitSeq(patch, "\n") {
				var raw string
				switch {
				case strings.HasPrefix(line, "+++ "):
					raw = line[4:]
				case strings.HasPrefix(line, "--- "):
					raw = line[4:]
				default:
					continue
				}
				name, _, _ := strings.Cut(raw, "\t")
				name = strings.TrimSpace(name)
				if name == "/dev/null" || name == "" {
					continue
				}
				name = strings.TrimPrefix(name, "b/")
				name = strings.TrimPrefix(name, "a/")
				add(name)
			}
		}
	}
	return out
}

// PayloadInt64 extracts an integer value from an untyped event payload regardless
// of whether it was populated in-process (int/int64) or decoded from JSON (float64/int64).
func PayloadInt64(m map[string]any, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case float64:
		return int64(v), true
	case uint64:
		return int64(v), true
	default:
		return 0, false
	}
}

// PayloadInt extracts an int value from an untyped event payload.
func PayloadInt(m map[string]any, key string) (int, bool) {
	v, ok := PayloadInt64(m, key)
	return int(v), ok
}

// PayloadSubagentID returns the non-empty subagent_id attached to forwarded child events.
func PayloadSubagentID(m map[string]any) string {
	if m == nil {
		return ""
	}
	s, _ := m["subagent_id"].(string)
	return strings.TrimSpace(s)
}

func UsagePayload(step Usage, total float64) map[string]any {
	payload := map[string]any{"input_tokens": step.InputTokens, "output_tokens": step.OutputTokens, "cost_usd": step.CostUSD, "total_cost": total}
	if step.CacheReadTokens > 0 {
		payload["cache_read_tokens"] = step.CacheReadTokens
	}
	if step.CacheWriteTokens > 0 {
		payload["cache_write_tokens"] = step.CacheWriteTokens
	}
	if step.ReasoningTokens > 0 {
		payload["reasoning_tokens"] = step.ReasoningTokens
	}
	return payload
}

func CallPayload(call ToolCall, risk string) map[string]any {
	return map[string]any{"call_id": call.ID, "tool_name": call.Name, "risk_level": risk, "args": call.Arguments}
}

func ResultPayload(call ToolCall, result ToolResult, status ToolStatus) map[string]any {
	return map[string]any{
		"call_id": call.ID, "tool_name": call.Name, "is_error": result.IsError,
		"duration_ms": result.DurationMS, "content": result.Content, "spill_path": result.SpillPath,
		"status": string(status), "exit_code": result.ExitCode, "timed_out": result.TimedOut,
	}
}
