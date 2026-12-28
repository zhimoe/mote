package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// defaultStreamIdleTimeout bounds how long an LLM HTTP request may wait for
// response headers or go without receiving any streaming bytes when the profile
// does not specify stream_idle_timeout_sec. Active streams reset the timer on
// every chunk read, so long turns and long responses never time out while
// making progress.
const defaultStreamIdleTimeout = 5 * time.Minute

func resolveStreamIdleTimeout(d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return defaultStreamIdleTimeout
}

type streamIdleError struct {
	timeout time.Duration
}

func (e *streamIdleError) Error() string {
	return fmt.Sprintf("LLM stream stalled: no data received for %s", e.timeout)
}

func (e *streamIdleError) Unwrap() error {
	return context.DeadlineExceeded
}

type streamWatchdog struct {
	parent  context.Context
	ctx     context.Context
	cancel  context.CancelCauseFunc
	timeout time.Duration

	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
}

func newStreamWatchdog(parent context.Context, timeout time.Duration) *streamWatchdog {
	ctx, cancel := context.WithCancelCause(parent)
	w := &streamWatchdog{
		parent:  parent,
		ctx:     ctx,
		cancel:  cancel,
		timeout: timeout,
	}
	if timeout > 0 {
		w.timer = time.AfterFunc(timeout, func() {
			cancel(&streamIdleError{timeout: timeout})
		})
	}
	return w
}

func (w *streamWatchdog) touch() {
	if w == nil || w.timeout <= 0 {
		return
	}
	w.mu.Lock()
	if !w.stopped && w.timer != nil {
		w.timer.Reset(w.timeout)
	}
	w.mu.Unlock()
}

func (w *streamWatchdog) stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
	}
	w.mu.Unlock()
	w.cancel(nil)
}

func (w *streamWatchdog) wrapReader(r io.Reader) io.Reader {
	if w == nil || w.timeout <= 0 || r == nil {
		return r
	}
	w.touch()
	return &idleTimeoutReader{r: r, w: w}
}

// wrapErr replaces a request-scoped cancellation error with the idle timeout
// cause when the watchdog fired while the caller's context was still active.
func (w *streamWatchdog) wrapErr(err error) error {
	if err == nil || w == nil || w.parent.Err() != nil {
		return err
	}
	if idleErr, ok := errors.AsType[*streamIdleError](context.Cause(w.ctx)); ok {
		return idleErr
	}
	return err
}

type idleTimeoutReader struct {
	r io.Reader
	w *streamWatchdog
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.w.touch()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, r.w.wrapErr(err)
	}
	return n, err
}
