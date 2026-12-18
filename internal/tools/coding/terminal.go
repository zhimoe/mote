package coding

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/proc"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
)

// streamWriter drains both command pipes even after the display budget is spent.
type streamWriter struct {
	target  *proc.BoundedBuffer
	mu      *sync.Mutex
	emit    func(string, string)
	channel string
	left    int
	pending []byte
	last    time.Time
}

func (w *streamWriter) Write(data []byte) (int, error) {
	n, err := w.target.Write(data)
	w.mu.Lock()
	defer w.mu.Unlock()
	used := min(len(data), w.left)
	w.pending = append(w.pending, data[:used]...)
	w.left -= used
	if time.Since(w.last) >= 150*time.Millisecond {
		w.flush(false)
	}
	return n, err
}
func (w *streamWriter) flush(final bool) {
	n := len(w.pending)
	if !final {
		if n > 0 {
			start := n - 1
			for start > 0 && !utf8.RuneStart(w.pending[start]) && n-start < utf8.UTFMax {
				start--
			}
			if !utf8.FullRune(w.pending[start:]) {
				n = start
			}
		}
	}
	if n > 0 {
		w.emit(w.channel, strings.ToValidUTF8(string(w.pending[:n]), "�"))
		w.pending = w.pending[n:]
		w.last = time.Now()
	}
}

func streamCommand(ctx context.Context, cmd *exec.Cmd, out *proc.BoundedBuffer) func() {
	sink := tools.OutputSink(ctx)
	if sink == nil {
		cmd.Stdout = out
		cmd.Stderr = out
		return func() {}
	}
	var mu sync.Mutex
	writer := func(name string) *streamWriter {
		return &streamWriter{target: out, mu: &mu, emit: sink, channel: name, left: 64 << 10}
	}
	stdout, stderr := writer("stdout"), writer("stderr")
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				mu.Lock()
				stdout.flush(false)
				stderr.flush(false)
				mu.Unlock()
			}
		}
	}()
	return func() { close(stop); <-done; stdout.flush(true); stderr.flush(true) }
}

func (m *ShellManager) WriteInput(ctx context.Context, owner, id, data string, eof bool) error {
	m.mu.Lock()
	job := m.jobs[id]
	m.mu.Unlock()
	if job == nil || job.owner != owner {
		return fmt.Errorf("unknown job_id %q", id)
	}
	if len(data) > 4096 {
		return fmt.Errorf("input exceeds 4096 bytes")
	}
	job.mu.Lock()
	in, done, tty := job.input, job.done, job.tty
	job.mu.Unlock()
	if in == nil || done {
		return fmt.Errorf("job has no open input")
	}
	job.inputMu.Lock()
	defer job.inputMu.Unlock()
	result := make(chan error, 1)
	go func() {
		_, err := io.WriteString(in, data)
		if err == nil && eof {
			if tty {
				_, err = io.WriteString(in, "\x04")
			} else {
				err = in.Close()
			}
		}
		result <- err
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		job.cancel()
		return ctx.Err()
	case <-time.After(5 * time.Second):
		job.cancel()
		return fmt.Errorf("input timed out; stopped job")
	}
}

func registerInput(reg *tools.Registry, m *ShellManager) {
	reg.MustRegister(&tools.FuncTool{ToolName: "write_stdin", Risk: protocol.RiskExec,
		PromptSnippet: "Send input or EOF to an interactive background job",
		ToolDesc:      "Send exact text (include newline to submit) or EOF to an owned interactive background command. Do not send credentials.",
		ToolParams:    map[string]any{"type": "object", "properties": map[string]any{"job_id": map[string]any{"type": "string"}, "text": map[string]any{"type": "string"}, "eof": map[string]any{"type": "boolean"}}, "required": []string{"job_id", "text"}},
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			eof, _ := args["eof"].(bool)
			if err := m.WriteInput(ctx, tools.SessionID(ctx), stringArg(args, "job_id"), stringArg(args, "text"), eof); err != nil {
				return "", err
			}
			return "Input sent", nil
		}})
}
