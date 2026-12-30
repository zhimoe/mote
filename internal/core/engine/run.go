package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/llm"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
)

func (e *Engine) logPersistenceFailure(operation, sid, tid string, err error) {
	msg := err.Error()
	if e.redactor != nil {
		msg, _ = e.redactor.RedactString(msg)
	}
	slog.Error("session persistence failed", "operation", operation, "session_id", sid, "turn_id", tid, "error", msg)
}

// deriveSessionTitle condenses the first prompt into a short single-line title.
func deriveSessionTitle(prompt string) string {
	flat := strings.Join(strings.Fields(prompt), " ")
	if flat == "" {
		return ""
	}
	const maxRunes = 60
	runes := []rune(flat)
	if len(runes) <= maxRunes {
		return flat
	}
	return strings.TrimSpace(string(runes[:maxRunes])) + "…"
}

// isGenericSessionTitle reports whether title is a placeholder assigned before
// any user prompt was available.
func isGenericSessionTitle(title string) bool {
	switch strings.ToLower(strings.TrimSpace(title)) {
	case "", "cli session", "new session", "new chat", "untitled", "(untitled)":
		return true
	}
	return false
}

// RunTurn executes a full streaming agent turn (LLM calls + tool execution + compaction + tracing).
func (e *Engine) RunTurn(ctx context.Context, in TurnInput, emit func(protocol.Event)) (protocol.TurnTrace, error) {
	e.mu.RLock()
	choice := ModelChoice{Provider: e.provider, Name: e.providerName, Model: e.model}
	if c, ok := e.sessions[in.SessionID]; ok {
		choice = c
	} else if parent := CurrentTurn(ctx); parent != nil {
		choice = parent.ModelChoice
	}
	choice.Model = cmp.Or(in.Model, choice.Model)
	prof, hasProfile := e.cfg.Profiles[choice.Name]
	if hasProfile && choice.ThinkingLevel != "" {
		kind := prof.Provider
		if kind == "" {
			kind = config.ProviderType(choice.Name)
		}
		prof.ReasoningEffort = config.ClampThinkingLevel(kind, choice.Model, choice.ThinkingLevel)
	}
	prov, provName, model := choice.Provider, choice.Name, choice.Model
	stablePrompt := e.systemPrompt
	sysDynamic := e.systemDynamic
	logicalWS := e.logicalWorkspace
	e.mu.RUnlock()

	if in.ExpectedProvider != "" && provName != in.ExpectedProvider {
		return protocol.TurnTrace{}, fmt.Errorf("queued provider is no longer active")
	}
	if prov == nil {
		if choice.Name != "" {
			return protocol.TurnTrace{}, fmt.Errorf("no API key configured for provider %q (run `mote login`)", choice.Name)
		}
		return protocol.TurnTrace{}, fmt.Errorf("no LLM provider configured (run `mote login` or set API key)")
	}

	// Atomically claim the session before reading branch state or appending messages.
	schema, err := ResolveSchema(in.OutputSchema)
	if err != nil {
		return protocol.TurnTrace{}, err
	}
	sessID := strings.TrimSpace(in.SessionID)
	if sessID == "" {
		sessID = uuid.New().String()
	}
	if in.Registry != nil {
		ctx = context.WithValue(ctx, registryKey{}, in.Registry)
	}
	if in.ToolWorkspace != "" {
		if logicalWS != "" && logicalWS != e.cfg.Workspace {
			stablePrompt = strings.ReplaceAll(stablePrompt, logicalWS, in.ToolWorkspace)
			sysDynamic = strings.ReplaceAll(sysDynamic, logicalWS, in.ToolWorkspace)
		}
		stablePrompt = strings.ReplaceAll(stablePrompt, e.cfg.Workspace, in.ToolWorkspace)
		sysDynamic = strings.ReplaceAll(sysDynamic, e.cfg.Workspace, in.ToolWorkspace)
	}
	timeoutSec := in.TimeoutSec
	if timeoutSec == 0 {
		timeoutSec = e.cfg.Agent.TurnTimeoutSec
	}
	scopedCtx := tools.WithScope(ctx, sessID, in.AllowedTools)
	scopedCtx = tools.WithInteractiveAsk(scopedCtx, in.AskHook != nil)
	scopedCtx = tools.WithFileStateCache(scopedCtx, e.FileState(sessID))
	var (
		turnCtx context.Context
		cancel  context.CancelFunc
	)
	if timeoutSec > 0 {
		turnCtx, cancel = context.WithTimeoutCause(
			scopedCtx,
			time.Duration(timeoutSec)*time.Second,
			&turnTimeoutError{timeoutSec: timeoutSec},
		)
	} else {
		turnCtx, cancel = context.WithCancel(scopedCtx)
	}

	e.activeMu.Lock()
	if _, busy := e.cancels[sessID]; busy {
		e.activeMu.Unlock()
		cancel()
		return protocol.TurnTrace{SessionID: sessID}, fmt.Errorf("%w: %s", ErrSessionBusy, sessID)
	}
	e.cancels[sessID] = cancel
	e.activeMu.Unlock()
	defer func() {
		cancel()
		e.activeMu.Lock()
		delete(e.cancels, sessID)
		e.activeMu.Unlock()
	}()

	title := deriveSessionTitle(in.Prompt)
	turnCtx = tools.WithTurnScope(turnCtx)
	turnID := in.TurnID
	if turnID == "" {
		turnID = uuid.New().String()
	}
	e.activeMu.Lock()
	e.turnIDs[sessID] = turnID
	e.activeMu.Unlock()
	defer func() {
		e.activeMu.Lock()
		if e.turnIDs[sessID] == turnID {
			delete(e.turnIDs, sessID)
		}
		e.activeMu.Unlock()
	}()
	started := time.Now().UTC()
	trace := protocol.TurnTrace{
		TurnID:    turnID,
		SessionID: sessID,
		Provider:  provName,
		Model:     model,
		UserInput: in.Prompt,
		StartedAt: started,
	}

	sess, err := e.EnsureSession(turnCtx, sessID, title, "", "")
	if err != nil {
		// Delegation publishes a child session before starting the turn. A stop
		// can race the initial SQLite read, before event handlers are attached.
		if in.Depth > 0 && turnCtx.Err() != nil {
			return e.finishTurn(turnCtx, trace, nil, err)
		}
		return protocol.TurnTrace{SessionID: sessID}, err
	}
	// Sessions created before their first prompt (by the TUI, desktop host, or
	// SDK) start with a generic title. Derive a readable one from the first
	// user message instead of waiting for an external title request.
	if isGenericSessionTitle(sess.Title) && strings.TrimSpace(sess.HeadEventID) == "" && title != "" && title != sess.Title {
		sess.Title = title
		sess.UpdatedAt = time.Now().UTC()
		if err := e.store.UpdateSession(turnCtx, sess); err != nil {
			e.logPersistenceFailure("update_title", sess.ID, trace.TurnID, err)
		}
	}
	send := func(evType protocol.EventType, payload map[string]any) {
		if emit == nil {
			return
		}
		if e.redactor != nil {
			payload = e.redactor.RedactMap(payload)
		}
		emit(protocol.Event{
			Seq:       e.seq.Add(1),
			ID:        uuid.New().String(),
			SessionID: sess.ID,
			TurnID:    turnID,
			Timestamp: time.Now().UTC(),
			Type:      evType,
			Payload:   payload,
		})
	}

	state := &TurnState{ID: turnID, ModelChoice: choice, Send: send, usage: &trace.Usage, Mode: e.policy.SessionMode(sessID)}
	e.activeMu.Lock()
	e.activeStates[sessID] = state
	e.activeMu.Unlock()
	defer func() {
		e.activeMu.Lock()
		if e.activeStates[sessID] == state {
			delete(e.activeStates, sessID)
		}
		e.activeMu.Unlock()
	}()
	if in.ApprovalMode != "" {
		mode, err := config.ParsePermissionMode(in.ApprovalMode)
		if err != nil {
			return protocol.TurnTrace{SessionID: sess.ID}, err
		}
		in.ApprovalMode = mode
	}
	if !config.IsReadOnlyMode(state.Mode) && in.ApprovalMode != "" {
		state.Mode = in.ApprovalMode
	}
	if parent := CurrentTurn(ctx); parent != nil {
		state.Mode = clampPermissionMode(state.Mode, parent.Mode)
		state.budget = parent.budget
	} else if shared, ok := ctx.Value(budgetKey{}).(*TurnBudget); ok {
		state.budget = shared
	} else {
		maxCost := e.cfg.Agent.MaxCostUSD
		if in.MaxCostUSD > 0 {
			maxCost = in.MaxCostUSD
		}
		state.budget = newTurnBudget(maxCost, cmp.Or(e.cfg.Agent.MaxParallelAgents, 4))
	}
	turnCtx = context.WithValue(turnCtx, stateKey{}, state)
	if state.Mode == "plan" || in.AskHook != nil || (emit != nil && !in.NoBackground) {
		e.turnRegistry(turnCtx).ActivateTurn(turnCtx, "update_plan")
	}
	if in.AskHook != nil {
		e.turnRegistry(turnCtx).ActivateTurn(turnCtx, "ask_question")
		e.turnRegistry(turnCtx).ActivateTurn(turnCtx, "memory")
		e.turnRegistry(turnCtx).ActivateTurn(turnCtx, "search_sessions")
		e.turnRegistry(turnCtx).ActivateTurn(turnCtx, "codemode")
	}
	if in.Depth < e.cfg.Agent.MaxSubagentDepth {
		e.turnRegistry(turnCtx).ActivateTurn(turnCtx, "spawn_agent")
	}
	for _, name := range in.ActivateTools {
		if name == "spawn_agent" && in.Depth >= e.cfg.Agent.MaxSubagentDepth {
			continue
		}
		e.turnRegistry(turnCtx).ActivateTurn(turnCtx, name)
	}
	userMessageID := uuid.New().String()
	if e.plugins != nil {
		data := map[string]any{"session_id": sess.ID, "turn_id": turnID}
		e.plugins.RunHooks(turnCtx, "turn_start", data)
		defer func() { e.plugins.RunHooks(context.WithoutCancel(turnCtx), "turn_end", data) }()
		if in.Depth > 0 {
			e.plugins.RunHooks(turnCtx, "subagent_start", data)
			defer func() { e.plugins.RunHooks(context.WithoutCancel(turnCtx), "subagent_stop", data) }()
		}
	}
	send(protocol.EventTurnStart, map[string]any{
		"user_message_id": userMessageID,
		"provider":        provName,
		"model":           model,
	})

	if e.plugins != nil {
		if blocked, reason := e.plugins.RunHooks(turnCtx, "user_prompt", map[string]any{
			"session_id": sess.ID,
			"prompt":     in.Prompt,
		}); blocked {
			err := fmt.Errorf("prompt blocked by plugin: %s", reason)
			return e.finishTurn(turnCtx, trace, send, err)
		}
	}

	// Append user message to session tree (scrubbing known secrets before persistence).
	userMsg := protocol.Message{
		ID:        userMessageID,
		ParentID:  sess.HeadEventID,
		SessionID: sess.ID,
		Role:      protocol.RoleUser,
		Content:   in.Prompt,
		Images:    in.Images,
		Metadata:  in.Metadata,
		CreatedAt: time.Now().UTC(),
	}
	if err := e.store.AppendMessage(turnCtx, e.redactMessageForStore(userMsg)); err != nil {
		return e.finishTurn(turnCtx, trace, send, err)
	}
	e.clearRedoStack(sess.ID)
	headID := userMsg.ID

	buildSystemForStep := func() string {
		var dynamicParts []string
		if sysDynamic != "" {
			dynamicParts = append(dynamicParts, sysDynamic)
		}
		if deferredNames := e.turnRegistry(turnCtx).AvailableDeferredNames(turnCtx); len(deferredNames) > 0 {
			dynamicParts = append(dynamicParts, "<available_deferred_tools>\n"+strings.Join(deferredNames, ", ")+"\n</available_deferred_tools>")
		}
		if in.SystemExtra != "" {
			dynamicParts = append(dynamicParts, in.SystemExtra)
		}
		if block := runtimePromptBlock(provName, model, state.Mode, e.cfg.Sandbox.Mode, in.ReadOnly); block != "" {
			dynamicParts = append(dynamicParts, block)
		}
		if bgList := e.drainNotifications(sess.ID); len(bgList) > 0 {
			dynamicParts = append(dynamicParts, "<background_notifications>\n"+strings.Join(bgList, "\n")+"\n</background_notifications>")
		}
		if schema != nil {
			dynamicParts = append(dynamicParts, "Return only valid JSON matching this schema in the final answer:\n"+in.OutputSchema)
		}
		if len(dynamicParts) == 0 {
			return stablePrompt
		}
		reminder := "<system-reminder>\n" + strings.Join(dynamicParts, "\n\n") + "\n</system-reminder>"
		if stablePrompt == "" {
			return reminder
		}
		return stablePrompt + "\n\n" + reminder
	}
	stableSpecs := e.turnRegistry(turnCtx).StableSpecsFor(turnCtx)
	validOutput := schema == nil
	var correction []protocol.Message
	var toolCorrection []protocol.Message
	var continuation []protocol.Message
	var loopNudge []protocol.Message
	invalidToolRetries := 0
	// Zero max_turns and turn_timeout_sec mean unlimited (matching other agent
	// CLIs): compaction, loop detection, stream idle timeouts, and optional
	// turn_timeout_sec / cost budgets bound execution.
	maxTurns := in.MaxTurns
	if maxTurns == 0 {
		maxTurns = e.cfg.Agent.MaxTurns
	}
	if maxTurns < 0 {
		maxTurns = 0
	}
	var recent [][32]byte
	errFingerprints := map[string]int{}
	hotEdits := map[string]int{}
	semanticNudgeSent := false
	var previousInput int
	tokenScale := 1.0
	continuations := 0
	stopHookContinuations := 0
	boostApplied := false
	requestMaxTokensBoost := 0
	maxContinuations := e.cfg.Agent.MaxOutputContinuations
	maxCompactFailures := cmp.Or(e.cfg.Agent.CompactMaxFailures, 3)

	recordTransition := func(step int, reason, detail string, notify bool) {
		trace.Transitions = append(trace.Transitions, protocol.TurnTransition{Step: step, Reason: reason, Detail: detail})
		if notify {
			msg := detail
			if msg == "" {
				msg = reason
			}
			send(protocol.EventNotice, map[string]any{"kind": "transition", "reason": reason, "message": msg})
		}
	}
	// Prefix digest covers the stable system prompt and stable tool schema
	// prefix (without per-turn activated deferred tools).
	{
		h := sha256.New()
		h.Write([]byte(stablePrompt))
		h.Write([]byte{0})
		h.Write([]byte(protocol.MarshalJSONString(stableSpecs)))
		trace.PrefixDigest = fmt.Sprintf("%x", h.Sum(nil))
	}

	overflowStage := 0
	for step := 1; maxTurns == 0 || step <= maxTurns; step++ {
		trace.Steps = step
		if turnCtx.Err() != nil {
			if timeoutErr, ok := errors.AsType[*turnTimeoutError](context.Cause(turnCtx)); ok {
				return e.finishTurn(turnCtx, trace, send, timeoutErr)
			}
			trace.StopReason = "cancelled"
			trace.Error = turnCtx.Err().Error()
			break
		}

		// Inject any queued mid-turn steer messages.
		var pending []protocol.Message
		if q, ok := e.store.(store.SteerQueue); ok {
			pending, err = q.PendingSteers(turnCtx, sess.ID)
			if err != nil {
				return e.finishTurn(turnCtx, trace, send, err)
			}
		} else {
			for _, item := range e.drainSteer(sess.ID) {
				pending = append(pending, protocol.Message{ID: item.ID, Content: item.Text})
			}
		}
		for _, item := range pending {
			steerText := item.Content
			sm := protocol.Message{ID: item.ID,
				ParentID:  headID,
				SessionID: sess.ID,
				Role:      protocol.RoleUser,
				Content:   "[User Steer] " + steerText,
				Kind:      "steer",
				CreatedAt: time.Now().UTC(),
			}
			if err := e.store.AppendMessage(turnCtx, sm); err != nil {
				return e.finishTurn(turnCtx, trace, send, err)
			}
			headID = sm.ID
			send(protocol.EventSteerInjected, map[string]any{"text": steerText, "id": item.ID})
		}

		history, err := e.buildContextMessages(turnCtx, sess.ID, headID)
		if err != nil {
			return e.finishTurn(turnCtx, trace, send, err)
		}
		history = e.pruneToolResults(turnCtx, sess.ID, history)

		// Auto-compaction if estimated tokens exceed threshold.
		sysPrompt := buildSystemForStep()
		specs := e.turnRegistry(turnCtx).SpecsFor(turnCtx)
		estimate := estimateTokens(history) + estimateTextTokens(sysPrompt) + estimateTextTokens(protocol.MarshalJSONString(specs))
		calibrated := int(float64(estimate) * tokenScale)
		if compactThreshold := e.effectiveCompactThreshold(sess.ID); compactThreshold > 0 && max(calibrated, previousInput) > compactThreshold {
			newHead, cErr := e.compact(turnCtx, sess.ID, send, "auto")
			if cErr != nil {
				recordTransition(step, "compact_failed", cErr.Error(), true)
				if e.compactFailureCount(sess.ID) >= maxCompactFailures {
					recordTransition(step, "compact_limit_reached", cErr.Error(), true)
					return e.finishTurn(turnCtx, trace, send, fmt.Errorf("context compaction failed %d times: %w", maxCompactFailures, cErr))
				}
			} else {
				previousInput = 0
				tokenScale = 1.0
				if newHead != "" && newHead != headID {
					headID = newHead
					history, err = e.buildContextMessages(turnCtx, sess.ID, headID)
					if err != nil {
						return e.finishTurn(turnCtx, trace, send, err)
					}
					history = e.pruneToolResults(turnCtx, sess.ID, history)
				}
			}
		}

		if state.Exhausted() {
			trace.StopReason = "cost_limit"
			break
		}
		msgs := history
		if len(correction) > 0 {
			msgs = append(msgs, correction...)
		} else if len(toolCorrection) > 0 {
			msgs = append(msgs, toolCorrection...)
		} else if len(continuation) > 0 {
			msgs = append(msgs, continuation...)
		} else if len(loopNudge) > 0 {
			msgs = append(msgs, loopNudge...)
		}
		// On a multi-step subagent's final allowed step (or once its 210s soft
		// wall-clock wrap-up budget is reached), disable tools and force a
		// complete synthesis of all evidence gathered so far rather than
		// discarding exploration results or letting a straggler stall the parent.
		const subagentSoftWrapDuration = 210 * time.Second
		subagentTimeWrap := sess.AgentProfile != "" && step > 1 && time.Since(started) >= subagentSoftWrapDuration
		finalSubagentWrapUp := sess.AgentProfile != "" && maxTurns > 1 && (step == maxTurns || subagentTimeWrap)
		if finalSubagentWrapUp && len(correction) == 0 && len(toolCorrection) == 0 && len(continuation) == 0 {
			msgs = append(slices.Clone(msgs), protocol.Message{
				Role:    protocol.RoleUser,
				Content: "<system-reminder>You have reached the final step limit for this subagent task. Tools are now disabled. Synthesize all concrete evidence, file:line citations, and findings you have gathered so far into a complete, structured final report now.</system-reminder>",
			})
			detail := fmt.Sprintf("reached final step %d/%d; forcing tool-free summary", step, maxTurns)
			if subagentTimeWrap && step < maxTurns {
				detail = fmt.Sprintf("reached soft wrap-up budget (%s) at step %d/%d; forcing tool-free summary", subagentSoftWrapDuration, step, maxTurns)
			}
			recordTransition(step, "subagent_final_summary", detail, false)
		}
		req := llm.Request{
			OutputSchema:    in.OutputSchema,
			Model:           model,
			System:          sysPrompt,
			SystemStable:    stablePrompt,
			PromptCacheKey:  sess.ID,
			StableToolCount: len(stableSpecs),
			Messages:        msgs,
			Tools:           specs,
		}
		if correction != nil || finalSubagentWrapUp {
			req.Tools = nil
		}
		if hasProfile {
			req.MaxTokens = prof.MaxTokens + requestMaxTokensBoost
			req.Temperature = prof.Temperature
			req.ReasoningEffort = prof.ReasoningEffort
			req.ThinkingBudget = prof.ThinkingBudget
		} else if choice.ThinkingLevel != "" && choice.ThinkingLevel != "off" {
			req.ReasoningEffort = choice.ThinkingLevel
		}

		text, thinking := e.redactor.Stream(), e.redactor.Stream()
		var partialText, partialThinking strings.Builder
		emitText := func(kind protocol.EventType, chunk string) {
			if chunk != "" {
				send(kind, protocol.TextPayload(chunk))
			}
		}
		requestStart := time.Now()
		resp, err := state.budget.stream(turnCtx, prov, req, func(d llm.Delta) {
			if d.ResetThinking {
				thinking = e.redactor.Stream()
				partialThinking.Reset()
				return
			}
			if trace.TimeToFirstTokenMS == 0 && (d.Text != "" || d.Thinking != "") {
				trace.TimeToFirstTokenMS = max(time.Since(started).Milliseconds(), 1)
			}
			tChunk := thinking.Push(d.Thinking)
			if tChunk != "" {
				partialThinking.WriteString(tChunk)
			}
			emitText(protocol.EventThinkingDelta, tChunk)
			if schema == nil {
				chunk := text.Push(d.Text)
				if chunk != "" {
					partialText.WriteString(chunk)
				}
				emitText(protocol.EventTextDelta, chunk)
			}
		})
		trace.ModelRounds++
		trace.ModelDurationMS += time.Since(requestStart).Milliseconds()
		if err == nil {
			e.touchSessionActivity(sess.ID)
		}
		if in.ObserveRequest != nil && !errors.Is(err, errCostLimit) {
			in.ObserveRequest(provName, model, time.Since(requestStart), resp.Usage)
		}
		if chunk := thinking.Flush(); chunk != "" {
			partialThinking.WriteString(chunk)
			emitText(protocol.EventThinkingDelta, chunk)
		}
		if chunk := text.Flush(); chunk != "" {
			partialText.WriteString(chunk)
			emitText(protocol.EventTextDelta, chunk)
		}
		if errors.Is(err, errCostLimit) {
			trace.StopReason = "cost_limit"
			break
		}
		if err != nil {
			trace.Usage.Add(resp.Usage)
			// The cancelled turn context cannot persist a partial response. Bound the independent write.
			if turnCtx.Err() != nil && (partialText.Len() > 0 || partialThinking.Len() > 0) {
				partial := protocol.Message{
					ID:        uuid.New().String(),
					ParentID:  headID,
					SessionID: sess.ID,
					Role:      protocol.RoleAssistant,
					Content:   partialText.String(),
					Thinking:  partialThinking.String(),
					CreatedAt: time.Now().UTC(),
				}
				persistCtx, stopPersist := context.WithTimeout(context.WithoutCancel(turnCtx), 5*time.Second)
				persistErr := e.store.AppendMessage(persistCtx, partial)
				stopPersist()
				if persistErr != nil {
					e.logPersistenceFailure("append_partial", sess.ID, trace.TurnID, persistErr)
				} else {
					headID = partial.ID
				}
			}
			// Recover from malformed/truncated streamed tool arguments without killing the turn.
			if toolErr, ok := errors.AsType[*llm.InvalidToolArgsError](err); ok && invalidToolRetries < 3 && !state.Exhausted() && turnCtx.Err() == nil {
				invalidToolRetries++
				if isTruncatedToolArgsErr(toolErr) {
					if !boostApplied && e.cfg.Agent.MaxOutputTokensBoost > 0 && hasProfile && prof.MaxTokens > 0 {
						boostApplied = true
						requestMaxTokensBoost = min(e.cfg.Agent.MaxOutputTokensBoost, 32768)
					}
					recordTransition(step, "truncated_tool_args_retry", toolErr.Error(), true)
					toolCorrection = []protocol.Message{{
						Role:    protocol.RoleUser,
						Content: fmt.Sprintf("Your previous tool call arguments were truncated before completing valid JSON (%s). Re-issue the change in smaller chunks (for example edit_file/apply_patch or split writes) instead of emitting a single huge tool call.", toolErr.Error()),
					}}
				} else {
					recordTransition(step, "invalid_tool_args_retry", toolErr.Error(), true)
					toolCorrection = []protocol.Message{{
						Role:    protocol.RoleUser,
						Content: fmt.Sprintf("Your previous tool call failed JSON argument decoding (%s). Re-issue the tool call with a valid JSON object for arguments, or respond directly if you are done.", toolErr.Error()),
					}}
				}
				step--
				continue
			}
			// 3-level progressive context overflow recovery ladder:
			//   L1: zero-LLM-cost aggressive tool output pruning
			//   L2: standard structured compaction
			//   L3: halved-input fallback compaction if L2 itself overflows
			if apiErr, ok := errors.AsType[*llm.APIError](err); ok && overflowStage < 3 && apiErr.Kind == llm.ErrKindContextOverflow {
				if overflowStage == 0 {
					overflowStage = 1
					if _, freed := e.pruneToolResultsAggressive(turnCtx, sess.ID, history, 2); freed > 0 {
						recordTransition(step, "overflow_prune_retry", fmt.Sprintf("aggressively pruned %d bytes of older tool outputs after context overflow", freed), true)
						previousInput = 0
						tokenScale = 1.0
						step--
						continue
					}
				}
				if overflowStage <= 1 {
					overflowStage = 2
					newHead, cErr := e.compact(turnCtx, sess.ID, send, "overflow")
					if cErr == nil {
						if newHead != "" && newHead != headID {
							recordTransition(step, "overflow_compact_retry", "compacted after context overflow", true)
							headID = newHead
							previousInput = 0
							tokenScale = 1.0
							step--
							continue
						}
					} else {
						recordTransition(step, "compact_failed", cErr.Error(), true)
						if e.compactFailureCount(sess.ID) >= maxCompactFailures {
							recordTransition(step, "compact_limit_reached", cErr.Error(), true)
							return e.finishTurn(turnCtx, trace, send, fmt.Errorf("context compaction failed %d times: %w", maxCompactFailures, cErr))
						}
						// L3: if the summarizer itself hit context overflow, retry once with halved input budget.
						if sumAPI, ok := errors.AsType[*llm.APIError](cErr); ok && (sumAPI.Kind == llm.ErrKindContextOverflow || sumAPI.Kind == llm.ErrKindBadRequest) {
							overflowStage = 3
							halved := max(8000, cmp.Or(e.cfg.Agent.CompactInputChars, 48000)/2)
							if hHead, hErr := e.compactWithInputLimit(turnCtx, sess.ID, send, "overflow_halved", halved); hErr == nil {
								recordTransition(step, "overflow_compact_halved_retry", fmt.Sprintf("compacted with halved transcript limit (%d chars)", halved), true)
								if hHead != "" && hHead != headID {
									headID = hHead
									previousInput = 0
									tokenScale = 1.0
									step--
									continue
								}
							} else {
								recordTransition(step, "compact_failed", hErr.Error(), true)
								if e.compactFailureCount(sess.ID) >= maxCompactFailures {
									recordTransition(step, "compact_limit_reached", hErr.Error(), true)
									return e.finishTurn(turnCtx, trace, send, fmt.Errorf("context compaction failed %d times: %w", maxCompactFailures, hErr))
								}
							}
						}
					}
				}
			}
			// A boosted max_tokens request may be rejected by smaller model
			// limits; fall back once to the configured output budget.
			if requestMaxTokensBoost > 0 && turnCtx.Err() == nil && !state.Exhausted() {
				requestMaxTokensBoost = 0
				boostApplied = true
				recordTransition(step, "max_output_limit_fallback", err.Error(), true)
				step--
				continue
			}
			return e.finishTurn(turnCtx, trace, send, err)
		}
		toolCorrection = nil
		continuation = nil
		loopNudge = nil
		overflowStage = 0

		previousInput = resp.Usage.InputTokens
		if resp.Usage.InputTokens > 0 && estimate > 0 {
			observed := float64(resp.Usage.InputTokens) / float64(estimate)
			if observed < 0.5 {
				observed = 0.5
			} else if observed > 2 {
				observed = 2
			}
			if tokenScale == 1.0 {
				tokenScale = observed
			} else {
				tokenScale = 0.5*tokenScale + 0.5*observed
			}
			if tokenScale < 0.5 {
				tokenScale = 0.5
			} else if tokenScale > 2 {
				tokenScale = 2
			}
		}
		trace.Usage.Add(resp.Usage)
		send(protocol.EventUsage, protocol.UsagePayload(resp.Usage, trace.Usage.CostUSD))

		if schema != nil && len(resp.ToolCalls) == 0 {
			if err := validateOutput(schema, resp.Text); err != nil {
				if correction != nil || state.Exhausted() {
					return e.finishTurn(turnCtx, trace, send, err)
				}
				correction = []protocol.Message{{Role: protocol.RoleAssistant, Content: resp.Text}, {Role: protocol.RoleUser, Content: "Correct the JSON and return only the result. Validation error: " + err.Error()}}
				step--
				continue
			}
			validOutput = true
			outText := resp.Text
			if e.redactor != nil {
				outText, _ = e.redactor.RedactString(outText)
			}
			send(protocol.EventTextDelta, protocol.TextPayload(outText))
		}
		rawStop := cmp.Or(resp.StopReason, "end_turn")
		truncated := rawStop == "length" || rawStop == "max_tokens"
		emptyPartial := len(resp.ToolCalls) == 0 && strings.TrimSpace(resp.Text) == ""
		shouldContinue := truncated && len(resp.ToolCalls) == 0 && schema == nil && continuations < maxContinuations && !state.Exhausted()
		// Persist assistant message unless this was a reasoning-only truncation
		// that will be retried without an empty assistant turn. Persisting an
		// empty assistant message before a continuation confuses DeepSeek
		// reasoning replay and pollutes the transcript.
		if !shouldContinue || !emptyPartial {
			asstMsg := protocol.Message{
				ID:        uuid.New().String(),
				ParentID:  headID,
				SessionID: sess.ID,
				Role:      protocol.RoleAssistant,
				Content:   resp.Text,
				Thinking:  resp.Thinking, Metadata: resp.Metadata,
				ToolCalls: resp.ToolCalls,
				CreatedAt: time.Now().UTC(),
			}
			if err := e.store.AppendMessage(turnCtx, e.redactMessageForStore(asstMsg)); err != nil {
				return e.finishTurn(turnCtx, trace, send, err)
			}
			headID = asstMsg.ID
		}

		if len(resp.ToolCalls) == 0 {
			if shouldContinue {
				reason := "max_output_continuation"
				if !boostApplied && e.cfg.Agent.MaxOutputTokensBoost > 0 && hasProfile && prof.MaxTokens > 0 {
					boostApplied = true
					requestMaxTokensBoost = e.cfg.Agent.MaxOutputTokensBoost
					if requestMaxTokensBoost > 32768 {
						requestMaxTokensBoost = 32768
					}
					reason = "max_output_limit_upgrade"
				}
				continuations++
				recordTransition(step, reason, fmt.Sprintf("output truncated (%s); continuation %d/%d", rawStop, continuations, maxContinuations), true)
				if emptyPartial {
					continuation = []protocol.Message{{
						Role:    protocol.RoleUser,
						Content: "Your previous response hit the output token limit before producing a final answer. Continue the task now; keep reasoning concise and use tools (for example write_file) instead of printing large code in the reply.",
					}}
				} else {
					continuation = []protocol.Message{{
						Role:    protocol.RoleUser,
						Content: "Your previous reply was cut off by the output token limit. Continue exactly where you stopped, without repeating text that was already provided.",
					}}
				}
				step--
				continue
			}
			if sess.AgentProfile != "" && strings.TrimSpace(resp.Text) == "" {
				return e.finishTurn(turnCtx, trace, send, errors.New("subagent returned an empty report"))
			}
			if !state.Exhausted() && turnCtx.Err() == nil && (maxTurns == 0 || step < maxTurns) {
				pending, pErr := e.PendingSteers(turnCtx, sess.ID)
				if pErr != nil {
					e.logPersistenceFailure("pending_steers", sess.ID, trace.TurnID, pErr)
				} else if len(pending) > 0 {
					recordTransition(step, "steer_continue", "pending steer message queued", false)
					continue
				}
				if e.plugins != nil && sess.AgentProfile == "" && !in.ReadOnly && stopHookContinuations < 3 {
					stopPayload := map[string]any{
						"session_id":  sess.ID,
						"turn_id":     turnID,
						"stop_reason": rawStop,
						"step":        step,
					}
					var shouldCont bool
					var stopReason string
					if dh, ok := e.plugins.(DetailedHooks); ok {
						blocked, cont, reason, _, _ := dh.RunHooksDetailed(turnCtx, "stop", stopPayload)
						shouldCont = blocked || cont
						stopReason = reason
					} else {
						shouldCont, stopReason = e.plugins.RunHooks(turnCtx, "stop", stopPayload)
					}
					if shouldCont {
						stopHookContinuations++
						prompt := cmp.Or(strings.TrimSpace(stopReason), "Complete any remaining verification required by stop hook before finishing.")
						sm := protocol.Message{
							ID:        uuid.New().String(),
							ParentID:  headID,
							SessionID: sess.ID,
							Role:      protocol.RoleUser,
							Content:   "[Stop Hook] " + prompt,
							Kind:      "steer",
							CreatedAt: time.Now().UTC(),
						}
						if err := e.store.AppendMessage(turnCtx, sm); err != nil {
							return e.finishTurn(turnCtx, trace, send, err)
						}
						headID = sm.ID
						recordTransition(step, "stop_hook_continue", prompt, true)
						continue
					}
				}
			}
			trace.StopReason, err = protocol.ParseStopReason(rawStop)
			if err != nil {
				trace.StopReason = "other"
			}
			if state.Exhausted() {
				trace.StopReason = "cost_limit"
			}
			break
		}
		if trace.TimeToFirstToolMS == 0 && len(resp.ToolCalls) > 0 {
			trace.TimeToFirstToolMS = max(time.Since(started).Milliseconds(), 1)
		}
		toolBatchStart := time.Now()
		results, toolTraces := e.executeToolBatch(turnCtx, sess.ID, turnID, headID, resp.ToolCalls, in, send)
		nestedTraces := state.DrainNestedTools()
		trace.ToolDurationMS += time.Since(toolBatchStart).Milliseconds()
		trace.ToolCalls += len(toolTraces) + len(nestedTraces)
		if trace.TimeToFirstUsefulResultMS == 0 {
			for _, tr := range results {
				if !tr.IsError {
					trace.TimeToFirstUsefulResultMS = max(time.Since(started).Milliseconds(), 1)
					break
				}
			}
		}
		trace.Tools = append(trace.Tools, toolTraces...)
		trace.Tools = append(trace.Tools, nestedTraces...)
		loopStopped := false
		for i, tr := range results {
			toolMsg := protocol.Message{
				ID:        uuid.New().String(),
				ParentID:  headID,
				SessionID: sess.ID,
				Role:      protocol.RoleTool,
				ToolRes:   &tr,
				CreatedAt: time.Now().UTC(),
			}
			persistCtx, stop := context.WithTimeout(context.WithoutCancel(turnCtx), 5*time.Second)
			err := e.store.AppendMessage(persistCtx, toolMsg)
			stop()
			if err != nil {
				return e.finishTurn(turnCtx, trace, send, err)
			}
			headID = toolMsg.ID

			raw, marshalErr := json.Marshal([]any{tr.Name, resp.ToolCalls[i].Arguments, tr.IsError, tr.Content, tr.Images}, json.Deterministic(true))
			if marshalErr != nil {
				continue
			}
			sig := sha256.Sum256(raw)
			recent = append(recent, sig)
			if len(recent) > 12 {
				recent = recent[1:]
			}
			repeats := 0
			for _, prev := range recent {
				if prev == sig {
					repeats++
				}
			}
			loopStopped = loopStopped || repeats >= 4

			// Semantic oscillation guard: detect repeated error fingerprints or
			// repeated edits to the same file without any passing check.
			if tr.IsError {
				cmdArg, _ := resp.ToolCalls[i].Arguments["command"].(string)
				if fp := errorFingerprint(tr.Name, cmdArg, tr.Content); fp != "" {
					errFingerprints[fp]++
					if errFingerprints[fp] >= 5 {
						loopStopped = true
					} else if errFingerprints[fp] >= 3 && !semanticNudgeSent {
						semanticNudgeSent = true
						recordTransition(step, "semantic_loop_nudge", fmt.Sprintf("repeated error pattern in %s (%d times)", tr.Name, errFingerprints[fp]), true)
						loopNudge = []protocol.Message{{
							Role:    protocol.RoleUser,
							Content: "<system-reminder>You have hit the same error pattern multiple times in a row. Stop repeating minor variations: re-read the relevant code and full error output carefully, reconsider your root-cause hypothesis, or try a different strategy.</system-reminder>",
						}}
					}
				}
			} else {
				clear(errFingerprints)
				switch tr.Name {
				case "run_command", "bash", "shell":
					clear(hotEdits)
				case "edit_file", "write_file", "apply_patch":
					for _, p := range protocol.ExtractToolPaths(tr.Name, resp.ToolCalls[i].Arguments, true) {
						hotEdits[p]++
						if hotEdits[p] >= 5 && !semanticNudgeSent {
							semanticNudgeSent = true
							recordTransition(step, "semantic_loop_nudge", fmt.Sprintf("repeated edits to %s without a passing verification command", p), true)
							loopNudge = []protocol.Message{{
								Role:    protocol.RoleUser,
								Content: fmt.Sprintf("<system-reminder>You have edited %s %d times without a passing verification run. Pause, inspect the file holistically, and verify before making further edits.</system-reminder>", p, hotEdits[p]),
							}}
						}
					}
				}
			}
		}
		if state.Exhausted() {
			trace.StopReason = "cost_limit"
			send(protocol.EventNotice, map[string]any{"message": "Reached cost budget"})
			break
		}
		if turnCtx.Err() != nil {
			if timeoutErr, ok := errors.AsType[*turnTimeoutError](context.Cause(turnCtx)); ok {
				return e.finishTurn(turnCtx, trace, send, timeoutErr)
			}
			trace.StopReason = "cancelled"
			break
		}
		if loopStopped {
			trace.StopReason = "loop_detected"
			send(protocol.EventNotice, map[string]any{"message": "Stopped turn due to repeated tool calls without progress"})
			break
		}
		recordTransition(step, "next_turn", "tool batch completed", false)
	}
	if trace.StopReason == "" {
		if maxTurns > 0 {
			trace.StopReason = "max_turns"
			send(protocol.EventNotice, map[string]any{"message": fmt.Sprintf("Paused at the configured turn limit (%d steps). Send a message to continue, or set agent.max_turns to 0 for unlimited.", maxTurns)})
		} else {
			trace.StopReason = "end_turn"
		}
	}

	if e.plugins != nil {
		hookCtx, stopHook := context.WithTimeout(context.WithoutCancel(turnCtx), 5*time.Second)
		e.plugins.RunHooks(hookCtx, "stop", map[string]any{
			"session_id":  sess.ID,
			"stop_reason": string(trace.StopReason),
		})
		stopHook()
	}
	if !validOutput {
		return e.finishTurn(turnCtx, trace, send, fmt.Errorf("no valid schema output: %s", trace.StopReason))
	}
	return e.finishTurn(turnCtx, trace, send, nil)
}

type turnTimeoutError struct {
	timeoutSec int
}

func (e *turnTimeoutError) Error() string {
	return fmt.Sprintf("turn exceeded configured turn_timeout_sec (%ds): %v", e.timeoutSec, context.DeadlineExceeded)
}

func (e *turnTimeoutError) Unwrap() error {
	return context.DeadlineExceeded
}

func (e *Engine) finishTurn(ctx context.Context, trace protocol.TurnTrace, send func(protocol.EventType, map[string]any), err error) (protocol.TurnTrace, error) {
	trace.FinishedAt = time.Now().UTC()
	trace.DurationMS = trace.FinishedAt.Sub(trace.StartedAt).Milliseconds()
	trace.ApprovalWaitMS = CurrentTurn(ctx).ApprovalWaitMS()
	trace.Tainted = CurrentTurn(ctx).Tainted()
	trace.CacheHitTokens = trace.Usage.CacheReadTokens
	if trace.ToolCalls == 0 && len(trace.Tools) > 0 {
		trace.ToolCalls = len(trace.Tools)
	}
	if err != nil {
		if timeoutErr, ok := errors.AsType[*turnTimeoutError](context.Cause(ctx)); ok {
			err = timeoutErr
		}
		trace.Error = err.Error()
		if ctx.Err() != nil {
			trace.StopReason = "cancelled"
		}
		if trace.StopReason == "" {
			trace.StopReason = "error"
		}
	}
	trace.UserInput = strings.ToValidUTF8(trace.UserInput, "\uFFFD")
	trace.Error = strings.ToValidUTF8(trace.Error, "\uFFFD")
	for i := range trace.Tools {
		trace.Tools[i].Error = strings.ToValidUTF8(trace.Tools[i].Error, "\uFFFD")
	}
	if e.redactor != nil {
		trace.UserInput, _ = e.redactor.RedactString(trace.UserInput)
		trace.Error, _ = e.redactor.RedactString(trace.Error)
		for i := range trace.Tools {
			t := &trace.Tools[i]
			t.Args = e.redactor.RedactMap(t.Args)
			t.Error, _ = e.redactor.RedactString(t.Error)
		}
	}
	if err != nil && trace.Error != err.Error() {
		err = errors.New(trace.Error)
	}
	if err != nil && send != nil {
		send(protocol.EventError, map[string]any{"error": err.Error()})
	}
	trace.Error = security.TruncateAuditDetail(trace.Error)
	persisted := true
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if saveErr := e.store.SaveTrace(persistCtx, trace); saveErr != nil {
		persisted = false
		msg := strings.ToValidUTF8(saveErr.Error(), "\uFFFD")
		if e.redactor != nil {
			msg, _ = e.redactor.RedactString(msg)
		}
		slog.Error("persist turn trace failed", "session_id", trace.SessionID, "turn_id", trace.TurnID, "operation", "save_trace", "error", msg)
		if send != nil {
			send(protocol.EventError, map[string]any{
				"operation":  "save_trace",
				"session_id": trace.SessionID,
				"turn_id":    trace.TurnID,
				"error":      msg,
			})
		}
		if err == nil {
			err = fmt.Errorf("persist turn trace: %s", msg)
		}
	}
	if send != nil {
		donePayload := map[string]any{
			"stop_reason":     string(trace.StopReason),
			"steps":           trace.Steps,
			"duration_ms":     trace.DurationMS,
			"usage":           trace.Usage,
			"trace_persisted": persisted,
		}
		if len(trace.Transitions) > 0 {
			donePayload["transitions"] = trace.Transitions
		}
		if trace.PrefixDigest != "" {
			donePayload["prefix_digest"] = trace.PrefixDigest
		}
		send(protocol.EventDone, donePayload)
	}
	return trace, err
}

func isTruncatedToolArgsErr(err error) bool {
	if err == nil {
		return false
	}
	var parts []string
	parts = append(parts, err.Error())
	if toolErr, ok := errors.AsType[*llm.InvalidToolArgsError](err); ok && toolErr.Err != nil {
		parts = append(parts, toolErr.Err.Error())
	}
	msg := strings.ToLower(strings.Join(parts, " "))
	return strings.Contains(msg, "unexpected eof") ||
		strings.Contains(msg, "unterminated") ||
		strings.Contains(msg, "eof") ||
		strings.Contains(msg, "truncated")
}

func errorFingerprint(toolName, command, content string) string {
	var fallback string
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "command failed (") {
			if fallback == "" {
				fallback = lower
			}
			continue
		}
		if len(lower) > 120 {
			lower = lower[:120]
		}
		prefix := strings.ToLower(strings.TrimSpace(toolName))
		if c := strings.TrimSpace(command); c != "" {
			if len(c) > 60 {
				c = c[:60]
			}
			prefix += "|" + strings.ToLower(c)
		}
		return prefix + "|" + lower
	}
	if fallback != "" {
		if len(fallback) > 120 {
			fallback = fallback[:120]
		}
		prefix := strings.ToLower(strings.TrimSpace(toolName))
		if c := strings.TrimSpace(command); c != "" {
			if len(c) > 60 {
				c = c[:60]
			}
			prefix += "|" + strings.ToLower(c)
		}
		return prefix + "|" + fallback
	}
	return ""
}

func clampPermissionMode(child, parent string) string {
	rank := func(mode string) int {
		switch mode {
		case "plan":
			return 0
		case "yolo":
			return 2
		default:
			return 1
		}
	}
	if child == "" {
		return parent
	}
	if parent == "" || rank(child) <= rank(parent) {
		return child
	}
	return parent
}

func (e *Engine) redactMessageForStore(msg protocol.Message) protocol.Message {
	if e.redactor == nil {
		return msg
	}
	msg.Content, _ = e.redactor.RedactString(msg.Content)
	msg.Thinking, _ = e.redactor.RedactString(msg.Thinking)
	if len(msg.Metadata) > 0 {
		msg.Metadata = e.redactor.RedactMap(msg.Metadata)
	}
	if len(msg.ToolCalls) > 0 {
		calls := slices.Clone(msg.ToolCalls)
		for i := range calls {
			if len(calls[i].Arguments) > 0 {
				calls[i].Arguments = e.redactor.RedactMap(calls[i].Arguments)
			}
		}
		msg.ToolCalls = calls
	}
	if msg.ToolRes != nil {
		res := *msg.ToolRes
		res.Content, _ = e.redactor.RedactString(res.Content)
		msg.ToolRes = &res
	}
	return msg
}

// runtimePromptBlock tells the model which provider, model, and approval/sandbox
// rules are active. It is descriptive only; enforcement remains in PolicyEngine.
func runtimePromptBlock(provider, model, mode, sandbox string, readOnly bool) string {
	mode = cmp.Or(mode, "auto")
	desc := config.PermissionModeDescription(mode)
	if desc == "" {
		desc = "Use the configured approval policy."
	}
	sandbox = cmp.Or(sandbox, "off")
	var b strings.Builder
	b.WriteString("# Runtime context\n")
	if provider != "" {
		fmt.Fprintf(&b, "Provider: %s\n", provider)
	}
	if model != "" {
		fmt.Fprintf(&b, "Model: %s\n", model)
	}
	fmt.Fprintf(&b, "Permission mode: %s — %s\n", mode, desc)
	fmt.Fprintf(&b, "Sandbox: %s.\n", sandbox)
	if readOnly || config.IsReadOnlyMode(mode) {
		b.WriteString("Read-only turn: yes. Do not request mutating or exec tools.\n")
	} else {
		b.WriteString("Read-only turn: no.\n")
	}
	b.WriteString("The runtime enforces these rules. Do not attempt to bypass approvals, deny rules, or protected paths.\n")
	return b.String()
}
