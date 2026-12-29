package engine

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/store"
)

// RunSideQuestion answers a quick side question ("/btw") against the active
// session's warm message history and stable prompt/tool prefix in read-only
// mode, without writing any messages or side effects to the primary session store.
func (e *Engine) RunSideQuestion(ctx context.Context, ephemeralStore store.Store, sessionID, question string, allowed []string, emit func(protocol.Event)) (string, protocol.Usage, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return "", protocol.Usage{}, errors.New("question is required")
	}
	if ephemeralStore == nil {
		return "", protocol.Usage{}, errors.New("ephemeral store is required")
	}

	e.mu.RLock()
	choice := ModelChoice{Provider: e.provider, Name: e.providerName, Model: e.model}
	if c, ok := e.sessions[sessionID]; ok {
		choice = c
	}
	stablePrompt := e.systemPrompt
	sysDynamic := e.systemDynamic
	cfg := e.cfg
	logicalWS := e.logicalWorkspace
	e.mu.RUnlock()

	if choice.Provider == nil {
		return "", protocol.Usage{}, errors.New("no LLM provider configured (run `mote login` or set API key)")
	}

	var history []protocol.Message
	if strings.TrimSpace(sessionID) != "" {
		if sess, err := e.store.GetSession(ctx, sessionID); err == nil && sess.HeadEventID != "" {
			if msgs, bErr := e.buildContextMessages(ctx, sessionID, sess.HeadEventID); bErr == nil {
				history = e.pruneToolResults(ctx, sessionID, msgs)
			}
		}
	}

	// Reuse sessionID inside the isolated ephemeral store so PromptCacheKey
	// matches the active session's sticky upstream KV-cache key.
	sideSessionID := cmp.Or(strings.TrimSpace(sessionID), "btw-"+uuid.New().String())
	now := time.Now().UTC()
	var headID string
	cloned := make([]protocol.Message, 0, len(history))
	for _, m := range history {
		nm := m
		nm.SessionID = sideSessionID
		nm.ParentID = headID
		cloned = append(cloned, nm)
		headID = nm.ID
	}
	sideSess := protocol.Session{
		ID:             sideSessionID,
		Title:          "Side Question",
		Workspace:      cfg.Workspace,
		Provider:       choice.Name,
		Model:          choice.Model,
		PermissionMode: "plan",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := ephemeralStore.CreateSession(ctx, sideSess); err != nil {
		return "", protocol.Usage{}, err
	}
	for _, nm := range cloned {
		if err := ephemeralStore.AppendMessage(ctx, nm); err != nil {
			return "", protocol.Usage{}, err
		}
	}

	readOnlyTools := e.registry.ReadOnlyNames()
	if allowed != nil {
		allowedSet := make(map[string]bool, len(allowed))
		for _, name := range allowed {
			allowedSet[name] = true
		}
		filtered := make([]string, 0, len(readOnlyTools))
		for _, name := range readOnlyTools {
			if allowedSet[name] {
				filtered = append(filtered, name)
			}
		}
		readOnlyTools = filtered
	}

	sidePerm := cfg.Permissions
	sidePerm.Mode = "plan"
	sidePolicy := security.NewPolicyEngine(cfg.Workspace, sidePerm)
	sideEngine := New(Dependencies{
		Config:           cfg,
		LogicalWorkspace: logicalWS,
		Provider:         choice.Provider,
		ProviderName:     choice.Name,
		Model:            choice.Model,
		Store:            ephemeralStore,
		Registry:         e.registry,
		Policy:           sidePolicy,
		Redactor:         e.redactor,
	})
	sideEngine.SetSystemPromptParts(stablePrompt, sysDynamic)
	sideEngine.ScopedInstructions = e.ScopedInstructions
	sideEngine.SetSessionModel(sideSessionID, choice)
	if srcCache := e.FileState(sessionID); srcCache != nil {
		sideEngine.fileStates[sideSessionID] = srcCache.Clone()
	}

	var answer strings.Builder
	trace, err := sideEngine.RunTurn(ctx, TurnInput{
		SessionID:    sideSessionID,
		Prompt:       "[Side Question (/btw) — answer concisely using read-only context/tools; this exchange is not saved to the main conversation]\n" + question,
		ApprovalMode: "plan",
		ReadOnly:     true,
		NoBackground: true,
		MaxTurns:     12,
		AllowedTools: readOnlyTools,
	}, func(ev protocol.Event) {
		if ev.Type == protocol.EventTextDelta {
			if s, ok := ev.Payload["text"].(string); ok {
				answer.WriteString(s)
			}
		}
		if emit != nil {
			emit(ev)
		}
	})
	if err != nil {
		return strings.TrimSpace(answer.String()), trace.Usage, err
	}
	return strings.TrimSpace(answer.String()), trace.Usage, nil
}
