package llm

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

func reasoningServer(t *testing.T, bodies *[]string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		*bodies = append(*bodies, string(data))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w, "data: [DONE]")
	}))
}

func callProvider(t *testing.T, kind config.ProviderType, model, level string, bodies *[]string) {
	t.Helper()
	srv := reasoningServer(t, bodies)
	defer srv.Close()
	p, err := NewProvider(config.ProviderProfile{
		Provider:        kind,
		BaseURL:         srv.URL,
		Model:           model,
		ReasoningEffort: level,
	}, "key", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Stream(t.Context(), Request{
		Model:           model,
		MaxTokens:       1024,
		ReasoningEffort: level,
	}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestDeepSeekThinkingPayload(t *testing.T) {
	var bodies []string
	callProvider(t, config.ProviderDeepSeek, "deepseek-flash", "high", &bodies)
	if len(bodies) != 1 {
		t.Fatalf("requests = %d", len(bodies))
	}
	body := bodies[0]
	if !strings.Contains(body, `"thinking":{"type":"enabled"}`) || !strings.Contains(body, `"reasoning_effort":"high"`) {
		t.Fatalf("enabled payload = %s", body)
	}

	bodies = nil
	callProvider(t, config.ProviderDeepSeek, "deepseek-flash", "off", &bodies)
	if body := bodies[0]; !strings.Contains(body, `"thinking":{"type":"disabled"}`) || strings.Contains(body, `"reasoning_effort"`) {
		t.Fatalf("disabled payload = %s", body)
	}

	bodies = nil
	callProvider(t, config.ProviderDeepSeek, "deepseek-chat", "high", &bodies)
	if body := bodies[0]; strings.Contains(body, `"thinking"`) || strings.Contains(body, `"reasoning_effort"`) {
		t.Fatalf("legacy payload = %s", body)
	}
}

func TestOpenAIReasoningPayload(t *testing.T) {
	var bodies []string
	callProvider(t, config.ProviderOpenAI, "o4-mini", "low", &bodies)
	body := bodies[0]
	if !strings.Contains(body, `"reasoning_effort":"low"`) || !strings.Contains(body, "max_completion_tokens") || strings.Contains(body, `"temperature"`) {
		t.Fatalf("o4 payload = %s", body)
	}

	bodies = nil
	callProvider(t, config.ProviderOpenAI, "gpt-4.1", "high", &bodies)
	if body := bodies[0]; strings.Contains(body, `"reasoning_effort"`) {
		t.Fatalf("gpt-4.1 payload = %s", body)
	}
}

func TestDeepSeekReasoningContentReplayScope(t *testing.T) {
	var bodies []string
	srv := reasoningServer(t, &bodies)
	defer srv.Close()

	p, err := NewProvider(config.ProviderProfile{
		Provider:        config.ProviderDeepSeek,
		BaseURL:         srv.URL,
		Model:           "deepseek-flash",
		ReasoningEffort: "high",
	}, "key", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Stream(t.Context(), Request{
		Model:           "deepseek-flash",
		ReasoningEffort: "high",
		Tools:           []protocol.ToolSpec{{Name: "read_file"}},
		Messages: []protocol.Message{
			{Role: protocol.RoleUser, Content: "turn 1"},
			{Role: protocol.RoleAssistant, Content: "answer 1", Thinking: "old thinking", Metadata: map[string]any{"reasoning_provider": "deepseek"}},
			{Role: protocol.RoleUser, Content: "turn 2"},
			{Role: protocol.RoleAssistant, Thinking: "step 1 thinking", ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.go"}}}},
			{Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "read_file", Content: "package a"}},
			{Role: protocol.RoleAssistant, Thinking: "", ToolCalls: []protocol.ToolCall{{ID: "c2", Name: "grep", Arguments: map[string]any{"pattern": "foo"}}}},
			{Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c2", Name: "grep", Content: "(no matches)"}},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(bodies[0]), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Messages) != 7 {
		t.Fatalf("expected 7 messages, got %d", len(payload.Messages))
	}
	if payload.Messages[1]["reasoning_content"] != "old thinking" {
		t.Fatal("missing tagged history with tools")
	}
	for _, tc := range []struct {
		src   string
		tools []protocol.ToolSpec
	}{{"deepseek", nil}, {"other", []protocol.ToolSpec{{Name: "read"}}}, {"", []protocol.ToolSpec{{Name: "read"}}}} {
		_, err = p.Stream(t.Context(), Request{Model: "deepseek-flash", Tools: tc.tools, Messages: []protocol.Message{
			{Role: protocol.RoleAssistant, Thinking: "private", Content: "old", Metadata: map[string]any{"reasoning_provider": tc.src}},
			{Role: protocol.RoleUser, Content: "next"}}}, nil)
		if err != nil || strings.Contains(bodies[len(bodies)-1], "reasoning_content") {
			t.Fatalf("unexpected history replay: %v", err)
		}
	}
	// Current turn assistant messages must preserve reasoning_content (including empty string).
	if got := payload.Messages[3]["reasoning_content"]; got != "step 1 thinking" {
		t.Fatalf("current turn step 1 reasoning_content = %v, want %q", got, "step 1 thinking")
	}
	if got, ok := payload.Messages[5]["reasoning_content"]; !ok || got != "" {
		t.Fatalf("current turn step 2 reasoning_content = (%v, %v), want empty string", got, ok)
	}

	// Non-DeepSeek providers must never send reasoning_content.
	bodies = nil
	oai, err := NewProvider(config.ProviderProfile{
		Provider: config.ProviderOpenAI,
		BaseURL:  srv.URL,
		Model:    "gpt-4.1",
	}, "key", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = oai.Stream(t.Context(), Request{
		Model: "gpt-4.1",
		Messages: []protocol.Message{
			{Role: protocol.RoleUser, Content: "turn 1"},
			{Role: protocol.RoleAssistant, Thinking: "should omit", ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": "a.go"}}}},
			{Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "read_file", Content: "ok"}},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(bodies[0], "reasoning_content") {
		t.Fatalf("openai payload must not contain reasoning_content: %s", bodies[0])
	}
}
