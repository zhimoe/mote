package coding

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
)

func isGitRepo(dir string) bool {
	cur, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// RegisterGitAndPlan registers git_status, git_diff, git_log, git_commit, and update_plan.
func RegisterGitAndPlan(reg *tools.Registry, opts Options) {
	ws := opts.Workspace
	runGit := func(ctx context.Context, args ...string) (string, error) {
		if !isGitRepo(ws) {
			return "", fmt.Errorf("not a git repository: %s", ws)
		}
		runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		cmd, err := opts.Sandbox.Command(runCtx, "git", args...)
		if err != nil {
			return "", err
		}
		proc.ConfigureGroup(cmd)
		cmd.WaitDelay = time.Second
		cmd.Dir = ws
		buf := proc.NewBoundedBuffer(0)
		cmd.Stdout = buf
		cmd.Stderr = buf
		if err = cmd.Start(); err == nil {
			if attachErr := proc.AttachGroup(cmd); attachErr != nil {
				_ = attachErr
			}
			err = cmd.Wait()
			if killErr := proc.KillGroup(cmd); killErr != nil {
				_ = killErr
			}
			proc.ReleaseGroup(cmd)
		}
		out := buf.String()
		if err != nil {
			return "", fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, out)
		}
		return out, nil
	}

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "git_status",
		ToolDesc:      "Show working tree git status.",
		PromptSnippet: "Show working tree git status",
		ToolParams:    map[string]any{"type": "object", "properties": map[string]any{}},
		Risk:          protocol.RiskRead,
		Parallel:      true,
		ExecuteFn: func(ctx context.Context, _ map[string]any) (string, error) {
			return runGit(ctx, "status", "--short", "--branch")
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "git_diff",
		PromptSnippet: "Show git diff, optionally staged or scoped to a path", PromptGuidelines: []string{"Use git_diff to review changes; use apply_patch for multi-file edits."},
		ToolDesc: "Show git diff (optionally staged or for a specific path).",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"staged": map[string]any{"type": "boolean", "description": "Show staged diff"},
				"path":   map[string]any{"type": "string", "description": "Optional path filter"},
			},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			gArgs := []string{"--no-pager", "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--relative"}
			if staged, _ := args["staged"].(bool); staged {
				gArgs = append(gArgs, "--cached")
			}
			gArgs = append(gArgs, "--")
			if p := stringArg(args, "path"); p != "" {
				rel, err := workspace.Relative(ws, p)
				if err != nil || strings.HasPrefix(rel, "-") {
					return "", fmt.Errorf("invalid diff path %q", p)
				}
				if rel != "." {
					gArgs = append(gArgs, rel)
				}
			}
			return runGit(ctx, gArgs...)
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "git_log",
		PromptSnippet: "Show recent git commits",
		ToolDesc:      "Show recent git commits.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"limit": map[string]any{"type": "integer", "description": "Number of commits (default 15)"},
			},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			n := intArg(args, "limit", 15)
			return runGit(ctx, "log", fmt.Sprintf("-n%d", n), "--oneline", "--decorate")
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "git_commit",
		PromptSnippet: "Commit staged changes or explicit paths", PromptGuidelines: []string{"Use git_commit only after reviewing changes and running relevant checks."},
		ToolDesc: "Commit staged changes only. With paths, stage and commit only those literal workspace paths.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"paths":   map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string"}},
				"message": map[string]any{"type": "string", "description": "Commit message"},
			},
			"required": []string{"message"},
		},
		Risk:     protocol.RiskExec,
		Parallel: false,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			msg := stringArg(args, "message")
			if strings.TrimSpace(msg) == "" {
				return "", fmt.Errorf("commit message is required")
			}
			if raw, exists := args["paths"]; exists {
				list, _ := raw.([]any)
				if names, ok := raw.([]string); ok {
					for _, name := range names {
						list = append(list, name)
					}
				}
				if len(list) == 0 {
					return "", fmt.Errorf("paths must be a non-empty array")
				}
				var paths []string
				for _, v := range list {
					path, _ := v.(string)
					rel, err := workspace.Relative(ws, path)
					if err != nil || rel == "." {
						return "", fmt.Errorf("invalid commit path %q", path)
					}
					paths = append(paths, rel)
				}
				if _, err := runGit(ctx, append([]string{"--literal-pathspecs", "add", "--"}, paths...)...); err != nil {
					return "", err
				}
				return runGit(ctx, append([]string{"--literal-pathspecs", "commit", "--only", "-m", msg, "--"}, paths...)...)
			}
			return runGit(ctx, "commit", "-m", msg)
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "update_plan",
		PromptSnippet: "Maintain a live step checklist for multi-step work",
		ToolDesc: "Shows the user a live checklist of the steps you are carrying out.\n\n" +
			"When to use:\n" +
			"- Call it once you have committed to an ordered list of 3 to 12 distinct steps for the current request, whether from an approved plan, a list the user gave you, a skill's procedure, or steps you worked out yourself.\n" +
			"- Skip it for requests that take 1-2 steps, pure questions, and open-ended exploration where you cannot name the steps yet. Never invent steps just to fill the list.\n\n" +
			"How to use:\n" +
			"- Always send the full list. Each call replaces the previous one, so to re-plan, send the new list. Keep steps in the order you do them.\n" +
			"- Mark the step you are working on \"in_progress\"; the rest are \"pending\" or \"completed\" (\"failed\" and \"skipped\" are also allowed).\n" +
			"- Call it alongside the first tool call of a step so it adds no extra turn: once at the start, then each time you move on (mark the finished step completed and the next one in_progress in the same call).\n" +
			"- Title rules: short and imperative (2-6 words), in plain words the user would use, e.g. \"Merge branch into main\"; no numbers, IDs or plan labels. Aim for 3 to 8 steps; group small tasks into one step rather than listing each.\n" +
			"- When the last step is finished, call it once more with every step completed before writing your final reply.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items": map[string]any{
					"type":        "array",
					"maxItems":    12,
					"description": "The full ordered list of steps (at most 12). Replaces any previous list.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":     map[string]any{"type": "string", "description": "Optional stable identifier."},
							"title":  map[string]any{"type": "string", "description": "Short imperative title of the step (2-6 words), e.g. 'Merge branch into main'."},
							"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed", "failed", "skipped"}, "description": "Current status of the step."},
						},
						"required": []string{"title", "status"},
					},
				},
			},
			"required": []string{"items"},
		},
		Risk:     protocol.RiskRead,
		Parallel: false,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			raw, _ := args["items"].([]any)
			if len(raw) > 12 {
				return "", fmt.Errorf("at most 12 steps are allowed")
			}
			items := make([]protocol.PlanItem, 0, len(raw))
			for i, entry := range raw {
				m, ok := entry.(map[string]any)
				if !ok {
					return "", fmt.Errorf("step %d must be an object", i+1)
				}
				id, _ := m["id"].(string)
				if id == "" {
					id = fmt.Sprintf("%d", i+1)
				}
				title, _ := m["title"].(string)
				title = strings.Join(strings.Fields(title), " ")
				if title == "" {
					return "", fmt.Errorf("step %d has an empty title", i+1)
				}
				status, _ := m["status"].(string)
				status = strings.TrimSpace(status)
				switch status {
				case "pending", "in_progress", "completed", "failed", "skipped":
				case "done":
					status = "completed"
				case "":
					status = "pending"
				default:
					return "", fmt.Errorf("step %d has invalid status %q; use pending, in_progress, completed, skipped or failed", i+1, status)
				}
				items = append(items, protocol.PlanItem{ID: id, Title: title, Status: status})
			}
			if opts.OnPlanUpdate != nil {
				opts.OnPlanUpdate(ctx, items)
			}
			if len(items) == 0 {
				return "Cleared the step checklist.", nil
			}
			var out strings.Builder
			done, active, pending, failed, skipped := 0, 0, 0, 0, 0
			for _, item := range items {
				switch item.Status {
				case "completed":
					done++
				case "in_progress":
					active++
				case "failed":
					failed++
				case "skipped":
					skipped++
				default:
					pending++
				}
			}
			fmt.Fprintf(&out, "Step checklist updated (%d/%d done", done, len(items))
			if active > 0 {
				fmt.Fprintf(&out, ", %d in progress", active)
			}
			if pending > 0 {
				fmt.Fprintf(&out, ", %d pending", pending)
			}
			if skipped > 0 {
				fmt.Fprintf(&out, ", %d skipped", skipped)
			}
			if failed > 0 {
				fmt.Fprintf(&out, ", %d failed", failed)
			}
			out.WriteString("):\n")
			for i, item := range items {
				fmt.Fprintf(&out, "%d. [%s] %s\n", i+1, item.Status, item.Title)
			}
			return strings.TrimRight(out.String(), "\n"), nil
		},
	})
}
