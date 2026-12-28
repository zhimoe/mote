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

func setTestIdleTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := defaultStreamIdleTimeout
	defaultStreamIdleTimeout = d
	t.Cleanup(func() { defaultStreamIdleTimeout = prev })
}

func TestStreamIdleWatchdogAllowsActiveLongStream(t *testing.T) {
	setTestIdleTimeout(t, 120*time.Millisecond)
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
		ProviderName: "openai",
		BaseURL:      srv.URL,
		Client:       srv.Client(),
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
	setTestIdleTimeout(t, 80*time.Millisecond)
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

	p, err := NewProvider(config.ProviderProfile{
		Provider: config.ProviderOpenAI,
		BaseURL:  srv.URL,
		Model:    "gpt-4.1",
	}, "key", srv.Client())
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	rp, ok := p.(*RetryProvider)
	if !ok {
		t.Fatalf("expected *RetryProvider, got %T", p)
	}
	rp.BaseDelay = time.Millisecond

	var deltas strings.Builder
	_, err = p.Stream(t.Context(), Request{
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

func TestStreamIdleWatchdogRetriesPreHeaderStall(t *testing.T) {
	setTestIdleTimeout(t, 80*time.Millisecond)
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

	p, err := NewProvider(config.ProviderProfile{
		Provider: config.ProviderOpenAI,
		BaseURL:  srv.URL,
		Model:    "gpt-4.1",
	}, "key", srv.Client())
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	rp, ok := p.(*RetryProvider)
	if !ok {
		t.Fatalf("expected *RetryProvider, got %T", p)
	}
	rp.BaseDelay = time.Millisecond
	rp.MaxAttempts = 3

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

func TestStreamIdleWatchdogPreservesCallerCancel(t *testing.T) {
	setTestIdleTimeout(t, 5*time.Second)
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
		ProviderName: "openai",
		BaseURL:      srv.URL,
		Client:       srv.Client(),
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
