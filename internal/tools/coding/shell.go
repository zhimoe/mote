package coding

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/sandbox"
	"github.com/zhimoe/mote/internal/tools"
	ws "github.com/zhimoe/mote/internal/workspace"
)

// CommandError carries structured status, exit code, and bounded output for failed shell commands.
type CommandError struct {
	Status   string // "exit_error" | "timeout" | "error"
	ExitCode int
	Output   string
	Err      error
}

func (e *CommandError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "command failed (status=%s exit_code=%d): %v", e.Status, e.ExitCode, e.Err)
	if strings.TrimSpace(e.Output) != "" {
		b.WriteByte('\n')
		b.WriteString(e.Output)
	}
	return b.String()
}

func (e *CommandError) Unwrap() error { return e.Err }

const (
	defaultMaxShellOutputBytes = 256 * 1024
	defaultMaxRetainedJobs     = 32
)

type bgJob struct {
	input      io.WriteCloser
	inputMu    sync.Mutex
	tty        bool
	owner      string
	id         string
	command    string
	cmd        *exec.Cmd
	cancel     context.CancelFunc
	mu         sync.Mutex
	buf        *proc.BoundedBuffer
	done       bool
	timedOut   bool
	exitErr    error
	startedAt  time.Time
	finishedAt time.Time
}

// ShellManager tracks background shell jobs with bounded output and finished-job retention.
type ShellManager struct {
	OnJobExit      func(sessionID, jobID, command, status string)
	background     sync.WaitGroup
	closed         bool
	second         time.Duration
	mu             sync.Mutex
	jobs           map[string]*bgJob
	maxOutputBytes int
	maxRetained    int
}

func NewShellManager() *ShellManager {
	return &ShellManager{
		second:         time.Second,
		jobs:           make(map[string]*bgJob),
		maxOutputBytes: defaultMaxShellOutputBytes,
		maxRetained:    defaultMaxRetainedJobs,
	}
}

func (m *ShellManager) outputLimit() int {
	if m == nil || m.maxOutputBytes <= 0 {
		return defaultMaxShellOutputBytes
	}
	return m.maxOutputBytes
}

func (m *ShellManager) pruneCompletedLocked() {
	limit := m.maxRetained
	if limit <= 0 {
		limit = defaultMaxRetainedJobs
	}
	for len(m.jobs) > limit {
		var oldestID string
		var oldestTime time.Time
		for id, j := range m.jobs {
			j.mu.Lock()
			done := j.done
			ft := j.finishedAt
			j.mu.Unlock()
			if !done {
				continue
			}
			if oldestID == "" || ft.Before(oldestTime) {
				oldestID = id
				oldestTime = ft
			}
		}
		if oldestID == "" {
			break
		}
		delete(m.jobs, oldestID)
	}
}

func (m *ShellManager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	for _, j := range m.jobs {
		j.cancel()
	}
	clear(m.jobs)
	m.mu.Unlock()
	m.background.Wait()
}

// RegisterShell registers run_command, bash_output, and kill_shell with OS sandbox support.
func RegisterShell(reg *tools.Registry, workspace string, sb *sandbox.Sandbox, mgr *ShellManager) {
	if mgr == nil {
		mgr = NewShellManager()
	}

	registerInput(reg, mgr)
	reg.MustRegister(&tools.FuncTool{
		ToolName:      "run_command",
		PromptSnippet: "Run a shell command in the workspace", PromptGuidelines: []string{"Use run_command for builds, tests, and shell tasks; foreground by default, background=true only for servers, watchers, or non-terminating commands.", "Prefer dedicated file tools over shell cat/sed for reading and editing files."},
		ToolDesc: "Execute a shell command inside the workspace (respecting the active OS sandbox). Foreground by default; use background=true only for servers, watchers, or commands that do not finish. Supports optional timeout_sec.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":     map[string]any{"type": "string", "description": "Shell command to execute"},
				"cwd":         map[string]any{"type": "string", "description": "Working directory (default workspace)"},
				"timeout_sec": map[string]any{"type": "integer", "description": "Timeout in seconds (default 60 for foreground commands; background jobs run until finished or killed unless timeout_sec > 0 is explicitly specified)"},
				"interactive": map[string]any{"type": "boolean", "description": "Keep stdin open for write_stdin (background only)"},
				"tty":         map[string]any{"type": "boolean", "description": "Use an interactive PTY (Unix background only). Run sh -i for a persistent shell."},
				"background":  map[string]any{"type": "boolean", "description": "Run in background and return job_id"},
			},
			"required": []string{"command"},
		},
		Risk:     protocol.RiskExec,
		Parallel: false,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			command := stringArg(args, "command")
			if strings.TrimSpace(command) == "" {
				return "", fmt.Errorf("command is required")
			}
			rawCwd := strings.TrimSpace(stringArg(args, "cwd"))
			fullAccess := tools.FullAccess(ctx)
			runSB := sb
			if fullAccess && (sb == nil || !sb.Cfg.NoNetwork) {
				runSB = nil
			}
			var cwd, logicalCwd string
			root, err := filepath.EvalSymlinks(workspace)
			if err != nil {
				return "", err
			}
			rel, relErr := ws.Relative(workspace, rawCwd)
			if relErr == nil {
				cwd, err = filepath.EvalSymlinks(filepath.Join(root, rel))
				if err != nil {
					return "", err
				}
				if !fullAccess {
					if _, err = ws.Relative(root, cwd); err != nil {
						return "", err
					}
				}
				logicalCwd = resolveLogicalShellCwd(workspace, root, rel, cwd, runSB)
			} else if fullAccess && rawCwd != "" {
				target := rawCwd
				if !filepath.IsAbs(target) {
					target = filepath.Join(workspace, target)
				}
				cwd, err = filepath.EvalSymlinks(target)
				if err != nil {
					return "", err
				}
				info, statErr := os.Stat(cwd)
				if statErr != nil {
					return "", statErr
				}
				if !info.IsDir() {
					return "", fmt.Errorf("cwd %q is not a directory", rawCwd)
				}
				logicalCwd = filepath.Clean(target)
			} else {
				return "", relErr
			}
			if sb != nil {
				waitCtx, waitCancel := context.WithTimeout(ctx, 90*time.Second)
				sb.WaitRuntimeEnv(waitCtx)
				waitCancel()
			}
			rawTimeoutSec := intArg(args, "timeout_sec", 0)
			bg, _ := args["background"].(bool)

			tty, _ := args["tty"].(bool)
			interactive, _ := args["interactive"].(bool)
			if !bg && (tty || interactive) {
				return "", errors.New("tty and interactive require background=true")
			}
			if bg {
				var (
					bgCtx  context.Context
					cancel context.CancelFunc
				)
				if rawTimeoutSec > 0 {
					bgCtx, cancel = context.WithTimeout(context.Background(), time.Duration(rawTimeoutSec)*mgr.second)
				} else {
					bgCtx, cancel = context.WithCancel(context.Background())
				}
				cmd, err := buildShellCommand(bgCtx, runSB, command)
				if err != nil {
					cancel()
					return "", err
				}
				if runSB == nil && sb != nil {
					cmd.Env = sb.HostEnv()
				}
				cmd.Dir = cwd
				if logicalCwd != "" {
					cmd.Env = sandbox.MergeEnvironment(cmd.Env, []string{"PWD=" + logicalCwd})
				}
				outBuf := proc.NewTailBuffer(mgr.outputLimit())
				job := &bgJob{owner: tools.SessionID(ctx), id: uuid.New().String(), command: command, cmd: cmd, cancel: cancel, buf: outBuf, startedAt: time.Now().UTC()}
				cmd.WaitDelay = time.Second
				closeTerminal := func() {}
				if tty {
					job.tty = true
					job.input, closeTerminal, err = startTerminal(cmd, outBuf)
				} else {
					cmd.Stdout = outBuf
					cmd.Stderr = outBuf
					if interactive {
						job.input, err = cmd.StdinPipe()
					}
					if err == nil {
						err = cmd.Start()
					}
				}
				if err != nil {
					if job.input != nil {
						job.input.Close()
					}
					cancel()
					return "", err
				}
				_ = proc.AttachGroup(cmd)
				mgr.mu.Lock()
				if mgr.closed {
					mgr.mu.Unlock()
					cancel()
					if killErr := proc.KillGroup(cmd); killErr != nil {
						slog.Debug("kill background command on closed manager", "error", killErr)
					}
					closeTerminal()
					if waitErr := cmd.Wait(); waitErr != nil {
						slog.Debug("wait background command on closed manager", "error", waitErr)
					}
					proc.ReleaseGroup(cmd)
					return "", errors.New("shell manager closed")
				}
				mgr.jobs[job.id] = job
				mgr.pruneCompletedLocked()
				mgr.background.Go(func() {
					defer proc.ReleaseGroup(cmd)
					err := cmd.Wait()
					timedOut := errors.Is(bgCtx.Err(), context.DeadlineExceeded)
					cancel()
					_ = proc.KillGroup(cmd)
					closeTerminal()
					job.mu.Lock()
					job.done = true
					job.timedOut = timedOut
					job.exitErr = err
					job.finishedAt = time.Now().UTC()
					job.mu.Unlock()
					mgr.mu.Lock()
					closedNow := mgr.closed
					onExit := mgr.OnJobExit
					mgr.pruneCompletedLocked()
					mgr.mu.Unlock()
					if !closedNow && onExit != nil && job.owner != "" {
						status := "exited (0)"
						if timedOut {
							status = "timed_out"
						} else if err != nil {
							status = fmt.Sprintf("exited (%v)", err)
						}
						onExit(job.owner, job.id, job.command, status)
					}
				})
				mgr.mu.Unlock()
				reg.Activate(ctx, "bash_output", "kill_shell", "write_stdin")
				return fmt.Sprintf("Started background job %s", job.id), nil
			}

			timeoutSec := rawTimeoutSec
			if timeoutSec <= 0 {
				timeoutSec = 60
			}
			timeout := time.Duration(timeoutSec) * mgr.second
			runCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			cmd, err := buildShellCommand(runCtx, runSB, command)
			if err != nil {
				return "", err
			}
			if runSB == nil && sb != nil {
				cmd.Env = sb.HostEnv()
			}
			cmd.Dir = cwd
			if logicalCwd != "" {
				cmd.Env = sandbox.MergeEnvironment(cmd.Env, []string{"PWD=" + logicalCwd})
			}
			outBuf := proc.NewBoundedBuffer(mgr.outputLimit())
			cmd.WaitDelay = time.Second
			finishOutput := streamCommand(ctx, cmd, outBuf)
			defer finishOutput()
			if err = cmd.Start(); err == nil {
				_ = proc.AttachGroup(cmd)
				err = cmd.Wait()
				_ = proc.KillGroup(cmd)
				proc.ReleaseGroup(cmd)
			}
			outStr := outBuf.String()
			if err != nil {
				cmdErr := &CommandError{
					Status:   "error",
					ExitCode: -1,
					Output:   outStr,
					Err:      err,
				}
				if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
					cmdErr.Status = "timeout"
				} else if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
					cmdErr.Status = "exit_error"
					cmdErr.ExitCode = exitErr.ExitCode()
				}
				if hint := shellRecoveryHint(cmdErr.ExitCode, outStr); hint != "" {
					if cmdErr.Output != "" && !strings.HasSuffix(cmdErr.Output, "\n") {
						cmdErr.Output += "\n"
					}
					cmdErr.Output += hint
				}
				return "", cmdErr
			}
			if outStr == "" {
				return "(no output)", nil
			}
			return outStr, nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "bash_output",
		PromptSnippet: "Read output and status of a background shell job",
		ToolDesc:      "Read output and status of a background shell job. Optional offset and limit in bytes.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"job_id": map[string]any{"type": "string", "description": "Background job ID"},
				"offset": map[string]any{"type": "integer", "minimum": 0}, "limit": map[string]any{"type": "integer", "minimum": 1},
			},
			"required": []string{"job_id"},
		},
		Risk:     protocol.RiskRead,
		Parallel: true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			id := stringArg(args, "job_id")
			mgr.mu.Lock()
			job, ok := mgr.jobs[id]
			mgr.mu.Unlock()
			if !ok || job.owner != tools.SessionID(ctx) {
				return "", fmt.Errorf("unknown job_id %q", id)
			}
			job.mu.Lock()
			defer job.mu.Unlock()
			status := "running"
			if job.done {
				if job.timedOut {
					status = "timed_out"
				} else if job.exitErr != nil {
					status = fmt.Sprintf("exited (%v)", job.exitErr)
				} else {
					status = "exited (0)"
				}
			}
			out := job.buf.String()
			start := min(len(out), max(0, intArg(args, "offset", 0)))
			end := start + min(len(out)-start, max(1, intArg(args, "limit", len(out))))
			return fmt.Sprintf("Job %s [%s]:\n%s", id, status, strings.ToValidUTF8(out[start:end], "")), nil
		},
	})

	reg.MustRegister(&tools.FuncTool{
		ToolName:      "kill_shell",
		PromptSnippet: "Terminate a background shell job",
		ToolDesc:      "Terminate a background shell job.",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"job_id": map[string]any{"type": "string", "description": "Background job ID"},
			},
			"required": []string{"job_id"},
		},
		Risk:     protocol.RiskExec,
		Parallel: false,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			id := stringArg(args, "job_id")
			mgr.mu.Lock()
			job, ok := mgr.jobs[id]
			mgr.mu.Unlock()
			if !ok || job.owner != tools.SessionID(ctx) {
				return "", fmt.Errorf("unknown job_id %q", id)
			}
			job.cancel()
			return fmt.Sprintf("Killed job %s", id), nil
		},
	})
}

func (e *CommandError) CommandStatus() (string, int) { return e.Status, e.ExitCode }

// JobInfo is a read-only snapshot of one background shell job.
type JobInfo struct {
	ID         string
	Owner      string
	Command    string
	Status     string
	ExitErr    string
	StartedAt  time.Time
	FinishedAt time.Time
}

func (m *ShellManager) jobInfoLocked(j *bgJob) JobInfo {
	j.mu.Lock()
	defer j.mu.Unlock()
	status := "running"
	if j.done {
		switch {
		case j.timedOut:
			status = "timed_out"
		case j.exitErr != nil:
			status = "failed"
		default:
			status = "done"
		}
	}
	exitErr := ""
	if j.exitErr != nil {
		exitErr = j.exitErr.Error()
	}
	return JobInfo{
		ID: j.id, Owner: j.owner, Command: j.command, Status: status,
		ExitErr: exitErr, StartedAt: j.startedAt, FinishedAt: j.finishedAt,
	}
}

// ListJobs returns background jobs owned by the given session, newest first.
func (m *ShellManager) ListJobs(owner string) []JobInfo {
	if m == nil || strings.TrimSpace(owner) == "" {
		return nil
	}
	m.mu.Lock()
	jobs := make([]*bgJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		if j.owner == owner {
			jobs = append(jobs, j)
		}
	}
	m.mu.Unlock()
	out := make([]JobInfo, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, m.jobInfoLocked(j))
	}
	slices.SortFunc(out, func(a, b JobInfo) int {
		return b.StartedAt.Compare(a.StartedAt)
	})
	return out
}

// JobOutput returns the bounded output tail and current status for an owned job.
func (m *ShellManager) JobOutput(owner, id string) (string, JobInfo, error) {
	if m == nil {
		return "", JobInfo{}, errors.New("no shell manager")
	}
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok || job.owner != owner {
		return "", JobInfo{}, fmt.Errorf("unknown job_id %q", id)
	}
	job.mu.Lock()
	out := job.buf.String()
	job.mu.Unlock()
	return out, m.jobInfoLocked(job), nil
}

// KillJob terminates an owned background job.
func (m *ShellManager) KillJob(owner, id string) error {
	if m == nil {
		return errors.New("no shell manager")
	}
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok || job.owner != owner {
		return fmt.Errorf("unknown job_id %q", id)
	}
	job.cancel()
	return nil
}

func shellRecoveryHint(exitCode int, output string) string {
	if exitCode == 127 || strings.Contains(output, "command not found") {
		return "[hint: command not found (exit 127). The binary is missing from PATH; use an available alternative tool instead of retrying it.]"
	}
	if strings.Contains(strings.ToLower(output), "operation not permitted") || strings.Contains(output, "Read-only file system") {
		return "[hint: sandbox denied the operation. Keep temporary files inside the workspace (not /tmp), and use web_fetch/web_search for network access if shell networking is restricted.]"
	}
	if strings.Contains(output, "HTTP/1.1 401") || strings.Contains(output, "HTTP/1.1 403") ||
		strings.Contains(output, "HTTP/2 401") || strings.Contains(output, "HTTP/2 403") {
		return "[hint: endpoint returned HTTP 401/403 (unauthorized/forbidden). Try another legitimate public source instead of retrying the same URL.]"
	}
	return ""
}

func samePhysicalDir(candidate, physical string) bool {
	if candidate == "" || physical == "" {
		return false
	}
	infoCand, err1 := os.Stat(candidate)
	infoPhys, err2 := os.Stat(physical)
	if err1 != nil || err2 != nil || !os.SameFile(infoCand, infoPhys) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	return err == nil && resolved == physical
}

func resolveLogicalShellCwd(workspace, root, rel, cwd string, sb *sandbox.Sandbox) string {
	if runtime.GOOS == "windows" || (sb != nil && sb.Detect().Backend == "bwrap") {
		return ""
	}
	logicalCwd := ""
	if filepath.IsAbs(workspace) {
		cand := filepath.Clean(filepath.Join(workspace, rel))
		if samePhysicalDir(cand, cwd) {
			logicalCwd = cand
		}
	} else if absWS, absErr := filepath.Abs(workspace); absErr == nil {
		cand := filepath.Clean(filepath.Join(absWS, rel))
		if samePhysicalDir(cand, cwd) {
			logicalCwd = cand
		}
	}
	if logicalCwd == "" || logicalCwd == cwd {
		if envPWD := strings.TrimSpace(os.Getenv("PWD")); filepath.IsAbs(envPWD) {
			if samePhysicalDir(envPWD, root) {
				cand := filepath.Clean(filepath.Join(envPWD, rel))
				if samePhysicalDir(cand, cwd) {
					logicalCwd = cand
				}
			} else if resolvedEnv, symErr := filepath.EvalSymlinks(envPWD); symErr == nil {
				if subRel, relErr := filepath.Rel(resolvedEnv, root); relErr == nil && filepath.IsLocal(filepath.Clean(subRel)) {
					cand := filepath.Clean(filepath.Join(envPWD, subRel, rel))
					if samePhysicalDir(cand, cwd) {
						logicalCwd = cand
					}
				}
			}
		}
	}
	return logicalCwd
}

func (m *ShellManager) CloseSession(id string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, j := range m.jobs {
		if j.owner == id {
			j.cancel()
			delete(m.jobs, key)
		}
	}
}
