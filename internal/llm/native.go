package llm

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"uuid"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

type nativeProvider struct {
	profile           config.ProviderProfile
	key               string
	client            *http.Client
	streamIdleTimeout time.Duration
}

func (p *nativeProvider) Name() string { return string(p.profile.Provider) }

type object = map[string]any

func responsePayload(r Request) object {
	input := []object{}
	for _, m := range r.Messages {
		if t := m.ToolRes; t != nil {
			var output any = t.Content
			if len(t.Images) > 0 {
				parts := []object{{"type": "input_text", "text": t.Content}}
				output = append(parts, responseImages(t.Images)...)
			}
			input = append(input, object{"type": "function_call_output", "call_id": t.ToolCallID, "output": output})
			continue
		}
		if m.Role == protocol.RoleAssistant {
			if items, ok := m.Metadata["responses_reasoning"].([]any); ok {
				for _, v := range items {
					if item, ok := v.(object); ok && item["type"] == "reasoning" {
						input = append(input, item)
					}
				}
			}
		}
		if m.Content != "" || len(m.Images) > 0 {
			var content any = m.Content
			if len(m.Images) > 0 {
				content = append([]object{{"type": "input_text", "text": m.Content}}, responseImages(m.Images)...)
			}
			input = append(input, object{"role": m.Role, "content": content})
		}
		for _, tc := range m.ToolCalls {
			input = append(input, object{"type": "function_call", "name": tc.Name, "call_id": tc.ID, "arguments": cmp.Or(tc.RawArgs, protocol.MarshalJSONString(tc.Arguments))})
		}
	}
	b := object{"model": r.Model, "instructions": r.System, "input": input, "stream": true, "store": false, "include": []string{"reasoning.encrypted_content"}}
	if r.PromptCacheKey != "" {
		b["prompt_cache_key"] = r.PromptCacheKey
	}
	if r.MaxTokens > 0 {
		b["max_output_tokens"] = r.MaxTokens
	}
	if r.Temperature != nil {
		b["temperature"] = *r.Temperature
	}
	if effort := openAIReasoningEffort(r.ReasoningEffort); effort != "" {
		b["reasoning"] = object{"effort": effort}
	}
	var tools []object
	for _, t := range r.Tools {
		tools = append(tools, object{"type": "function", "name": t.Name, "description": t.Description, "parameters": t.Parameters, "strict": false})
	}
	if len(tools) > 0 {
		b["tools"] = tools
	}
	var schema object
	if r.OutputSchema != "" && json.Unmarshal([]byte(r.OutputSchema), &schema) == nil {
		b["text"] = object{"format": object{"type": "json_schema", "name": "result", "schema": schema, "strict": false}}
	}
	return b
}
func responseImages(images []protocol.ImageAttachment) []object {
	var out []object
	for _, img := range images {
		out = append(out, object{"type": "input_image", "image_url": "data:" + cmp.Or(img.MIMEType, "image/png") + ";base64," + img.Data})
	}
	return out
}

func geminiPayload(r Request) object {
	var contents []object
	var lastIsFuncResp bool
	system := r.System
	appendContent := func(role string, parts []object, isFuncResp bool) {
		if len(parts) == 0 {
			return
		}
		if n := len(contents); n > 0 && contents[n-1]["role"] == role && lastIsFuncResp == isFuncResp {
			previous, _ := contents[n-1]["parts"].([]object)
			contents[n-1]["parts"] = append(previous, parts...)
			return
		}
		contents = append(contents, object{"role": role, "parts": parts})
		lastIsFuncResp = isFuncResp
	}
	for _, m := range r.Messages {
		if m.Role == protocol.RoleSystem {
			system += "\n" + m.Content
			continue
		}
		if t := m.ToolRes; t != nil {
			fr := object{"name": t.Name, "response": object{"result": t.Content, "error": t.IsError}}
			if t.ToolCallID != "" {
				fr["id"] = t.ToolCallID
			}
			appendContent("user", []object{{"functionResponse": fr}}, true)
			if len(t.Images) > 0 {
				imgParts := make([]object, 0, len(t.Images))
				for _, img := range t.Images {
					imgParts = append(imgParts, object{"inlineData": object{"mimeType": cmp.Or(img.MIMEType, "image/png"), "data": img.Data}})
				}
				appendContent("user", imgParts, false)
			}
			continue
		}
		role := "user"
		if m.Role == protocol.RoleAssistant {
			role = "model"
		}
		var parts []object
		if m.Content != "" {
			parts = append(parts, object{"text": m.Content})
		}
		for _, img := range m.Images {
			parts = append(parts, object{"inlineData": object{"mimeType": cmp.Or(img.MIMEType, "image/png"), "data": img.Data}})
		}
		for _, tc := range m.ToolCalls {
			args := tc.Arguments
			if args == nil {
				args = object{}
			}
			fc := object{"name": tc.Name, "args": args}
			if tc.ID != "" {
				fc["id"] = tc.ID
			}
			part := object{"functionCall": fc}
			if sig, ok := m.Metadata["gemini_signature_"+tc.ID].(string); ok {
				part["thoughtSignature"] = sig
			}
			parts = append(parts, part)
		}
		appendContent(role, parts, false)
	}
	gen := object{}
	if r.MaxTokens > 0 {
		gen["maxOutputTokens"] = r.MaxTokens
	}
	if r.Temperature != nil {
		gen["temperature"] = *r.Temperature
	}
	if r.ThinkingBudget > 0 {
		gen["thinkingConfig"] = object{"thinkingBudget": r.ThinkingBudget, "includeThoughts": true}
	}
	b := object{"contents": contents, "generationConfig": gen, "systemInstruction": object{"parts": []object{{"text": system}}}}
	var decl []object
	for _, t := range r.Tools {
		decl = append(decl, object{"name": t.Name, "description": t.Description, "parametersJsonSchema": t.Parameters})
	}
	if len(decl) > 0 {
		b["tools"] = []object{{"functionDeclarations": decl}}
	}
	var schema object
	if r.OutputSchema != "" && json.Unmarshal([]byte(r.OutputSchema), &schema) == nil {
		gen["responseMimeType"] = "application/json"
		gen["responseJsonSchema"] = schema
	}
	return b
}

func (p *nativeProvider) Stream(ctx context.Context, r Request, emit func(Delta)) (Response, error) {
	gem := p.Name() == "gemini"
	base := strings.TrimRight(p.profile.BaseURL, "/")
	var endpoint string
	var payload object
	if gem {
		endpoint = cmp.Or(base, "https://generativelanguage.googleapis.com/v1beta") + "/models/" + url.PathEscape(r.Model) + ":streamGenerateContent?alt=sse"
		payload = geminiPayload(r)
	} else {
		endpoint = cmp.Or(base, "https://api.openai.com/v1") + "/responses"
		payload = responsePayload(r)
	}
	body, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return Response{}, err
	}
	wd := newStreamWatchdog(ctx, resolveStreamIdleTimeout(p.streamIdleTimeout))
	defer wd.stop()

	req, err := http.NewRequestWithContext(wd.ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if gem {
		if p.key != "" {
			req.Header.Set("x-goog-api-key", p.key)
		}
	} else if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	for _, headers := range []map[string]string{p.profile.Headers, r.ExtraHeaders} {
		for k, v := range headers {
			req.Header.Set(k, v)
		}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return Response{}, wd.wrapErr(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Debug("failed to close resp.Body")
		}
	}()
	if resp.StatusCode >= 400 {
		data, readErr := io.ReadAll(io.LimitReader(wd.wrapReader(resp.Body), 8192))
		if readErr != nil {
			slog.Debug("incomplete HTTP error response", "status", resp.StatusCode)
		}
		return Response{}, ClassifyHTTPStatus(p.Name(), resp.StatusCode, resp.Header, string(data))
	}
	out := Response{Metadata: object{}}
	var text, thought strings.Builder
	scan := bufio.NewScanner(wd.wrapReader(resp.Body))
	scan.Buffer(nil, 16<<20)
	for scan.Scan() {
		data, ok := strings.CutPrefix(scan.Text(), "data:")
		trimmed := strings.TrimSpace(data)
		if !ok || trimmed == "" || trimmed == "[DONE]" {
			continue
		}
		var event object
		if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
			return out, err
		}
		if event["error"] != nil {
			return out, classifyNativeStreamError(p.Name(), event["error"])
		}
		push := func(d Delta) {
			text.WriteString(d.Text)
			thought.WriteString(d.Thinking)
			if emit != nil {
				emit(d)
			}
		}
		if gem {
			err = geminiChunk(&out, event, push)
		} else {
			err = responseChunk(p.Name(), &out, event, push)
		}
		if err != nil {
			out.Text = text.String()
			out.Thinking = thought.String()
			out.Usage.CostUSD = EstimateCost(r.Model, out.Usage)
			return out, err
		}
	}
	if err := scan.Err(); err != nil {
		return out, wd.wrapErr(err)
	}
	if out.StopReason == "" {
		return out, errors.New("incomplete native model stream")
	}
	out.Text = text.String()
	out.Thinking = thought.String()
	out.Usage.CostUSD = EstimateCost(r.Model, out.Usage)
	return out, nil
}
func str(m object, k string) string  { s, _ := m[k].(string); return s }
func num(m object, k string) int     { n, _ := m[k].(float64); return int(n) }
func obj(m object, k string) object  { o, _ := m[k].(object); return o }
func array(m object, k string) []any { a, _ := m[k].([]any); return a }

func classifyNativeStreamError(provider string, raw any) *APIError {
	status := http.StatusInternalServerError
	var code, msg string
	switch v := raw.(type) {
	case object:
		if n := num(v, "code"); n >= 400 && n < 600 {
			status = n
		}
		code = cmp.Or(str(v, "status"), str(v, "code"), str(v, "type"))
		msg = cmp.Or(str(v, "message"), str(v, "error"))
	case string:
		msg = v
	}
	if msg == "" {
		if b, err := json.Marshal(raw); err == nil {
			msg = string(b)
		} else {
			msg = fmt.Sprint(raw)
		}
	}
	combined := strings.TrimSpace(code + " " + msg)
	lower := strings.ToLower(combined)
	switch {
	case strings.Contains(lower, "context_length") || strings.Contains(lower, "maximum context") ||
		strings.Contains(lower, "too many tokens") || strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "token count exceeds"):
		return &APIError{Provider: provider, StatusCode: 400, Kind: ErrKindContextOverflow, Message: combined}
	case strings.Contains(lower, "rate_limit") || strings.Contains(lower, "resource_exhausted") || status == 429:
		return &APIError{Provider: provider, StatusCode: 429, Kind: ErrKindRateLimit, Message: combined}
	case strings.Contains(lower, "overloaded") || strings.Contains(lower, "unavailable") || status == 529:
		return &APIError{Provider: provider, StatusCode: 529, Kind: ErrKindOverloaded, Message: combined}
	case status == 401 || status == 403 || strings.Contains(lower, "unauthenticated") || strings.Contains(lower, "permission_denied"):
		return &APIError{Provider: provider, StatusCode: status, Kind: ErrKindAuth, Message: combined}
	case status >= 400 && status < 500 || strings.Contains(lower, "invalid_argument") || strings.Contains(lower, "invalid_request"):
		return &APIError{Provider: provider, StatusCode: 400, Kind: ErrKindBadRequest, Message: combined}
	default:
		return ClassifyHTTPStatus(provider, status, nil, combined)
	}
}

func responseChunk(provider string, out *Response, e object, push func(Delta)) error {
	switch e["type"] {
	case "error":
		return classifyNativeStreamError(provider, cmp.Or[any](e["error"], e))
	case "response.failed":
		r := obj(e, "response")
		return classifyNativeStreamError(provider, cmp.Or[any](r["error"], e))
	case "response.output_text.delta", "response.refusal.delta":
		push(Delta{Text: str(e, "delta")})
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		push(Delta{Thinking: str(e, "delta")})
	case "response.completed", "response.incomplete":
		r := obj(e, "response")
		u := obj(r, "usage")
		out.Usage = protocol.Usage{InputTokens: num(u, "input_tokens"), OutputTokens: num(u, "output_tokens"), CacheReadTokens: num(obj(u, "input_tokens_details"), "cached_tokens"), ReasoningTokens: num(obj(u, "output_tokens_details"), "reasoning_tokens")}
		out.StopReason = "stop"
		if e["type"] == "response.incomplete" {
			if str(obj(r, "incomplete_details"), "reason") != "max_output_tokens" {
				return errors.New("incomplete Responses API result")
			}
			out.StopReason = "length"
		}
		// Only execute calls in the authoritative final output, never partial deltas.
		for i, v := range array(r, "output") {
			item, _ := v.(object)
			switch item["type"] {
			case "reasoning":
				if item["encrypted_content"] != nil {
					out.Metadata["responses_reasoning"] = append(array(out.Metadata, "responses_reasoning"), item)
				}
			case "function_call":
				tc := protocol.ToolCall{ID: str(item, "call_id"), Name: str(item, "name"), RawArgs: str(item, "arguments")}
				if tc.ID == "" || tc.Name == "" {
					return errors.New("invalid Responses function call")
				}
				if strings.TrimSpace(tc.RawArgs) == "" {
					tc.Arguments = object{}
				} else if err := json.Unmarshal([]byte(tc.RawArgs), &tc.Arguments); err != nil || tc.Arguments == nil {
					return &InvalidToolArgsError{Index: i, ToolName: tc.Name, RawArgs: tc.RawArgs, Err: err}
				}
				out.ToolCalls = append(out.ToolCalls, tc)
			}
		}
	}
	return nil
}
func geminiChunk(out *Response, e object, push func(Delta)) error {
	if u := obj(e, "usageMetadata"); u != nil {
		out.Usage = protocol.Usage{InputTokens: num(u, "promptTokenCount"), OutputTokens: num(u, "candidatesTokenCount") + num(u, "thoughtsTokenCount"), ReasoningTokens: num(u, "thoughtsTokenCount"), CacheReadTokens: num(u, "cachedContentTokenCount")}
	}
	for _, v := range array(e, "candidates") {
		c, _ := v.(object)
		switch str(c, "finishReason") {
		case "STOP":
			out.StopReason = "stop"
		case "MAX_TOKENS":
			out.StopReason = "length"
		case "":
		default:
			return fmt.Errorf("Gemini stopped: %s", str(c, "finishReason"))
		}
		for _, v := range array(obj(c, "content"), "parts") {
			part, _ := v.(object)
			if s := str(part, "text"); s != "" {
				if part["thought"] == true {
					push(Delta{Thinking: s})
				} else {
					push(Delta{Text: s})
				}
			}
			if f := obj(part, "functionCall"); f != nil {
				id := cmp.Or(str(f, "id"), uuid.New().String())
				if sig := str(part, "thoughtSignature"); sig != "" {
					out.Metadata["gemini_signature_"+id] = sig
				}
				if str(f, "name") == "" {
					return errors.New("missing Gemini function name")
				}
				args := obj(f, "args")
				if args == nil {
					args = object{}
				}
				out.ToolCalls = append(out.ToolCalls, protocol.ToolCall{ID: id, Name: str(f, "name"), Arguments: args})
			}
		}
	}
	return nil
}
