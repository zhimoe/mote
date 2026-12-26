package llm

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

func TestNativeRoundTrip(t *testing.T) {
	for _, kind := range []config.ProviderType{"gemini", "responses"} {
		t.Run(string(kind), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body object
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Error(err)
				}
				if kind == "responses" {
					if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer key" || len(array(body, "tools")) != 1 {
						t.Error(body)
					}
					fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"ok"}

data: {"type":"response.completed","response":{"output":[{"type":"reasoning","encrypted_content":"enc"},{"type":"function_call","call_id":"abc","name":"fetch","arguments":"{}"}],"usage":{"input_tokens":13}}}

`)
				} else {
					if r.URL.Path != "/models/test:streamGenerateContent" || r.Header.Get("x-goog-api-key") != "key" || len(array(body, "tools")) != 1 {
						t.Error(body)
					}
					fmt.Fprint(w, `data: {"candidates":[{"content":{"parts":[{"text":"ok"},{"thoughtSignature":"sig","functionCall":{"name":"fetch","args":{}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":13}}

`)
				}
			}))
			defer srv.Close()
			p, err := NewProvider(config.ProviderProfile{Provider: kind, BaseURL: srv.URL}, "key", srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			r := Request{Model: "test", Messages: []protocol.Message{{Role: "user", Content: "hi"}}, Tools: []protocol.ToolSpec{{Name: "fetch", Parameters: object{"type": "object"}}}}
			var streamed string
			out, err := p.Stream(t.Context(), r, func(d Delta) { streamed += d.Text })
			if err != nil || out.Text != "ok" || streamed != "ok" || out.Usage.InputTokens != 13 || len(out.ToolCalls) != 1 {
				t.Fatalf("%+v %v", out, err)
			}
			tc := out.ToolCalls[0]
			r.Messages = append(r.Messages, protocol.Message{Role: "assistant", ToolCalls: out.ToolCalls, Metadata: out.Metadata}, protocol.Message{Role: "tool", ToolRes: &protocol.ToolResult{Name: tc.Name, ToolCallID: tc.ID, Content: "result"}})
			if kind == "responses" && len(responsePayload(r)["input"].([]object)) != 4 {
				t.Error("missing reasoning or call pair")
			}
			if kind == "gemini" && geminiPayload(r)["contents"].([]object)[1]["parts"].([]object)[0]["thoughtSignature"] != "sig" {
				t.Error("missing signature")
			}
		})
	}
}

func TestFallbackUsesSeparateCredentials(t *testing.T) {
	t.Setenv("MOTE_SECONDARY_TEST_KEY", "second")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/primary/responses" {
			http.Error(w, "busy", 503)
			return
		}
		if r.URL.Path != "/secondary/responses" || r.Header.Get("Authorization") != "Bearer second" || r.Header.Get("X-Private") != "" {
			t.Errorf("unexpected fallback request %s", r.URL.Path)
		}
		fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"backup"}

data: {"type":"response.completed","response":{"output":[]}}

`)
	}))
	defer srv.Close()
	p, err := NewProvider(config.ProviderProfile{Provider: "responses", BaseURL: srv.URL + "/primary", Fallback: &config.ProviderProfile{Provider: "responses", BaseURL: srv.URL + "/secondary", APIKeyEnv: "MOTE_SECONDARY_TEST_KEY", Model: "secondary"}}, "first", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	out, err := p.Stream(t.Context(), Request{Model: "primary", ExtraHeaders: map[string]string{"X-Private": "first"}}, nil)
	if err != nil || out.Text != "backup" || out.Metadata["fallback_model"] != "secondary" {
		t.Fatal(out, err)
	}
}

func TestNativeStreamErrorClassificationAndGeminiSeparation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data:\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"maximum context length exceeded\"}}}\n\n")
	}))
	defer srv.Close()

	p := &nativeProvider{profile: config.ProviderProfile{Provider: config.ProviderResponses, BaseURL: srv.URL}, key: "k", client: srv.Client()}
	_, err := p.Stream(t.Context(), Request{Model: "gpt-4.1", Messages: []protocol.Message{{Role: "user", Content: "hi"}}}, nil)
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Kind != ErrKindContextOverflow {
		t.Fatalf("expected ErrKindContextOverflow *APIError, got %T %v", err, err)
	}

	// Verify Gemini keeps functionResponse separate from tool images and user steers.
	payload := geminiPayload(Request{
		Model: "gemini-2.5-pro",
		Messages: []protocol.Message{
			{Role: protocol.RoleAssistant, ToolCalls: []protocol.ToolCall{{ID: "c1", Name: "shot"}}},
			{Role: protocol.RoleTool, ToolRes: &protocol.ToolResult{
				ToolCallID: "c1", Name: "shot", Content: "captured",
				Images: []protocol.ImageAttachment{{MIMEType: "image/png", Data: "AAAA"}},
			}},
			{Role: protocol.RoleUser, Content: "steer note"},
		},
	})
	contents := payload["contents"].([]object)
	if len(contents) != 3 {
		t.Fatalf("expected 3 separate Gemini content turns (model, functionResponse, user image+steer), got %d: %#v", len(contents), contents)
	}
	frParts := contents[1]["parts"].([]object)
	if len(frParts) != 1 || frParts[0]["functionResponse"] == nil {
		t.Fatalf("expected pure functionResponse turn, got %#v", frParts)
	}
}
