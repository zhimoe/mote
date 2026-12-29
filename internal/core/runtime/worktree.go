package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/engine"
	"github.com/zhimoe/mote/internal/diff"
	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/tools/coding"
	"github.com/zhimoe/mote/internal/workspace"
)

// A detached tree has a private tool catalog. Never fall back to extensions
// whose working directory or writable resources belong to the parent.
type agentTree struct {
	parent, dir string
	baseCommit  string
	registry    *tools.Registry
	mu          sync.Mutex
	changes     map[string]workspace.Change
}

const maxPersistedAgentPatchBytes = 256 << 10

// AgentWorktreeInfo describes an isolated subagent's worktree baseline, live
// availability, and recoverable diff patch (surviving process restarts).
type AgentWorktreeInfo struct {
	Isolated            bool     `json:"isolated"`
	BaseCommit          string   `json:"base_commit,omitempty"`
	IncludesUncommitted bool     `json:"includes_uncommitted"`
	WorktreeAlive       bool     `json:"worktree_alive"`
	Running             bool     `json:"running"`
	CanFollowUp         bool     `json:"can_followup"`
	Merged              bool     `json:"merged,omitzero"`
	ChangedFiles        []string `json:"changed_files,omitempty"`
	Patch               string   `json:"patch,omitempty"`
	PatchTruncated      bool     `json:"patch_truncated,omitzero"`
	RecoveryNote        string   `json:"recovery_note,omitempty"`
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-C", dir}, args...)...)
	cmd.Env = append(sandbox.Environment(), "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = time.Second
	proc.ConfigureGroup(cmd)
	out := proc.NewBoundedBuffer(64 << 10)
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func (t *agentTree) git(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-C", t.parent}, args...)...)
	cmd.Env = append(sandbox.Environment(), "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = time.Second
	proc.ConfigureGroup(cmd)
	output := proc.NewBoundedBuffer(4096)
	cmd.Stderr = output
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git worktree: %w: %s", err, output.String())
	}
	return nil
}

func (r *Runtime) newAgentTree(ctx context.Context) (*agentTree, error) {
	if _, err := os.Lstat(filepath.Join(r.Config.Workspace, ".git")); err != nil {
		return nil, errors.New("isolation requires a Git workspace root with a commit")
	}
	base, err := os.MkdirTemp("", "mote-agent-*")
	if err != nil {
		return nil, err
	}
	t := &agentTree{parent: r.Config.Workspace, dir: filepath.Join(base, "tree"), changes: make(map[string]workspace.Change), registry: tools.NewRegistry()}
	if head, err := gitOutput(ctx, r.Config.Workspace, "rev-parse", "HEAD"); err == nil {
		t.baseCommit = head
	}
	if err := t.git(ctx, "worktree", "add", "--detach", t.dir, "HEAD"); err != nil {
		if _, statErr := os.Lstat(filepath.Join(t.dir, ".git")); statErr == nil {
			err = errors.Join(err, t.remove())
		} else {
			_ = os.Remove(base)
		}
		return nil, err
	}
	canReadTreeFile := func(ctx context.Context, path string) bool {
		if !tools.Allowed(ctx, "read_file") {
			return false
		}
		if tools.FullAccess(ctx) {
			dec, _ := r.Policy.EvaluateMode("yolo", sessionIDFromCtx(ctx), "read_file", protocol.RiskRead, map[string]any{"path": path}, false)
			return dec == security.DecisionAllow
		}
		dec, _ := r.Policy.Evaluate(sessionIDFromCtx(ctx), "read_file", protocol.RiskRead, map[string]any{"path": path})
		return dec == security.DecisionAllow && !security.IsSensitiveWorkspacePath(t.dir, path)
	}
	treeOpts := coding.Options{Workspace: t.dir, Journal: t.journal, AllowRead: canReadTreeFile}
	coding.RegisterFilesystem(t.registry, treeOpts)
	coding.RegisterSearchWithOptions(t.registry, treeOpts)
	for _, name := range []string{"ask_parent", "update_plan"} {
		if tool, ok := r.Registry.Get(name); ok {
			t.registry.MustRegister(tool)
		}
	}
	// Only permit validation commands when the OS can enforce read-only access.
	cfg := r.Config.Sandbox
	cfg.Mode = "read-only"
	cfg.Require = true
	cfg.WriteRoots = nil
	sb := sandbox.New(t.dir, cfg)
	if sb.Detect().Available {
		coding.RegisterShell(t.registry, t.dir, sb, r.Shells)
	}
	return t, nil
}

func (t *agentTree) bind(in *engine.TurnInput) {
	in.Registry = t.registry
	in.ToolWorkspace = t.dir
	in.SystemExtra += "\nDetached Git HEAD worktree. Use relative paths. Edit through file tools only. The parent will review and merge your changes."
}

func (t *agentTree) journal(ctx context.Context, changes []workspace.Change, apply func() error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	next := maps.Clone(t.changes)
	for _, c := range changes {
		name, err := workspace.Relative(t.dir, c.Path)
		if err != nil {
			return err
		}
		if strings.EqualFold(strings.Split(filepath.ToSlash(name), "/")[0], ".git") {
			return errors.New("worktree metadata is read-only")
		}
		if prev, ok := next[name]; ok {
			c.Before = prev.Before
		}
		c.Path = filepath.Join(t.parent, name)
		next[name] = c
	}
	if err := apply(); err != nil {
		return err
	}
	t.changes = next
	return nil
}

func (t *agentTree) review() ([]workspace.Change, string, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out, hash strings.Builder
	var batch []workspace.Change
	for _, name := range slices.Sorted(maps.Keys(t.changes)) {
		c := t.changes[name]
		if c.Before.Exists == c.After.Exists && bytes.Equal(c.Before.Data, c.After.Data) && c.Before.Mode == c.After.Mode {
			continue
		}
		batch = append(batch, c)
		fmt.Fprintf(&hash, "%q %t %o %s %t %o %s\n", name, c.Before.Exists, c.Before.Mode, store.HashBytes(c.Before.Data), c.After.Exists, c.After.Mode, store.HashBytes(c.After.Data))
		fmt.Fprintf(&out, "%s (%t → %t)\n%s", name, c.Before.Exists, c.After.Exists, diff.Unified(name, string(c.Before.Data), string(c.After.Data)))
	}
	return batch, out.String(), store.HashBytes([]byte(hash.String()))
}

func (t *agentTree) snapshot() (changedFiles []string, patch string, truncated bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out strings.Builder
	for _, name := range slices.Sorted(maps.Keys(t.changes)) {
		c := t.changes[name]
		if c.Before.Exists == c.After.Exists && bytes.Equal(c.Before.Data, c.After.Data) && c.Before.Mode == c.After.Mode {
			continue
		}
		changedFiles = append(changedFiles, name)
		if truncated {
			continue
		}
		section := diff.Unified(name, string(c.Before.Data), string(c.After.Data))
		if out.Len()+len(section) > maxPersistedAgentPatchBytes {
			remain := max(0, maxPersistedAgentPatchBytes-out.Len())
			if remain > 0 {
				out.WriteString(section[:remain])
			}
			truncated = true
			continue
		}
		out.WriteString(section)
	}
	return changedFiles, out.String(), truncated
}

func (r *Runtime) persistAgentWorktreeSnapshot(childID string, tree *agentTree, merged bool) {
	if r == nil || tree == nil || strings.TrimSpace(childID) == "" {
		return
	}
	files, patch, truncated := tree.snapshot()
	if r.Redactor != nil && patch != "" {
		patch, _ = r.Redactor.RedactString(patch)
	}
	saveCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := r.UpdateSessionSettings(saveCtx, childID, func(settings *protocol.SessionSettings) error {
		settings.AgentIsolated = true
		if tree.baseCommit != "" {
			settings.AgentBaseCommit = tree.baseCommit
		}
		settings.AgentChangedFiles = files
		settings.AgentPatch = patch
		settings.AgentPatchTruncated = truncated
		if merged {
			settings.AgentWorktreeMerged = true
		}
		return nil
	})
	if err != nil {
		slog.Warn("persist agent worktree snapshot", "agent", childID, "error", err)
	}
}

// AgentWorktreeInfo returns live or persisted worktree baseline and patch data
// for a child subagent, allowing users to inspect or extract unmerged edits
// even after a process restart.
func (r *Runtime) AgentWorktreeInfo(ctx context.Context, parentID, childID string) (AgentWorktreeInfo, error) {
	sess, err := r.agentSession(ctx, parentID, childID)
	if err != nil {
		return AgentWorktreeInfo{}, err
	}
	r.agentMu.Lock()
	scope, hasScope := r.agentScopes[childID]
	tree := scope.tree
	running := r.background[childID] != nil || r.engine.Running(childID)
	r.agentMu.Unlock()

	isolated := sess.Settings.AgentIsolated || tree != nil
	info := AgentWorktreeInfo{
		Isolated:            isolated,
		BaseCommit:          sess.Settings.AgentBaseCommit,
		IncludesUncommitted: false,
		WorktreeAlive:       tree != nil,
		Running:             running,
		Merged:              sess.Settings.AgentWorktreeMerged,
		ChangedFiles:        slices.Clone(sess.Settings.AgentChangedFiles),
		Patch:               sess.Settings.AgentPatch,
		PatchTruncated:      sess.Settings.AgentPatchTruncated,
	}
	if !isolated {
		info.CanFollowUp = !running && (hasScope || sess.Settings.AgentScopeSet)
		return info, nil
	}
	if tree != nil {
		if tree.baseCommit != "" {
			info.BaseCommit = tree.baseCommit
		}
		files, patch, truncated := tree.snapshot()
		if r.Redactor != nil && patch != "" {
			patch, _ = r.Redactor.RedactString(patch)
		}
		info.ChangedFiles = files
		info.Patch = patch
		info.PatchTruncated = truncated
		info.CanFollowUp = !running
		info.RecoveryNote = "运行于基于已提交 HEAD 的隔离工作树（不含父目录未提交改动）。可随时查看补丁并在父会话审查后合并。"
		return info, nil
	}
	info.CanFollowUp = false
	if info.Merged {
		info.RecoveryNote = "隔离工作树改动已合并到工作区，以下为归档补丁记录。"
	} else if len(info.ChangedFiles) > 0 || info.Patch != "" {
		info.RecoveryNote = "隔离工作树已随进程退出或清理失效，不可继续续跑；仍可查看、复制或导出已保存的补丁后重新委派。"
	} else {
		info.RecoveryNote = "隔离工作树已失效且未记录到文件改动；如需继续请重新委派子代理。"
	}
	return info, nil
}

func (t *agentTree) remove() error {
	// Restore only known agent edits. A normal Git removal then refuses
	// unreviewed files, unlike a forced removal of a dirty checkout.
	// Keep the private parent open so Windows can delete the checkout
	// while ApplyBatch can still roll back a refused removal.
	base := filepath.Dir(t.dir)
	var undo []workspace.Change
	for name, c := range t.changes {
		if !c.After.Exists && !c.Before.Exists {
			continue
		}
		undo = append(undo, workspace.Change{Path: filepath.Join(filepath.Base(t.dir), name), Before: c.After, After: c.Before})
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	err = workspace.ApplyBatch(context.Background(), root, undo, func() error {
		return t.git(context.Background(), "worktree", "remove", t.dir)
	})
	if err = errors.Join(err, root.Close()); err != nil {
		return err
	}
	return os.Remove(base)
}

func (t *agentTree) close(id string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.changes) > 0 {
		slog.Warn("unmerged worktree retained", "agent", id, "path", t.dir)
		return
	}
	if err := t.remove(); err != nil {
		slog.Warn("remove worktree", "error", err)
	}
}

func (r *Runtime) releaseTree(id string) {
	r.agentMu.Lock()
	tree := r.retiredTrees[id]
	delete(r.retiredTrees, id)
	r.agentMu.Unlock()
	tree.close(id)
}

func (r *Runtime) closeTrees() {
	r.agentMu.Lock()
	scopes := maps.Clone(r.agentScopes)
	retired := maps.Clone(r.retiredTrees)
	clear(r.retiredTrees)
	clear(r.agentScopes)
	r.agentMu.Unlock()
	for id, scope := range scopes {
		if scope.tree != nil {
			r.persistAgentWorktreeSnapshot(id, scope.tree, false)
			scope.tree.close(id)
		}
	}
	for id, t := range retired {
		if t != nil {
			r.persistAgentWorktreeSnapshot(id, t, false)
			t.close(id)
		}
	}
}

func (r *Runtime) agentTreeLocked(ctx context.Context, parent, id string) (*agentTree, error) {
	if _, err := r.agentSession(ctx, parent, id); err != nil {
		return nil, err
	}
	tree := r.agentScopes[id].tree
	if tree == nil {
		return nil, errors.New("no pending worktree for this child")
	}
	if r.background[id] != nil || r.engine.Running(id) {
		return nil, engine.ErrSessionBusy
	}
	return tree, nil
}

func (r *Runtime) AgentChanges(ctx context.Context, parent, id string) (string, string, error) {
	r.agentMu.Lock()
	defer r.agentMu.Unlock()
	tree, err := r.agentTreeLocked(ctx, parent, id)
	if err != nil {
		return "", "", err
	}
	_, preview, key := tree.review()
	preview, _ = r.Redactor.RedactString(preview)
	return preview, key, nil
}

func (r *Runtime) ResolveAgent(ctx context.Context, parent, id, key string, merge bool) error {
	if config.IsReadOnlyMode(r.Policy.SessionMode(parent)) {
		return errors.New("read-only session")
	}
	r.agentMu.Lock()
	tree, err := r.agentTreeLocked(ctx, parent, id)
	if err != nil {
		r.agentMu.Unlock()
		return err
	}
	scope, hadScope := r.agentScopes[id]
	batch, _, digest := tree.review()
	if key != digest {
		r.agentMu.Unlock()
		return errors.New("review is stale; inspect the latest changes")
	}
	if merge && len(batch) > 0 {
		for _, c := range batch {
			rel, err := workspace.Relative(tree.parent, c.Path)
			if err != nil {
				r.agentMu.Unlock()
				return err
			}
			if decision, reason := r.Policy.Evaluate(parent, "merge_agent", protocol.RiskWrite, map[string]any{"path": rel}); decision == security.DecisionDeny {
				r.agentMu.Unlock()
				return errors.New(reason)
			}
		}
	}
	delete(r.agentScopes, id)
	r.agentMu.Unlock()

	if merge && len(batch) > 0 {
		if err := r.engine.ApplyReviewed(ctx, parent, batch); err != nil {
			if hadScope {
				r.agentMu.Lock()
				r.agentScopes[id] = scope
				r.agentMu.Unlock()
			}
			return err
		}
	}
	r.persistAgentWorktreeSnapshot(id, tree, merge)
	r.Shells.CloseSession(id)
	if err := tree.remove(); err != nil {
		return fmt.Errorf("decision applied; worktree cleanup failed at %s: %w", tree.dir, err)
	}
	return nil
}
