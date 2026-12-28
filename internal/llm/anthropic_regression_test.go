package llm

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/protocol"
)

func TestAnthropicMergesConsecutiveUserAndToolMessages(t *testing.T) {
	var seenRoles []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, m := range req.Messages {
			seenRoles = append(seenRoles, m.Role)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_start\",\"index\":1000000000,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n")
	}))
	defer srv.Close()

	p := &AnthropicProvider{BaseURL: srv.URL, APIKey: "test-key", Client: srv.Client()}
	start := time.Now()
	resp, err := p.Stream(t.Context(), Request{
		Model: "claude-sonnet-4-6",
		Messages: []protocol.Message{
			{Role: protocol.RoleUser, Content: "compaction summary"},
			{Role: protocol.RoleUser, Content: "active user task"},
			{Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "read_file"}}},
			{Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Content: "file"}},
			{Role: protocol.RoleUser, Content: "mid-turn steer"},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("sparse index took too long: %v", time.Since(start))
	}
	if resp.Text != "ok" {
		t.Fatalf("text = %q, want ok", resp.Text)
	}
	if len(seenRoles) < 3 {
		t.Fatalf("expected merged non-empty seenRoles slice, got %v", seenRoles)
	}
	for i := 1; i < len(seenRoles); i++ {
		if seenRoles[i] == seenRoles[i-1] {
			t.Fatalf("consecutive identical roles sent to Anthropic: %v", seenRoles)
		}
	}
}

func TestAnthropicSSEOverloadedRetries(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = io.WriteString(w, "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"recovered\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
	}))
	defer srv.Close()

	rp := &RetryProvider{
		Inner:       &AnthropicProvider{BaseURL: srv.URL, APIKey: "test-key", Client: srv.Client()},
		MaxAttempts: 2,
		BaseDelay:   time.Millisecond,
		MaxDelay:    5 * time.Millisecond,
	}
	resp, err := rp.Stream(t.Context(), Request{
		Model:    "claude-sonnet-4-6",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "hi"}},
	}, nil)
	if err != nil || resp.Text != "recovered" {
		t.Fatalf("RetryProvider = (%q, %v), attempts=%d", resp.Text, err, attempts.Load())
	}
}

func TestClassifyHTTPStatusValidUTF8Truncation(t *testing.T) {
	body := strings.Repeat("错误", 300) // 1800 bytes of multi-byte UTF-8
	apiErr := ClassifyHTTPStatus("openai", http.StatusBadRequest, nil, body)
	if !utf8.ValidString(apiErr.Message) {
		t.Fatalf("truncated error message is invalid UTF-8: %q", apiErr.Message)
	}
}
