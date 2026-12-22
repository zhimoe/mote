package llm

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestOpenAIStreamAndRetry(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("retry-after-ms", "10")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limited"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"reasoning_content":"think..."}}]}`)
		_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"Hello "}}]}`)
		_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"world","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`)
		_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.txt\"}"}}]},"finish_reason":"tool_calls"}]}`)
		_, _ = fmt.Fprintln(w, `data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20}}`)
		_, _ = fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer srv.Close()

	p, err := NewProvider(config.ProviderProfile{
		Provider: config.ProviderDeepSeek,
		BaseURL:  srv.URL,
		Model:    "deepseek-reasoner",
	}, "test-key", srv.Client())
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	rp := p.(*RetryProvider)
	rp.BaseDelay = 5 * time.Millisecond

	var gotText, gotThink string
	resp, err := p.Stream(t.Context(), Request{
		Model:    "deepseek-reasoner",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "hi"}},
	}, func(d Delta) {
		gotText += d.Text
		gotThink += d.Thinking
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts.Load())
	}
	if gotText != "Hello world" || gotThink != "think..." {
		t.Fatalf("unexpected deltas: text=%q think=%q", gotText, gotThink)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read_file" || resp.ToolCalls[0].Arguments["path"] != "a.txt" {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 20 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestAnthropicStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "ant-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintln(w, `data: {"type":"message_start","message":{"usage":{"input_tokens":50,"output_tokens":0}}}`)
		_, _ = fmt.Fprintln(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`)
		_, _ = fmt.Fprintln(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi!"}}`)
		_, _ = fmt.Fprintln(w, `data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu_1","name":"list_dir"}}`)
		_, _ = fmt.Fprintln(w, `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\".\"}"}}`)
		_, _ = fmt.Fprintln(w, `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":15}}`)
	}))
	defer srv.Close()

	p, err := NewProvider(config.ProviderProfile{
		Provider: config.ProviderAnthropic,
		BaseURL:  srv.URL,
		Model:    "claude-sonnet-4-20250514",
	}, "ant-key", srv.Client())
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	resp, err := p.Stream(t.Context(), Request{
		Model:    "claude-sonnet-4-20250514",
		Messages: []protocol.Message{{Role: protocol.RoleUser, Content: "hi"}},
	}, nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if resp.Text != "Hi!" || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "list_dir" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.Usage.InputTokens != 50 || resp.Usage.OutputTokens != 15 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestIncompleteProviderStreams(t *testing.T) {
	for _, tc := range []struct {
		provider config.ProviderType
		data     string
	}{
		{config.ProviderOpenAI, `{"choices":[{"delta":{"content":"unfinished"}}]}`},
		{config.ProviderAnthropic, `{"type":"message_start"}`},
		{config.ProviderOpenAI, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"write_file","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`},
		{config.ProviderAnthropic, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"write_file"}}
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{"}}
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprintln(w, "data:", tc.data) }))
		t.Cleanup(srv.Close)
		p, err := NewProvider(config.ProviderProfile{Provider: tc.provider, BaseURL: srv.URL}, "fixture", srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		res, err := p.Stream(t.Context(), Request{Model: "test"}, nil)
		if err == nil || len(res.ToolCalls) != 0 {
			t.Fatalf("provider %s accepted partial stream: %+v", tc.provider, res)
		}
	}
}

func TestDeterministicRequestSerialization(t *testing.T) {
	for _, typ := range []config.ProviderType{config.ProviderDeepSeek, config.ProviderAnthropic} {
		t.Run(string(typ), func(t *testing.T) {
			var bodies [][]byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				bodies = append(bodies, b)
				if typ == config.ProviderAnthropic {
					_, _ = fmt.Fprintln(w, `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
					return
				}
				_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
				_, _ = fmt.Fprintln(w, `data: [DONE]`)
			}))
			defer srv.Close()

			p, err := NewProvider(config.ProviderProfile{Provider: typ, BaseURL: srv.URL}, "key", srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			req := Request{
				Model:           "deepseek-flash",
				ReasoningEffort: "high",
				System:          "system prompt",
				Messages:        []protocol.Message{{Role: protocol.RoleUser, Content: "hello"}},
				Tools: []protocol.ToolSpec{{
					Name:        "edit_file",
					Description: "edit",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"path":        map[string]any{"type": "string", "description": "a"},
							"target":      map[string]any{"type": "string", "description": "b"},
							"replacement": map[string]any{"type": "string", "description": "c"},
							"replace_all": map[string]any{"type": "boolean", "description": "d"},
						},
						"required": []string{"path", "target", "replacement"},
					},
				}},
			}
			for range 12 {
				if _, err := p.Stream(t.Context(), req, nil); err != nil {
					t.Fatal(err)
				}
			}
			for i := 1; i < len(bodies); i++ {
				if !bytes.Equal(bodies[0], bodies[i]) {
					t.Fatalf("request %d serialized differently (breaks prompt cache):\nfirst: %s\ngot:   %s", i, bodies[0], bodies[i])
				}
			}
		})
	}
}

func TestOpenAIEmptyContentAlwaysPresent(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`)
		_, _ = fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer srv.Close()

	p, err := NewProvider(config.ProviderProfile{Provider: config.ProviderDeepSeek, BaseURL: srv.URL}, "key", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Stream(t.Context(), Request{
		Model:  "deepseek-flash",
		System: "sys",
		Messages: []protocol.Message{
			{Role: protocol.RoleUser, Content: "hi"},
			{Role: protocol.RoleAssistant, Content: "", ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "run_command", Arguments: map[string]any{"command": "true"}}}},
			{Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{ToolCallID: "c1", Name: "run_command", Content: ""}},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	for i, m := range payload.Messages {
		if _, ok := m["content"]; !ok {
			t.Fatalf("messages[%d] missing required content field: %+v", i, m)
		}
	}
}

func TestInvalidToolArgsTypedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{broken"}}]},"finish_reason":"tool_calls"}]}`)
		_, _ = fmt.Fprintln(w, `data: {"choices":[],"usage":{"prompt_tokens":42,"completion_tokens":7}}`)
		_, _ = fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer srv.Close()

	p, err := NewProvider(config.ProviderProfile{Provider: config.ProviderDeepSeek, BaseURL: srv.URL}, "key", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Stream(t.Context(), Request{Model: "deepseek-flash"}, nil)
	toolErr, ok := errors.AsType[*InvalidToolArgsError](err)
	if !ok {
		t.Fatalf("expected *InvalidToolArgsError, got %T (%v)", err, err)
	}
	if toolErr.ToolName != "read_file" || len(resp.ToolCalls) != 0 || resp.Usage.InputTokens != 42 {
		t.Fatalf("unexpected error/resp: err=%+v resp=%+v", toolErr, resp)
	}
}

func TestAnthropicCleanCacheControlBreakpoints(t *testing.T) {
	var rawBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintln(w, `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
	}))
	defer srv.Close()

	p, err := NewProvider(config.ProviderProfile{Provider: config.ProviderAnthropic, BaseURL: srv.URL}, "ant-key", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	storedBlocks := []map[string]any{
		{"type": "text", "text": "prior assistant reply"},
		{"type": "thinking", "thinking": "thought", "signature": "sig"},
	}
	_, err = p.Stream(t.Context(), Request{
		Model:           "claude-sonnet-4-20250514",
		System:          "STABLE_PREFIX\n\n<system-reminder>\nDYNAMIC_PART\n</system-reminder>",
		SystemStable:    "STABLE_PREFIX",
		StableToolCount: 2,
		Tools: []protocol.ToolSpec{
			{Name: "glob", Description: "g"},
			{Name: "read_file", Description: "r"},
			{Name: "update_plan", Description: "activated deferred tool"},
		},
		Messages: []protocol.Message{
			{Role: protocol.RoleUser, Content: "first"},
			{Role: protocol.RoleAssistant, Metadata: map[string]any{"anthropic_blocks": storedBlocks}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(rawBody, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	// 1. No top-level cache_control field on request root.
	if _, hasTop := decoded["cache_control"]; hasTop {
		t.Fatalf("unexpected non-standard top-level cache_control: %s", rawBody)
	}
	// 2. Tools breakpoint placed on last static base tool (index 1 = read_file), NOT on index 0 or activated deferred index 2.
	toolsArr := decoded["tools"].([]any)
	if _, has0 := toolsArr[0].(map[string]any)["cache_control"]; has0 {
		t.Fatal("tool[0] should not have cache_control")
	}
	if _, has1 := toolsArr[1].(map[string]any)["cache_control"]; !has1 {
		t.Fatal("expected cache_control on last static base tool (tool[1])")
	}
	if _, has2 := toolsArr[2].(map[string]any)["cache_control"]; has2 {
		t.Fatal("activated deferred tool[2] should not have conflicting cache_control")
	}
	// 3. System breakpoint placed on SystemStable (system[0]), NOT on dynamic reminder (system[1]).
	sysBlocks := decoded["system"].([]any)
	if len(sysBlocks) != 2 {
		t.Fatalf("expected 2 system blocks, got %d", len(sysBlocks))
	}
	if _, hasStable := sysBlocks[0].(map[string]any)["cache_control"]; !hasStable {
		t.Fatal("expected cache_control on SystemStable block")
	}
	if _, hasDyn := sysBlocks[1].(map[string]any)["cache_control"]; hasDyn {
		t.Fatal("dynamic system block must not have cache_control")
	}
	// 4. Final message breakpoint skips thinking block and attaches to last cacheable block without mutating storedBlocks.
	msgsArr := decoded["messages"].([]any)
	lastBlocks := msgsArr[len(msgsArr)-1].(map[string]any)["content"].([]any)
	if _, hasTextCC := lastBlocks[0].(map[string]any)["cache_control"]; !hasTextCC {
		t.Fatal("expected cache_control on last non-thinking block of final message")
	}
	if _, hasThinkCC := lastBlocks[1].(map[string]any)["cache_control"]; hasThinkCC {
		t.Fatal("thinking block must not receive cache_control")
	}
	if _, mutated := storedBlocks[0]["cache_control"]; mutated {
		t.Fatal("applyAnthropicMessageCacheBreakpoint mutated stored Metadata[\"anthropic_blocks\"] in place")
	}
}
