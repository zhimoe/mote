package engine

import (
	"cmp"
	"context"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

// Fork creates a new session branched from sessionID at atMsgID (or current head if empty).
func (e *Engine) Fork(ctx context.Context, sessionID, atMsgID, title string) (protocol.Session, error) {
	src, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return protocol.Session{}, err
	}
	msgs, err := e.store.ListBranch(ctx, sessionID, atMsgID)
	if err != nil {
		return protocol.Session{}, err
	}
	now := time.Now().UTC()
	settings := src.Settings.Clone()
	settings.AgentScopeSet = false
	settings.AgentAllowedSet = false
	settings.AgentAllowedTools = nil
	settings.AgentMode = ""
	settings.AgentReadOnly = false
	settings.AgentDepth = 0
	settings.AgentIsolated = false
	forked := protocol.Session{
		ID:             uuid.New().String(),
		Title:          cmp.Or(title, src.Title+" (fork)"),
		Workspace:      src.Workspace,
		Provider:       src.Provider,
		Model:          src.Model,
		ParentSession:  src.ID,
		PermissionMode: src.PermissionMode,
		Settings:       settings,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if forked.PermissionMode != "" {
		if _, err := config.ParsePermissionMode(forked.PermissionMode); err != nil {
			return protocol.Session{}, err
		}
	}
	copies := make([]protocol.Message, 0, len(msgs))
	var parentID string
	idMap := make(map[string]string, len(msgs))
	for _, m := range msgs {
		nm := m
		nm.ID = uuid.New().String()
		nm.ParentID = parentID
		nm.SessionID = forked.ID
		copies = append(copies, nm)
		idMap[m.ID] = nm.ID
		parentID = nm.ID
	}
	forked.HeadEventID = parentID
	if err := e.store.CreateBranch(ctx, forked, copies, idMap); err != nil {
		return protocol.Session{}, err
	}
	if forked.PermissionMode != "" {
		if err := e.policy.SetSessionMode(forked.ID, forked.PermissionMode); err != nil {
			return protocol.Session{}, err
		}
	}
	e.mu.RLock()
	choice, ok := e.sessions[sessionID]
	e.mu.RUnlock()
	if ok {
		e.SetSessionModel(forked.ID, choice)
	}
	e.copyFileState(sessionID, forked.ID)
	return forked, nil
}
