package runtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

func (r *Runtime) registerAgentTools() {
	register := func(name, desc, risk string, required []string, fn func(context.Context, map[string]any) (string, error)) {
		props := map[string]any{}
		for _, key := range required {
			props[key] = map[string]any{"type": "string", "minLength": 1}
		}
		if name == "wait_agent" {
			props["timeout_ms"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 120000}
		}
		snippets := map[string]string{
			"agent_changes": "Preview an isolated child's changes and get a review digest",
			"merge_agent":   "Merge reviewed child changes into the current workspace",
			"list_agents":   "List child agent IDs, status, and pending questions",
			"wait_agent":    "Wait for a child agent to finish or ask a question",
			"ask_parent":    "Ask the parent for clarification (background subagents)",
			"answer_agent":  "Reply to a pending child agent question",
			"send_agent":    "Send a follow-up message to an idle child agent",
			"cancel_agent":  "Cancel a running child agent",
		}
		r.Registry.MustRegister(&tools.FuncTool{
			ToolName: name, ToolDesc: desc, Risk: risk, IsTainted: true,
			PromptSnippet: snippets[name],
			ToolParams:    map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}, ExecuteFn: fn,
		})
	}
	arg := func(args map[string]any, key string) string { v, _ := args[key].(string); return v }
	register("agent_changes", "Preview one isolated child's changes and get a review digest.", protocol.RiskRead, []string{"agent_id"}, func(ctx context.Context, args map[string]any) (string, error) {
		preview, key, err := r.AgentChanges(ctx, sessionIDFromCtx(ctx), arg(args, "agent_id"))
		return "Review digest: " + key + "\n" + preview, err
	})
	register("merge_agent", "Merge the reviewed child changes into the current workspace. Requires the exact digest from agent_changes. Conflicts abort the whole batch.", protocol.RiskWrite, []string{"agent_id", "digest"}, func(ctx context.Context, args map[string]any) (string, error) {
		err := r.ResolveAgent(ctx, sessionIDFromCtx(ctx), arg(args, "agent_id"), arg(args, "digest"), true)
		if err != nil {
			return "", err
		}
		return "Merged reviewed changes", nil
	})
	register("list_agents", "List direct child IDs, status and pending questions. Use wait_agent to retrieve a report.", protocol.RiskRead, []string{}, func(ctx context.Context, args map[string]any) (string, error) {
		sessions, err := r.ListAgents(ctx, sessionIDFromCtx(ctx))
		if err != nil {
			return "", err
		}
		out := make([]AgentSnapshot, 0, len(sessions))
		for _, s := range sessions {
			info, err := r.agentSummary(ctx, s)
			if err != nil {
				return "", err
			}
			out = append(out, info)
		}
		return protocol.MarshalJSONString(out), nil
	})
	register("wait_agent", "Wait for one direct child to finish or ask a question. Default 30000 ms, 0 polls. A timeout leaves the worker running.", protocol.RiskRead, []string{"agent_id"}, func(ctx context.Context, args map[string]any) (string, error) {
		ms := 30000
		if raw, ok := args["timeout_ms"]; ok {
			n, err := strconv.Atoi(fmt.Sprint(raw))
			if err != nil || n < 0 || n > 120000 {
				return "", errors.New("timeout_ms must be an integer from 0 to 120000")
			}
			ms = n
		}
		result, err := r.WaitAgent(ctx, sessionIDFromCtx(ctx), arg(args, "agent_id"), time.Duration(ms)*time.Millisecond)
		if err != nil {
			return "", err
		}
		return protocol.MarshalJSONString(result), nil
	})
	register("ask_parent", "Background subagents only. Ask the parent for clarification and wait for a single reply.", protocol.RiskRead, []string{"question"}, func(ctx context.Context, args map[string]any) (string, error) {
		return r.askParent(ctx, sessionIDFromCtx(ctx), arg(args, "question"))
	})
	register("answer_agent", "Reply once to a pending child question using the IDs returned by list_agents or wait_agent.", protocol.RiskWrite, []string{"agent_id", "question_id", "answer"}, func(ctx context.Context, args map[string]any) (string, error) {
		if err := r.AnswerAgent(ctx, sessionIDFromCtx(ctx), arg(args, "agent_id"), arg(args, "question_id"), arg(args, "answer")); err != nil {
			return "", err
		}
		return "Answer delivered", nil
	})
	register("send_agent", "Start a follow-up on an idle child from this runtime with its original restrictions. Use wait_agent for the new report.", protocol.RiskRead, []string{"agent_id", "message"}, func(ctx context.Context, args map[string]any) (string, error) {
		if !tools.Allowed(ctx, "spawn_agent") {
			return "", errors.New("send_agent requires spawn_agent access")
		}
		if err := r.SendAgent(ctx, sessionIDFromCtx(ctx), arg(args, "agent_id"), arg(args, "message"), nil); err != nil {
			return "", err
		}
		return "Follow-up started", nil
	})
	register("cancel_agent", "Cancel one running direct child.", protocol.RiskWrite, []string{"agent_id"}, func(ctx context.Context, args map[string]any) (string, error) {
		stopped, err := r.StopAgent(ctx, sessionIDFromCtx(ctx), arg(args, "agent_id"))
		if err != nil {
			return "", err
		}
		if !stopped {
			return "", errors.New("agent is not running")
		}
		return "Cancellation requested", nil
	})
}
