package llm

import (
	"encoding/json/v2"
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
