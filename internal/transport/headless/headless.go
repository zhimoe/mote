package headless

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
	"golang.org/x/term"
)

// Options configures a headless one-shot run.
type Options struct {
	Goal         bool
	Verify       string
	SessionID    string
	ApprovalMode string
	Prompt       string
	Images       []protocol.ImageAttachment
	OutputFormat string // "text" | "json" | "stream-json"
	OutputFile   string
	OutputSchema string
	ShowThoughts bool
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer
}

// Run executes a single turn in headless / pipe mode.
func Run(ctx context.Context, rt *runtime.Runtime, opts Options) (protocol.TurnTrace, error) {
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	format := cmp.Or(strings.ToLower(opts.OutputFormat), "text")

	if format != "text" && format != "json" && format != "stream-json" {
		return protocol.TurnTrace{}, fmt.Errorf("invalid output format %q", format)
	}
	var schema string
	if arg := strings.TrimSpace(opts.OutputSchema); arg != "" {
		data := []byte(arg)
		if !strings.HasPrefix(arg, "{") && arg != "true" && arg != "false" {
			var err error
			data, err = os.ReadFile(arg)
			if err != nil {
				return protocol.TurnTrace{}, fmt.Errorf("read output schema: %w", err)
			}
		}
		schema = string(data)
	}

	effectiveMode := rt.Policy.SessionMode(opts.SessionID)
	if opts.SessionID != "" {
		if sess, err := rt.Store.GetSession(ctx, opts.SessionID); err == nil && sess.PermissionMode != "" {
			effectiveMode = sess.PermissionMode
		}
	}
	if opts.ApprovalMode != "" && !config.IsReadOnlyMode(effectiveMode) {
		if parsedMode, err := config.ParsePermissionMode(opts.ApprovalMode); err == nil {
			effectiveMode = parsedMode
		}
	}

	isInteractive := isInteractiveTerminal(stdin, stderr)
	var interactiveHook protocol.ApprovalHook
	if isInteractive {
		reader := bufio.NewReader(stdin)
		var promptMu sync.Mutex
		interactiveHook = protocol.ApprovalHookFunc(func(ctx context.Context, req protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
			promptMu.Lock()
			defer promptMu.Unlock()
			if err := ctx.Err(); err != nil {
				return protocol.ApprovalDecision{}, err
			}
			fmt.Fprintf(stderr, "\n[Approval Required] %s (%s)\n", req.ToolName, req.RiskLevel)
			if req.Reason != "" {
				fmt.Fprintf(stderr, "Reason: %s\n", req.Reason)
			}
			if req.Diff != "" {
				fmt.Fprintln(stderr, req.Diff)
			} else if len(req.Args) > 0 {
				fmt.Fprintf(stderr, "Args: %s\n", protocol.MarshalJSONString(req.Args))
			}
			fmt.Fprint(stderr, "Allow? [y]es / [a]lways for identical arguments / [n]o: ")
			type readRes struct {
				line string
				err  error
			}
			ch := make(chan readRes, 1)
			go func() {
				line, rErr := reader.ReadString('\n')
				ch <- readRes{line: line, err: rErr}
			}()
			select {
			case <-ctx.Done():
				return protocol.ApprovalDecision{}, ctx.Err()
			case res := <-ch:
				ans := strings.ToLower(strings.TrimSpace(res.line))
				switch ans {
				case "y", "yes":
					return protocol.ApprovalDecision{Approved: true}, nil
				case "a", "always":
					return protocol.ApprovalDecision{Approved: true, AlwaysAllow: true}, nil
				default:
					return protocol.ApprovalDecision{Approved: false, Reason: "denied on stdin"}, nil
				}
			}
		})
	}

	var approvalHook protocol.ApprovalHook
	if effectiveMode == "yolo" {
		// Yolo already allows ordinary file and shell operations in the policy
		// engine. Remaining approvals (explicit ask rules, sensitive files or
		// credential commands, and browser eval/download) need a human and are
		// never auto-approved when headless.
		approvalHook = protocol.ApprovalHookFunc(func(ctx context.Context, req protocol.ApprovalRequest) (protocol.ApprovalDecision, error) {
			if interactiveHook != nil {
				return interactiveHook.RequestApproval(ctx, req)
			}
			reason := "sensitive operation requires interactive approval"
			switch {
			case strings.HasPrefix(req.Reason, "matched ask rule"):
				reason = "explicit ask rule requires interactive approval"
			case req.ToolName == "browser":
				reason = "browser action requires interactive approval"
			}
			return protocol.ApprovalDecision{Approved: false, Reason: reason}, nil
		})
	} else {
		approvalHook = interactiveHook
	}

	var (
		stepText     strings.Builder
		lastStepText string
		lastChar     byte
		anyText      bool
		emitMu       sync.Mutex
		emitErr      error
	)
	emit := func(ev protocol.Event) {
		emitMu.Lock()
		defer emitMu.Unlock()
		switch ev.Type {
		case protocol.EventTextDelta:
			if ev.Payload["subagent_id"] == nil {
				text, _ := ev.Payload["text"].(string)
				if text != "" {
					stepText.WriteString(text)
					lastChar = text[len(text)-1]
					anyText = true
				}
			}
		case protocol.EventToolCallStart:
			if ev.Payload["subagent_id"] == nil && stepText.Len() > 0 {
				lastStepText = stepText.String()
				stepText.Reset()
			}
		}
		switch format {
		case "stream-json":
			b, err := json.Marshal(ev)
			if err == nil {
				_, err = fmt.Fprintln(stdout, string(b))
			}
			if emitErr == nil {
				emitErr = err
			}
		case "text":
			switch ev.Type {
			case protocol.EventThinkingDelta:
				if opts.ShowThoughts {
					if s, ok := ev.Payload["text"].(string); ok {
						fmt.Fprint(stderr, s)
					}
				}
			case protocol.EventTextDelta:
				if s, ok := ev.Payload["text"].(string); ok {
					fmt.Fprint(stdout, s)

				}
			case protocol.EventToolCallStart:
				fmt.Fprintf(stderr, "\n[tool] %v\n", ev.Payload["tool_name"])
			case protocol.EventNotice:
				if msg, ok := ev.Payload["message"].(string); ok && strings.TrimSpace(msg) != "" {
					if _, err := fmt.Fprintf(stderr, "\n[notice] %s\n", msg); err != nil {
						emitErr = errors.Join(emitErr, err)
					}
				}
			case protocol.EventError:
				fmt.Fprintf(stderr, "\n[error] %v\n", ev.Payload["error"])
			}
		}
	}

	sid := strings.TrimSpace(opts.SessionID)
	if sid == "" {
		sid = uuid.New().String()
	}
	if opts.Goal {
		if len(opts.Images) > 0 || schema != "" {
			return protocol.TurnTrace{}, fmt.Errorf("goal mode requires text input without output schema")
		}
		st, err := rt.RunGoal(ctx, runtime.GoalSpec{SessionID: sid, Goal: opts.Prompt, VerifyCommand: opts.Verify, ApprovalMode: opts.ApprovalMode, NoBackground: true, TurnTimeoutSec: rt.UnattendedTurnTimeoutSec(), ApprovalHook: approvalHook}, emit)
		b, encodeErr := json.Marshal(st)
		if encodeErr != nil {
			return protocol.TurnTrace{}, encodeErr
		}
		switch format {
		case "json":
			_, emitErr = fmt.Fprintln(stdout, string(b))
		case "text":
			_, writeErr := fmt.Fprintln(stdout)
			emitErr = errors.Join(emitErr, writeErr)
		}
		if err == nil && st.Status != runtime.GoalCompleted {
			if st.LastError != "" {
				err = fmt.Errorf("goal did not complete (%s): %s", st.Status, st.LastError)
			} else {
				err = fmt.Errorf("goal did not complete (%s)", st.Status)
			}
		}
		if opts.OutputFile != "" && err == nil {
			err = atomicWriteFile(opts.OutputFile, b)
		}
		return protocol.TurnTrace{SessionID: sid, Steps: st.TotalSteps, ToolCalls: st.TotalToolCalls, Usage: st.Usage}, errors.Join(err, emitErr)
	}
	decision, subErr := rt.SubmitInput(ctx, runtime.SubmitInput{
		SessionID:    sid,
		Text:         opts.Prompt,
		Images:       opts.Images,
		OutputSchema: schema,
		Mode:         runtime.SubmitStartOrReject,
	})
	if subErr != nil {
		return protocol.TurnTrace{}, fmt.Errorf("turn rejected: %s", cmp.Or(decision.Reason, subErr.Error()))
	}
	defer rt.FinishTurn(sid, decision.TurnID)
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	rt.AttachTurnCancel(sid, decision.TurnID, cancel)
	trace, err := rt.RunTurn(turnCtx, runtime.TurnInput{
		OutputSchema: schema, SessionID: sid, TurnID: decision.TurnID, ApprovalMode: opts.ApprovalMode,
		Prompt:         opts.Prompt,
		Images:         opts.Images,
		ExpandMentions: true,
		NoBackground:   true,
		TimeoutSec:     rt.UnattendedTurnTimeoutSec(),
		ApprovalHook:   approvalHook,
	}, emit)

	if format == "text" && anyText && lastChar != '\n' {
		fmt.Fprintln(stdout)
	}

	finalOut := stepText.String()
	if finalOut == "" {
		finalOut = lastStepText
	}
	finalOut = strings.ToValidUTF8(finalOut, "\uFFFD")

	if err == nil && emitErr != nil {
		return trace, fmt.Errorf("stream output: %w", emitErr)
	}
	if format == "json" {
		payload := map[string]any{
			"session_id": trace.SessionID,
			"turn_id":    trace.TurnID,
			"output":     finalOut,
			"final_text": finalOut,
			"trace":      trace,
		}
		if err != nil {
			payload["error"] = strings.ToValidUTF8(err.Error(), "\uFFFD")
		}
		b, encodeErr := json.Marshal(payload)
		if encodeErr != nil {
			return trace, encodeErr
		}
		if _, writeErr := fmt.Fprintln(stdout, string(b)); writeErr != nil {
			return trace, writeErr
		}
	}

	if opts.OutputFile != "" && err == nil {
		if wErr := atomicWriteFile(opts.OutputFile, []byte(finalOut)); wErr != nil {
			return trace, wErr
		}
	}
	return trace, err
}

func isInteractiveTerminal(stdin io.Reader, stderr io.Writer) bool {
	if os.Getenv("CI") != "" {
		return false
	}
	inFile, okIn := stdin.(*os.File)
	errFile, okErr := stderr.(*os.File)
	return okIn && okErr && term.IsTerminal(int(inFile.Fd())) && term.IsTerminal(int(errFile.Fd()))
}

func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".mote-out-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}
