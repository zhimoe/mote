package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/protocol"
)

// AgentSnapshot contains only the current question or final answer. In
// particular it never includes private reasoning or earlier turns' answers.
type AgentSnapshot struct {
	ID         string `json:"agent_id"`
	Profile    string `json:"profile"`
	Status     string `json:"status"`
	QuestionID string `json:"question_id,omitempty"`
	Question   string `json:"question,omitempty"`
	Report     string `json:"report,omitempty"`
	TimedOut   bool   `json:"timed_out,omitzero"`
}

type agentQuestion struct {
	id, text string
	ctx      context.Context
	reply    chan string
}

func (r *Runtime) askParent(ctx context.Context, id, question string) (string, error) {
	if strings.TrimSpace(question) == "" {
		return "", errors.New("question is required")
	}
	r.agentMu.Lock()
	run := r.background[id]
	if run == nil || turnContextFrom(ctx).background != run {
		r.agentMu.Unlock()
		return "", errors.New("ask_parent requires a background subagent")
	}
	if run.pending != nil {
		r.agentMu.Unlock()
		return "", errors.New("another question is pending")
	}
	q := &agentQuestion{ctx: ctx, id: uuid.New().String(), text: question, reply: make(chan string, 1)}
	run.pending = q
	close(run.changed)
	run.changed = make(chan struct{})
	scope := r.agentScopes[id]
	r.agentMu.Unlock()
	if scope.parentID != "" {
		shortQ := strings.Join(strings.Fields(question), " ")
		if len(shortQ) > 160 {
			shortQ = strings.ToValidUTF8(shortQ[:160], "") + "…"
		}
		r.notifyBackgroundEventWithMeta(
			scope.parentID,
			"ask:"+id,
			"subagent_question",
			fmt.Sprintf("Background subagent %s (%s) asked a question (question_id=%s): %s — call answer_agent(agent_id=%q, question_id=%q, answer=...) to reply.", id, scope.profile, q.id, shortQ, id, q.id),
			map[string]any{"agent_id": id, "profile": scope.profile, "question_id": q.id, "question": question},
		)
	}
	select {
	case answer := <-q.reply:
		return answer, nil
	case <-ctx.Done():
		r.agentMu.Lock()
		if run.pending == q {
			run.pending = nil
		}
		r.agentMu.Unlock()
		if scope.parentID != "" && r.engine != nil {
			r.engine.ClearNotification(scope.parentID, "ask:"+id)
		}
		return "", ctx.Err()
	}
}

// AnswerAgent accepts the exact question once. A delayed reply cannot answer
// a subsequent question, even if the same child is reused.
func (r *Runtime) AnswerAgent(ctx context.Context, parent, id, questionID, answer string) error {
	if strings.TrimSpace(answer) == "" {
		return errors.New("answer is required")
	}
	if _, err := r.agentSession(ctx, parent, id); err != nil {
		return err
	}
	r.agentMu.Lock()
	run := r.background[id]
	if run == nil || run.pending == nil || run.pending.id != questionID || run.pending.ctx.Err() != nil {
		r.agentMu.Unlock()
		return errors.New("question expired or already answered")
	}
	run.pending.reply <- answer
	run.pending = nil
	r.agentMu.Unlock()
	if r.engine != nil {
		r.engine.ClearNotification(parent, "ask:"+id)
	}
	return nil
}

func agentTraceStatus(tr protocol.TurnTrace) string {
	switch {
	case tr.StopReason == "cancelled":
		return "cancelled"
	case tr.Error != "" || tr.StopReason == "error":
		return "failed"
	case tr.StopReason == "end_turn" || tr.StopReason == "stop" || tr.StopReason == "stop_sequence":
		return "completed"
	case tr.StopReason == "" || tr.StopReason == "lease_expired":
		return "interrupted"
	default:
		return string(tr.StopReason)
	}
}

// WaitAgent waits for a direct child only. Zero is a nonblocking snapshot.
// A timeout affects the caller, not the worker or its pending question.
func (r *Runtime) WaitAgent(ctx context.Context, parent, id string, timeout time.Duration) (AgentSnapshot, error) {
	if timeout < 0 {
		return AgentSnapshot{}, errors.New("negative wait duration")
	}
	timedOut := false
	if timeout > 0 {
		if _, err := r.agentSession(ctx, parent, id); err != nil {
			return AgentSnapshot{}, err
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			r.agentMu.Lock()
			run := r.background[id]
			if run == nil || run.pending != nil {
				r.agentMu.Unlock()
				break
			}
			changed := run.changed
			r.agentMu.Unlock()
			select {
			case <-ctx.Done():
				return AgentSnapshot{}, ctx.Err()
			case <-timer.C:
				timedOut = true
			case <-changed:
				continue
			case <-run.done:
			}
			break
		}
	}
	result, err := r.AgentSummary(ctx, parent, id)
	if err != nil {
		return AgentSnapshot{}, err
	}
	result.TimedOut = timedOut && result.Status == "running"
	if result.Status == "completed" {
		sess, err := r.agentSession(ctx, parent, id)
		if err != nil {
			return AgentSnapshot{}, err
		}
		if sess.HeadEventID == "" {
			result.Status = "interrupted"
			return result, nil
		}
		msg, err := r.Store.GetMessage(ctx, sess.HeadEventID)
		if err != nil {
			return AgentSnapshot{}, err
		}
		if msg.SessionID == id && msg.Role == protocol.RoleAssistant && len(msg.ToolCalls) == 0 {
			result.Report, _ = r.Redactor.RedactString(msg.Content)
		}
	}
	if result.Status == "completed" && strings.TrimSpace(result.Report) == "" {
		result.Status = "interrupted"
	}
	if result.Status != "running" && r.engine != nil {
		r.engine.ClearNotification(parent, id)
	}
	return result, nil
}

// AgentSummary returns the current status without loading report contents.
func (r *Runtime) AgentSummary(ctx context.Context, parent, id string) (AgentSnapshot, error) {
	sess, err := r.agentSession(ctx, parent, id)
	if err != nil {
		return AgentSnapshot{}, err
	}
	return r.agentSummary(ctx, sess)
}

func (r *Runtime) agentSummary(ctx context.Context, sess protocol.Session) (AgentSnapshot, error) {
	out := AgentSnapshot{ID: sess.ID, Profile: sess.AgentProfile, Status: "running"}
	r.agentMu.Lock()
	run := r.background[sess.ID]
	if run != nil && run.pending != nil {
		out.Status = "waiting"
		out.QuestionID = run.pending.id
		out.Question, _ = r.Redactor.RedactString(run.pending.text)
	}
	r.agentMu.Unlock()
	if run != nil || r.engine.Running(sess.ID) {
		return out, nil
	}
	traces, err := r.Store.ListTraces(ctx, sess.ID, 1)
	if err != nil {
		return AgentSnapshot{}, err
	}
	out.Status = "interrupted"
	if len(traces) > 0 {
		out.Status = agentTraceStatus(traces[0])
	}
	return out, nil
}

// agentTainted reports whether childID has consumed untrusted/tainted tool
// output in its active turn or any persisted turn/tool result. Errors fail
// closed (true) so untrusted content is never laundered on lookup failure.
func (r *Runtime) agentTainted(ctx context.Context, childID string) bool {
	if r.engine.SessionTainted(childID) {
		return true
	}
	traces, err := r.Store.ListTraces(ctx, childID, 20)
	if err != nil {
		return true
	}
	for _, tr := range traces {
		if tr.Tainted {
			return true
		}
	}
	msgs, err := r.Store.ListBranch(ctx, childID, "")
	if err != nil {
		return true
	}
	for _, m := range msgs {
		if m.ToolRes != nil && m.ToolRes.Tainted {
			return true
		}
	}
	return false
}
