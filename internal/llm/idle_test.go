package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestStreamIdleWatchdogAllowsActiveLongStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for _, tok := range []string{"a", "b", "c", "d", "e"} {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(45 * time.Millisecond):
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", tok)
			_ = rc.Flush()
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		_ = rc.Flush()
	}))
	defer srv.Close()

	p := &OpenAIProvider{
		ProviderName:      "openai",
		BaseURL:           srv.URL,
		Client:            srv.Client(),
		StreamIdleTimeout: 120 * time.Millisecond,
	}
	resp, err := p.Stream(t.Context(), Request{
		Model:    "gpt-4.1",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "stream slowly"}},
	}, nil)
	if err != nil {
		t.Fatalf("expected active stream exceeding idle timeout in total duration to succeed, got %v", err)
	}
	if resp.Text != "abcde" {
		t.Fatalf("resp.Text = %q, want abcde", resp.Text)
	}
}

func TestStreamIdleWatchdogAbortsMidStreamStall(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		_ = rc.Flush()
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	defer srv.Close()
	defer close(done)

	p := &RetryProvider{
		Inner: &OpenAIProvider{
			ProviderName:      "openai",
			BaseURL:           srv.URL,
			Client:            srv.Client(),
			StreamIdleTimeout: 80 * time.Millisecond,
		},
		MaxAttempts: 5,
		BaseDelay:   time.Millisecond,
	}

	var deltas strings.Builder
	_, err := p.Stream(t.Context(), Request{
		Model:    "gpt-4.1",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "stall mid stream"}},
	}, func(d Delta) { deltas.WriteString(d.Text) })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on stalled stream, got %v", err)
	}
	if !strings.Contains(err.Error(), "LLM stream stalled") {
		t.Fatalf("expected clear stall message, got %q", err.Error())
	}
	if deltas.String() != "partial" {
		t.Fatalf("deltas = %q, want partial (no duplicate retry after emit)", deltas.String())
	}
}

func TestStreamIdleWatchdogRetriesPreHeaderStallOnce(t *testing.T) {
	var attempts atomic.Int32
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			select {
			case <-r.Context().Done():
			case <-done:
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	defer close(done)

	p := &RetryProvider{
		Inner: &OpenAIProvider{
			ProviderName:      "openai",
			BaseURL:           srv.URL,
			Client:            srv.Client(),
			StreamIdleTimeout: 80 * time.Millisecond,
		},
		MaxAttempts: 5,
		BaseDelay:   time.Millisecond,
	}

	resp, err := p.Stream(t.Context(), Request{
		Model:    "gpt-4.1",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "retry stall"}},
	}, nil)
	if err != nil {
		t.Fatalf("expected retry after pre-header stall to succeed, got %v", err)
	}
	if resp.Text != "recovered" || attempts.Load() != 2 {
		t.Fatalf("resp=%q attempts=%d, want recovered / 2", resp.Text, attempts.Load())
	}
}

func TestStreamIdleWatchdogCapsRetriesAtOne(t *testing.T) {
	var attempts atomic.Int32
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	defer srv.Close()
	defer close(done)

	p := &RetryProvider{
		Inner: &OpenAIProvider{
			ProviderName:      "openai",
			BaseURL:           srv.URL,
			Client:            srv.Client(),
			StreamIdleTimeout: 60 * time.Millisecond,
		},
		MaxAttempts: 5,
		BaseDelay:   time.Millisecond,
	}

	_, err := p.Stream(t.Context(), Request{
		Model:    "gpt-4.1",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "always stall"}},
	}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2 (initial + at most 1 idle retry)", got)
	}
}

func TestRetryProviderRetriesIncompleteThinkingStreamOnce(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if attempts.Add(1) == 1 {
			// Stream drops after thinking delta with no finish_reason.
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hmm\"}}]}\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"final answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	p := &RetryProvider{
		Inner: &OpenAIProvider{
			ProviderName: "openai",
			BaseURL:      srv.URL,
			Client:       srv.Client(),
		},
		MaxAttempts: 4,
		BaseDelay:   time.Millisecond,
	}

	resp, err := p.Stream(t.Context(), Request{
		Model:    "gpt-4.1",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "test"}},
	}, nil)
	if err != nil {
		t.Fatalf("expected retry after thinking-only incomplete stream to succeed, got %v", err)
	}
	if resp.Text != "final answer" || attempts.Load() != 2 {
		t.Fatalf("resp=%q attempts=%d, want final answer / 2", resp.Text, attempts.Load())
	}
}

func TestRetryProviderDoesNotRetryIncompleteStreamAfterVisibleText(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"already-shown\"}}]}\n\n")
	}))
	defer srv.Close()

	p := &RetryProvider{
		Inner: &OpenAIProvider{
			ProviderName: "openai",
			BaseURL:      srv.URL,
			Client:       srv.Client(),
		},
		MaxAttempts: 4,
		BaseDelay:   time.Millisecond,
	}

	_, err := p.Stream(t.Context(), Request{
		Model:    "gpt-4.1",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "test"}},
	}, func(Delta) {})
	if err == nil || !strings.Contains(err.Error(), "missing stop reason") {
		t.Fatalf("expected incomplete stream error, got %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 (must not duplicate already-emitted text)", attempts.Load())
	}
}

func TestNewProviderWiresProfileStreamIdleTimeout(t *testing.T) {
	p, err := NewProvider(config.ProviderProfile{
		Provider:             config.ProviderOpenAI,
		BaseURL:              "https://example.invalid/v1",
		Model:                "o3-pro",
		StreamIdleTimeoutSec: 900,
	}, "key", nil)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	rp, ok := p.(*RetryProvider)
	if !ok {
		t.Fatalf("expected *RetryProvider, got %T", p)
	}
	ad, ok := rp.Inner.(*adaptive)
	if !ok {
		t.Fatalf("expected *adaptive, got %T", rp.Inner)
	}
	oai, ok := ad.Provider.(*OpenAIProvider)
	if !ok {
		t.Fatalf("expected *OpenAIProvider, got %T", ad.Provider)
	}
	if oai.StreamIdleTimeout != 900*time.Second {
		t.Fatalf("StreamIdleTimeout = %s, want 15m0s", oai.StreamIdleTimeout)
	}
}

func TestStreamIdleWatchdogPreservesCallerCancel(t *testing.T) {
	started := make(chan struct{})
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	defer srv.Close()
	defer close(done)

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		cancel()
	}()

	p := &OpenAIProvider{
		ProviderName:      "openai",
		BaseURL:           srv.URL,
		Client:            srv.Client(),
		StreamIdleTimeout: 5 * time.Second,
	}
	_, err := p.Stream(ctx, Request{
		Model:    "gpt-4.1",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "cancel"}},
	}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if strings.Contains(err.Error(), "LLM stream stalled") {
		t.Fatalf("caller cancel must not be reported as stream stall: %v", err)
	}
}
