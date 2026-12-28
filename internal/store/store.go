package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/protocol"
)

var ErrSessionExists = errors.New("session already exists")

var ErrNotFound = errors.New("store: not found")

// Store abstracts persistence for sessions, tree-structured messages, content-addressed
// file snapshots (for rewind), turn traces, and security audit logs.
type Store interface {
	Close() error

	// Sessions
	CreateBranch(context.Context, protocol.Session, []protocol.Message, map[string]string) error
	CreateSession(ctx context.Context, s protocol.Session) error
	GetSession(ctx context.Context, id string) (protocol.Session, error)
	ListSessions(ctx context.Context, limit int) ([]protocol.Session, error)
	// FirstUserMessage returns the first non-steer user prompt content for a session.
	FirstUserMessage(ctx context.Context, sessionID string) (string, error)
	UpdateSession(ctx context.Context, s protocol.Session) error
	UpdateSessionMode(ctx context.Context, workspace, id, mode string) error
	UpdateSessionSettings(ctx context.Context, workspace, id, provider, model string, settings protocol.SessionSettings) error
	DeleteSession(ctx context.Context, id string) error

	// Messages (append-only tree via ParentID)
	AppendMessage(ctx context.Context, msg protocol.Message) error
	GetMessage(ctx context.Context, id string) (protocol.Message, error)
	ListMessages(ctx context.Context, sessionID string) ([]protocol.Message, error)
	// ListBranch returns messages from root to headID (or session.HeadEventID if headID == "").
	ListBranch(ctx context.Context, sessionID string, headID string) ([]protocol.Message, error)
	// SearchBranch returns up to limit messages on the active branch matching
	// every whitespace-separated query term, newest first.
	SearchBranch(ctx context.Context, sessionID, headID, query string, limit int) ([]protocol.Message, error)
	SearchMessages(ctx context.Context, query string, limit int) ([]protocol.SearchHit, error)

	// Content-addressed blobs & file snapshots for crash-safe rewind
	PutBlob(ctx context.Context, data []byte) (string, error)
	GetBlob(ctx context.Context, hash string) ([]byte, error)
	SaveFileSnapshot(ctx context.Context, snaps ...protocol.FileSnapshot) error
	FinishSnapshots(ctx context.Context, sessionID string, ids []string, applied bool) error
	ListFileSnapshots(ctx context.Context, sessionID string) ([]protocol.FileSnapshot, error)

	// Autonomous goal checkpoints
	SaveGoal(ctx context.Context, sid string, data []byte) error
	ReadGoal(ctx context.Context, sid string) ([]byte, error)

	SaveArtifact(ctx context.Context, a protocol.Artifact, data []byte, limit int) error
	ListArtifacts(ctx context.Context, sid string) ([]protocol.Artifact, error)
	GetArtifact(ctx context.Context, sid, id string) (protocol.Artifact, []byte, error)

	// Observability traces
	SaveTrace(ctx context.Context, trace protocol.TurnTrace) error
	ListTraces(ctx context.Context, sessionID string, limit int) ([]protocol.TurnTrace, error)
	AppendEvent(ctx context.Context, ev protocol.Event) error
	EventsAfter(ctx context.Context, sid string, cursor int64) ([]protocol.Event, error)
	SaveTurnRun(ctx context.Context, run protocol.TurnRun) error
	// GetTurnRun returns the newest run for the session when turnID is empty.
	GetTurnRun(ctx context.Context, sessionID, turnID string) (protocol.TurnRun, error)

	// Security audit log
	AppendAudit(ctx context.Context, evt protocol.AuditEvent) error
	ListAudit(ctx context.Context, sessionID string, limit int) ([]protocol.AuditEvent, error)
}

// HashBytes returns the hex SHA-256 digest of data.
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

var ErrInvalidBranch = errors.New("invalid session branch")

// A broken chain cannot safely serve as context or as a rewind plan.
func branch(sessionID, head string, messages map[string]protocol.Message) ([]protocol.Message, error) {
	var result []protocol.Message
	seen := make(map[string]bool)
	for head != "" {
		msg, ok := messages[head]
		if !ok || msg.SessionID != sessionID || seen[head] {
			return nil, fmt.Errorf("%w: %s at message %s", ErrInvalidBranch, sessionID, head)
		}
		seen[head] = true
		result = append(result, msg)
		head = msg.ParentID
	}
	slices.Reverse(result)
	return result, nil
}

func matchSnippet(query string, fields ...string) (string, bool) {
	lowerQ := strings.ToLower(query)
	for _, value := range fields {
		if value == "" {
			continue
		}
		lower := strings.ToLower(value)
		idx := strings.Index(lower, lowerQ)
		if idx < 0 {
			continue
		}
		runes := []rune(value)
		matchRune := min(len([]rune(lower[:idx])), len(runes))
		start := max(0, matchRune-60)
		end := min(len(runes), start+180)
		return string(runes[start:end]), true
	}
	return "", false
}

func searchTerms(query string) []string {
	return strings.Fields(strings.ToLower(strings.TrimSpace(query)))
}

func matchesSearchTerms(msg protocol.Message, terms []string) bool {
	if len(terms) == 0 {
		return false
	}
	lower := strings.ToLower(msg.SearchText())
	for _, term := range terms {
		if !strings.Contains(lower, term) {
			return false
		}
	}
	return true
}
