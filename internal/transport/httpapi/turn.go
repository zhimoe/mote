package httpapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/store"
)

func (s *Server) startTurn(ctx context.Context, job store.Job, wait bool) (protocol.TurnTrace, int, error) {
	sid, prompt := job.Run.SessionID, job.Prompt

	if sid == "" || strings.TrimSpace(sid) != sid {
		return protocol.TurnTrace{}, http.StatusBadRequest, fmt.Errorf("invalid session ID")
	}
	if strings.TrimSpace(prompt) == "" {
		return protocol.TurnTrace{}, http.StatusBadRequest, fmt.Errorf("prompt is required")
	}
	broker := s.brokerFor(sid)
	broker.Lock()
	return s.startLocked(ctx, broker, job, wait)
}

// startLocked takes ownership of the broker lock, including on error.
func (s *Server) startLocked(ctx context.Context, broker *sessionBroker, job store.Job, wait bool) (protocol.TurnTrace, int, error) {
	sid, prompt := job.Run.SessionID, job.Prompt
	recovering := job.Run.TurnID != "" && !job.FromQueue
	if broker.ClosedLocked() {
		broker.Unlock()
		return protocol.TurnTrace{}, 409, fmt.Errorf("session closed")
	}
	if job.Key != "" && !recovering {
		job.Digest = jobRequestDigest(prompt, job.Schema, job.Images)
		if job.RetryOf != "" {
			job.Digest = digest("retry/" + job.RetryOf + "/" + job.Digest)
		}
		job.Key = digest(job.Key)
		s.keyMu.Lock()
		prev := s.keys[sid][job.Key]
		s.keyMu.Unlock()
		if s.jobs != nil {
			turn, hash, err := s.jobs.LookupKey(ctx, sid, job.Key)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				broker.Unlock()
				return protocol.TurnTrace{}, 500, err
			}
			prev = requestKey{turn, hash}
		}
		if prev.turn != "" {
			broker.Unlock()
			if prev.digest != job.Digest {
				return protocol.TurnTrace{}, 409, fmt.Errorf("key reused with different request")
			}
			if wait {
				traces, err := s.rt.Store.ListTraces(ctx, sid, 0)
				if err != nil {
					return protocol.TurnTrace{}, 500, err
				}
				for _, tr := range traces {
					if tr.TurnID == prev.turn {
						return tr, 200, nil
					}
				}
			}
			return protocol.TurnTrace{SessionID: sid, TurnID: prev.turn}, 202, nil
		}
	}
	if broker.ActiveTurnLocked() != "" && job.AllowQueue && !recovering {
		defer broker.Unlock()
		if s.lifetime.Err() != nil {
			return protocol.TurnTrace{}, 503, errors.New("server is shutting down")
		}
		job.Run = protocol.TurnRun{TurnID: uuid.New().String(), SessionID: sid, Status: protocol.TurnRunQueued, CreatedAt: time.Now().UTC()}
		if err := s.persistJob(ctx, job); err != nil {
			return protocol.TurnTrace{}, 500, errors.New("could not persist queued turn")
		}
		s.logTurn(job, "turn queued")
		s.publishQueueLocked(broker, sid)
		return protocol.TurnTrace{SessionID: sid, TurnID: job.Run.TurnID}, 202, nil
	}
	activeTurn := broker.ActiveTurnLocked()
	runtimeTurn, runtimeBusy, _ := s.rt.ActiveTurnInfo(sid)
	if runtimeBusy && runtimeTurn != job.Run.TurnID && activeTurn == "" {
		activeTurn = runtimeTurn
	}
	if activeTurn != "" && job.AllowQueue && !recovering {
		defer broker.Unlock()
		if s.lifetime.Err() != nil {
			return protocol.TurnTrace{}, 503, errors.New("server is shutting down")
		}
		job.Run = protocol.TurnRun{TurnID: uuid.New().String(), SessionID: sid, Status: protocol.TurnRunQueued, CreatedAt: time.Now().UTC()}
		if err := s.persistJob(ctx, job); err != nil {
			return protocol.TurnTrace{}, 500, errors.New("could not persist queued turn")
		}
		s.logTurn(job, "turn queued")
		s.publishQueueLocked(broker, sid)
		return protocol.TurnTrace{SessionID: sid, TurnID: job.Run.TurnID}, 202, nil
	}
	if activeTurn != "" {
		broker.Unlock()
		return protocol.TurnTrace{}, http.StatusConflict, fmt.Errorf("session %s is currently running a turn", sid)
	}
	s.turnsMu.Lock()
	if s.lifetime.Err() != nil {
		s.turnsMu.Unlock()
		broker.Unlock()
		return protocol.TurnTrace{}, http.StatusServiceUnavailable, fmt.Errorf("server is shutting down")
	}
	s.turns.Add(1)
	s.turnsMu.Unlock()
	turnID := cmp.Or(job.Run.TurnID, uuid.New().String())
	parent := ctx
	if !wait {
		parent = context.Background()
	}
	runCtx, cancel := context.WithCancel(parent)
	stopOnShutdown := context.AfterFunc(s.lifetime, cancel)
	release := func() {
		stopOnShutdown()
		cancel()
		s.turns.Done()
	}
	broker.SetTurnLocked(turnID, cancel)
	if !s.rt.ClaimTurn(sid, turnID) {
		release()
		broker.ClearTurnLocked()
		broker.Unlock()
		return protocol.TurnTrace{}, http.StatusConflict, fmt.Errorf("session %s is currently running a turn", sid)
	}
	s.rt.AttachTurnCancel(sid, turnID, cancel)
	runRecord := protocol.TurnRun{TurnID: turnID, SessionID: sid, Status: protocol.TurnRunRunning, CreatedAt: time.Now().UTC()}
	title := []rune(prompt)
	_, persistErr := s.rt.EnsureSession(ctx, sid, string(title[:min(len(title), 60)]), "", "")
	if recovering {
		runRecord = job.Run
	} else if persistErr == nil {
		job.Run = runRecord
		job.Mode = s.rt.Policy.SessionMode(sid)
		job.Provider, job.Model = s.rt.Engine.SessionModel(sid)
		persistErr = s.persistJob(ctx, job)
	}
	if err := persistErr; err != nil {
		defer release()
		s.rt.FinishTurn(sid, turnID)
		broker.ClearTurnLocked()
		broker.Unlock()
		if errors.Is(err, store.ErrJobBusy) {
			return protocol.TurnTrace{}, 409, err
		}
		msg, _ := s.rt.Redactor.RedactString(err.Error())
		s.logger.Error("persist accepted run", "session_id", sid, "turn_id", turnID, "error", msg)
		return protocol.TurnTrace{}, http.StatusInternalServerError, fmt.Errorf("could not persist the run")
	}

	if job.FromQueue {
		payload := s.rt.QueueUpdatePayload(s.lifetime, sid)
		payload["promoted_id"] = turnID
		broker.PublishLocked(protocol.Event{SessionID: sid, Type: protocol.EventQueueUpdate, Payload: payload})
	}
	broker.Unlock()
	approvalHook, askHook := s.interactionHooks(sid, turnID, broker)
	execute := func(owner string) (protocol.TurnTrace, error) {
		s.metrics.active.Add(1)
		defer s.metrics.active.Add(-1)
		s.logTurn(job, "turn started")
		var done protocol.Event
		trace, err := s.rt.RunTurn(runCtx, engine.TurnInput{
			SessionID:    sid,
			TurnID:       turnID,
			OutputSchema: job.Schema, Prompt: prompt, Images: job.Images, Model: job.Model, ExpectedProvider: job.Provider, ApprovalMode: job.Mode,
			ObserveRequest: s.observeRequest,
			ApprovalHook:   approvalHook,
			AskHook:        askHook,
		}, func(ev protocol.Event) {
			// Publish interaction events from the hooks after their reply channels exist.
			switch ev.Type {
			case protocol.EventApprovalRequired, protocol.EventApprovalResolved:
			case protocol.EventDone:
				done = ev
			default:
				broker.publish(ev)
			}
		})
		if done.Type == "" {
			done = protocol.Event{
				SessionID: sid, TurnID: turnID, Type: protocol.EventDone,
				Payload: map[string]any{"stop_reason": "error", "trace_persisted": false},
			}
			if runCtx.Err() != nil {
				done.Payload["stop_reason"] = "cancelled"
			}
			if err != nil {
				msg, _ := s.rt.Redactor.RedactString(err.Error())
				done.Payload["error"] = msg
			}
		}
		s.observeTools(trace.Tools)
		runRecord.Status = protocol.TurnRunFinished
		reason, _ := done.Payload["stop_reason"].(string)
		runRecord.StopReason = protocol.StopReason(reason)
		runRecord.FinishedAt = time.Now().UTC()
		saveCtx, stop := context.WithTimeout(context.WithoutCancel(runCtx), 5*time.Second)
		var saveErr error
		if s.jobs != nil {
			saveErr = s.jobs.FinishJob(saveCtx, runRecord, owner)
		} else {
			saveErr = s.rt.Store.SaveTurnRun(saveCtx, runRecord)
		}
		stop()
		done.Payload["run_persisted"] = saveErr == nil
		s.logTurn(job, "turn finished", "stop_reason", runRecord.StopReason, "persisted", saveErr == nil)
		if saveErr != nil {
			msg, _ := s.rt.Redactor.RedactString(saveErr.Error())
			s.logger.Error("persist terminal run", "session_id", sid, "turn_id", turnID, "error", msg)
			if err == nil {
				err = fmt.Errorf("could not persist the terminal run")
			}
		}
		broker.Lock()
		broker.ClearTurnLocked()
		s.rt.FinishTurn(sid, turnID)
		broker.PublishLocked(done)
		if saveErr == nil && s.lifetime.Err() == nil {
			s.advanceLocked(broker, sid, err == nil && runCtx.Err() == nil)
		} else {
			broker.Unlock()
		}
		return trace, err
	}

	run := func() (protocol.TurnTrace, error) {
		defer release()
		defer s.rt.FinishTurn(sid, turnID)
		select {
		case s.workers <- struct{}{}:
			defer func() { <-s.workers }()
		case <-runCtx.Done():
		}
		trace, err := s.worker(runCtx, job, cancel, execute)
		if err != nil {
			broker.Lock()
			if broker.ActiveTurnLocked() == turnID {
				broker.ClearTurnLocked()
			}
			broker.Unlock()
		}
		return trace, err
	}
	if wait {
		trace, err := run()
		if err != nil {
			return trace, http.StatusInternalServerError, err
		}
		return trace, http.StatusOK, nil
	}

	go func() {
		_, _ = run()
	}()
	return protocol.TurnTrace{SessionID: sid, TurnID: turnID}, http.StatusAccepted, nil
}

func jobRequestDigest(prompt, schema string, images []protocol.ImageAttachment) string {
	return digest(protocol.MarshalJSONString(struct {
		Prompt string                     `json:"prompt"`
		Schema string                     `json:"schema"`
		Images []protocol.ImageAttachment `json:"images"`
	}{Prompt: prompt, Schema: schema, Images: images}))
}

func (s *Server) interactionHooks(sid, turnID string, broker *sessionBroker) (protocol.ApprovalHook, protocol.AskHook) {
	approvalHook := protocol.ApprovalHookFunc(func(aCtx context.Context, req protocol.ApprovalRequest) (decision protocol.ApprovalDecision, err error) {
		ch := make(chan protocol.ApprovalDecision)
		s.approvalsMu.Lock()
		s.approvals[req.ID] = pendingReply[protocol.ApprovalDecision]{sid, ch, aCtx.Done()}
		s.approvalsMu.Unlock()
		broker.publishPending(req.ID, protocol.Event{
			SessionID: sid,
			TurnID:    req.TurnID,
			Type:      protocol.EventApprovalRequired,
			Payload: s.rt.Redactor.RedactMap(map[string]any{
				"approval_id": req.ID, "tool_name": req.ToolName, "risk_level": req.RiskLevel,
				"summary": req.Summary, "diff": req.Diff, "args": req.Args,
			}),
		})
		defer func() {
			s.approvalsMu.Lock()
			delete(s.approvals, req.ID)
			s.approvalsMu.Unlock()
			broker.resolvePending(req.ID, protocol.Event{
				SessionID: sid, TurnID: req.TurnID, Type: protocol.EventApprovalResolved,
				Payload: map[string]any{"approval_id": req.ID, "approved": err == nil && decision.Approved, "always": decision.AlwaysAllow},
			})
		}()
		select {
		case <-aCtx.Done():
			return protocol.ApprovalDecision{Approved: false, Reason: "timeout/cancelled"}, aCtx.Err()
		case dec := <-ch:
			return dec, nil
		}
	})

	askHook := protocol.AskHookFunc(func(aCtx context.Context, req protocol.AskRequest) (protocol.AskResponse, error) {
		ch := make(chan protocol.AskResponse)
		s.asksMu.Lock()
		s.asks[req.ID] = pendingReply[protocol.AskResponse]{sid, ch, aCtx.Done()}
		s.asksMu.Unlock()
		defer func() {
			s.asksMu.Lock()
			delete(s.asks, req.ID)
			s.asksMu.Unlock()
			broker.resolvePending(req.ID, protocol.Event{
				SessionID: sid, TurnID: turnID, Type: protocol.EventAskResolved, Payload: map[string]any{"ask_id": req.ID},
			})
		}()
		broker.publishPending(req.ID, protocol.Event{
			SessionID: sid,
			TurnID:    turnID, Type: protocol.EventAskRequired,
			Payload: s.rt.Redactor.RedactMap(map[string]any{
				"ask_id":      req.ID,
				"question":    req.Question,
				"options":     req.Options,
				"multiple":    req.Multiple,
				"allow_other": req.AllowOther,
				"questions":   req.Questions,
			}),
		})
		select {
		case <-aCtx.Done():
			return protocol.AskResponse{Cancelled: true}, aCtx.Err()
		case ans := <-ch:
			return ans, nil
		}
	})

	return approvalHook, askHook
}
