package llm

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
)

// AnthropicProvider implements streaming Anthropic Messages API (/v1/messages).
type AnthropicProvider struct {
	BaseURL           string
	APIKey            string
	Headers           map[string]string
	Client            *http.Client
	StreamIdleTimeout time.Duration
}

func (p *AnthropicProvider) Name() string { return "anthropic" }

type antRequest struct {
	Thinking    map[string]any `json:"thinking,omitempty"`
	Model       string         `json:"model"`
	System      any            `json:"system,omitempty"`
	Messages    []antMessage   `json:"messages"`
	Tools       []antTool      `json:"tools,omitempty"`
	MaxTokens   int            `json:"max_tokens"`
	Temperature *float64       `json:"temperature,omitempty"`
	Stream      bool           `json:"stream"`
}

type antMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type antTool struct {
	Name         string            `json:"name"`
	Description  string            `json:"description,omitempty"`
	InputSchema  map[string]any    `json:"input_schema"`
	CacheControl map[string]string `json:"cache_control,omitempty"`
}

type antSSEEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Data      string `json:"data"`
		Signature string `json:"signature"`
		Text      string `json:"text"`
		Thinking  string `json:"thinking"`
		Type      string `json:"type"`
		ID        string `json:"id"`
		Name      string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Signature   string `json:"signature"`
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *struct {
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func appendAntUserBlocks(msgs []antMessage, incoming ...map[string]any) []antMessage {
	if len(incoming) == 0 {
		return msgs
	}
	if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
		switch prev := msgs[n-1].Content.(type) {
		case []map[string]any:
			msgs[n-1].Content = append(prev, incoming...)
		case string:
			blocks := make([]map[string]any, 0, len(incoming)+1)
			if prev != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": prev})
			}
			msgs[n-1].Content = append(blocks, incoming...)
		default:
			msgs[n-1].Content = append([]map[string]any{}, incoming...)
		}
		return msgs
	}
	return append(msgs, antMessage{Role: "user", Content: incoming})
}

func (p *AnthropicProvider) Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error) {
	msgs := make([]antMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case protocol.RoleUser:
			if len(m.Images) == 0 {
				if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
					msgs = appendAntUserBlocks(msgs, map[string]any{"type": "text", "text": m.Content})
				} else {
					msgs = append(msgs, antMessage{Role: "user", Content: m.Content})
				}
			} else {
				blocks := make([]map[string]any, 0, len(m.Images)+1)
				for _, img := range m.Images {
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": cmp.Or(img.MIMEType, "image/png"),
							"data":       img.Data,
						},
					})
				}
				if m.Content != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
				}
				msgs = appendAntUserBlocks(msgs, blocks...)
			}
		case protocol.RoleAssistant:
			if original, ok := m.Metadata["anthropic_blocks"]; ok {
				msgs = append(msgs, antMessage{Role: "assistant", Content: original})
				continue
			}
			var blocks []map[string]any
			if m.Content != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				input := tc.Arguments
				if input == nil {
					input = map[string]any{}
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Name,
					"input": input,
				})
			}
			if len(blocks) > 0 {
				msgs = append(msgs, antMessage{Role: "assistant", Content: blocks})
			}
		case protocol.RoleTool:
			if m.ToolRes != nil {
				block := map[string]any{
					"type":        "tool_result",
					"tool_use_id": m.ToolRes.ToolCallID,
					"content":     m.ToolRes.Content,
				}
				if len(m.ToolRes.Images) > 0 {
					parts := []map[string]any{}
					if m.ToolRes.Content != "" {
						parts = append(parts, map[string]any{"type": "text", "text": m.ToolRes.Content})
					}
					for _, img := range m.ToolRes.Images {
						parts = append(parts, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": img.MIMEType, "data": img.Data}})
					}
					block["content"] = parts
				}
				if m.ToolRes.IsError {
					block["is_error"] = true
				}
				msgs = appendAntUserBlocks(msgs, block)
			}
		}
	}

	var tools []antTool
	for _, t := range req.Tools {
		schema := t.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		tools = append(tools, antTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
		})
	}

	ephemeralCache := func() map[string]string { return map[string]string{"type": "ephemeral"} }
	if len(tools) > 0 {
		toolCacheIdx := len(tools) - 1
		if req.StableToolCount > 0 && req.StableToolCount <= len(tools) {
			toolCacheIdx = req.StableToolCount - 1
		}
		tools[toolCacheIdx].CacheControl = ephemeralCache()
	}
	applyAnthropicMessageCacheBreakpoint(msgs)

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}
	payload := antRequest{
		Model:       req.Model,
		Messages:    msgs,
		Tools:       tools,
		MaxTokens:   maxTokens,
		Temperature: req.Temperature,
		Stream:      true,
	}
	if stable := req.SystemStable; stable != "" && strings.HasPrefix(req.System, stable) {
		blocks := []map[string]any{{
			"type":          "text",
			"text":          stable,
			"cache_control": ephemeralCache(),
		}}
		if dynamic := strings.TrimSpace(strings.TrimPrefix(req.System, stable)); dynamic != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": dynamic})
		}
		payload.System = blocks
	} else if strings.TrimSpace(req.System) != "" {
		payload.System = []map[string]any{{
			"type":          "text",
			"text":          req.System,
			"cache_control": ephemeralCache(),
		}}
	}
	if req.ThinkingBudget > 0 {
		if req.ThinkingBudget < 1024 || req.ThinkingBudget >= maxTokens {
			return Response{}, fmt.Errorf("thinking budget must be >=1024 and below max_tokens")
		}
		payload.Thinking = map[string]any{"type": "enabled", "budget_tokens": req.ThinkingBudget}
		payload.Temperature = nil
	}
	bodyBytes, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return Response{}, fmt.Errorf("marshal anthropic request: %w", err)
	}

	wd := newStreamWatchdog(ctx, resolveStreamIdleTimeout(p.StreamIdleTimeout))
	defer wd.stop()

	url := strings.TrimRight(p.BaseURL, "/") + "/v1/messages"
	httpReq, err := http.NewRequestWithContext(wd.ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("x-api-key", p.APIKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	for k, v := range p.Headers {
		httpReq.Header.Set(k, v)
	}
	for k, v := range req.ExtraHeaders {
		httpReq.Header.Set(k, v)
	}

	httpResp, err := p.Client.Do(httpReq)
	if err != nil {
		return Response{}, wd.wrapErr(err)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(wd.wrapReader(httpResp.Body), 8192))
		return Response{}, ClassifyHTTPStatus("anthropic", httpResp.StatusCode, httpResp.Header, string(errBody))
	}

	var (
		textBuf     strings.Builder
		thinkingBuf strings.Builder
		stopReason  string
		usage       protocol.Usage
	)
	type partialBlock struct {
		content, signature strings.Builder
		data               string
		kind               string
		id                 string
		name               string
		json               strings.Builder
	}
	blocks := make(map[int]*partialBlock)

	scanner := bufio.NewScanner(wd.wrapReader(httpResp.Body))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" {
			continue
		}
		var evt antSSEEvent
		if err := json.Unmarshal([]byte(data), &evt); err != nil {
			return Response{}, fmt.Errorf("decode anthropic stream event: %w", err)
		}
		switch evt.Type {
		case "error":
			errType := ""
			errMsg := "anthropic stream returned an error event"
			if evt.Error != nil {
				errType = strings.TrimSpace(evt.Error.Type)
				if m := strings.TrimSpace(evt.Error.Message); m != "" {
					errMsg = m
				}
			}
			kind := ErrKindServer
			status := http.StatusBadGateway
			switch errType {
			case "overloaded_error":
				kind = ErrKindOverloaded
				status = 529
			case "rate_limit_error":
				kind = ErrKindRateLimit
				status = http.StatusTooManyRequests
			case "authentication_error", "permission_error":
				kind = ErrKindAuth
				status = http.StatusUnauthorized
			case "request_too_large":
				kind = ErrKindContextOverflow
				status = http.StatusRequestEntityTooLarge
			case "invalid_request_error":
				lowerErr := strings.ToLower(errMsg)
				if strings.Contains(lowerErr, "prompt is too long") || strings.Contains(lowerErr, "context_length") || strings.Contains(lowerErr, "too many tokens") || strings.Contains(lowerErr, "maximum context") {
					kind = ErrKindContextOverflow
				} else {
					kind = ErrKindBadRequest
				}
				status = http.StatusBadRequest
			}
			if errType != "" && !strings.Contains(errMsg, errType) {
				errMsg = errType + ": " + errMsg
			}
			return Response{}, &APIError{Provider: "anthropic", StatusCode: status, Kind: kind, Message: errMsg}
		case "message_start":
			if evt.Message != nil {
				usage.InputTokens = evt.Message.Usage.InputTokens
				usage.OutputTokens = evt.Message.Usage.OutputTokens
				usage.CacheReadTokens = evt.Message.Usage.CacheReadInputTokens
				usage.CacheWriteTokens = evt.Message.Usage.CacheCreationInputTokens
			}
		case "content_block_start":
			if evt.ContentBlock != nil {
				blocks[evt.Index] = &partialBlock{
					kind: evt.ContentBlock.Type, data: evt.ContentBlock.Data,
					id:   evt.ContentBlock.ID,
					name: evt.ContentBlock.Name,
				}
				b := blocks[evt.Index]
				b.content.WriteString(evt.ContentBlock.Text + evt.ContentBlock.Thinking)
				textBuf.WriteString(evt.ContentBlock.Text)
				thinkingBuf.WriteString(evt.ContentBlock.Thinking)
				b.signature.WriteString(evt.ContentBlock.Signature)
				if onDelta != nil && (evt.ContentBlock.Text != "" || evt.ContentBlock.Thinking != "") {
					onDelta(Delta{Text: evt.ContentBlock.Text, Thinking: evt.ContentBlock.Thinking})
				}
			}
		case "content_block_delta":
			if evt.Delta == nil {
				continue
			}
			if b := blocks[evt.Index]; b != nil {
				b.content.WriteString(evt.Delta.Text + evt.Delta.Thinking)
				b.signature.WriteString(evt.Delta.Signature)
			}
			switch evt.Delta.Type {
			case "text_delta":
				textBuf.WriteString(evt.Delta.Text)
				if onDelta != nil {
					onDelta(Delta{Text: evt.Delta.Text})
				}
			case "thinking_delta":
				thinkingBuf.WriteString(evt.Delta.Thinking)
				if onDelta != nil {
					onDelta(Delta{Thinking: evt.Delta.Thinking})
				}
			case "input_json_delta":
				if b, ok := blocks[evt.Index]; ok {
					b.json.WriteString(evt.Delta.PartialJSON)
				}
			}
		case "message_delta":
			if evt.Delta != nil && evt.Delta.StopReason != "" {
				stopReason = evt.Delta.StopReason
			}
			if evt.Usage != nil && evt.Usage.OutputTokens > 0 {
				usage.OutputTokens = evt.Usage.OutputTokens
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Response{}, fmt.Errorf("read anthropic stream: %w", wd.wrapErr(err))
	}

	if stopReason == "" {
		return Response{}, fmt.Errorf("incomplete anthropic stream: missing stop reason")
	}
	var original []map[string]any
	var toolCalls []protocol.ToolCall
	for _, i := range slices.Sorted(maps.Keys(blocks)) {
		b := blocks[i]
		switch b.kind {
		case "text":
			original = append(original, map[string]any{"type": "text", "text": b.content.String()})
			continue
		case "thinking":
			original = append(original, map[string]any{"type": "thinking", "thinking": b.content.String(), "signature": b.signature.String()})
			continue
		case "redacted_thinking":
			original = append(original, map[string]any{"type": b.kind, "data": b.data})
			continue
		case "tool_use":
		default:
			continue
		}
		raw := strings.TrimSpace(b.json.String())
		parsed := make(map[string]any)
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed == nil {
				usage.InputTokens += usage.CacheReadTokens + usage.CacheWriteTokens
				usage.CostUSD = EstimateCost(req.Model, usage)
				return Response{Usage: usage}, &InvalidToolArgsError{
					Index:    i,
					ToolName: b.name,
					RawArgs:  raw,
					Err:      err,
				}
			}
		}
		original = append(original, map[string]any{"type": "tool_use", "id": cmp.Or(b.id, fmt.Sprintf("toolu_%d", i)), "name": b.name, "input": parsed})
		toolCalls = append(toolCalls, protocol.ToolCall{
			ID:        cmp.Or(b.id, fmt.Sprintf("toolu_%d", i)),
			Name:      b.name,
			Arguments: parsed,
			RawArgs:   raw,
		})
	}

	usage.InputTokens += usage.CacheReadTokens + usage.CacheWriteTokens
	usage.CostUSD = EstimateCost(req.Model, usage)
	var metadata map[string]any
	if len(original) > 0 {
		metadata = map[string]any{"anthropic_blocks": original}
	}
	return Response{
		Metadata: metadata, Text: textBuf.String(),
		Thinking:   thinkingBuf.String(),
		ToolCalls:  toolCalls,
		Usage:      usage,
		StopReason: cmp.Or(stopReason, "end_turn"),
	}, nil
}

// applyAnthropicMessageCacheBreakpoint places a single ephemeral cache_control
// breakpoint on the final cacheable content block of the conversation tail,
// cloning stored block maps so message history metadata is never mutated in place.
func applyAnthropicMessageCacheBreakpoint(msgs []antMessage) {
	if len(msgs) == 0 {
		return
	}
	last := &msgs[len(msgs)-1]
	switch c := last.Content.(type) {
	case string:
		if c != "" {
			last.Content = []map[string]any{{
				"type":          "text",
				"text":          c,
				"cache_control": map[string]string{"type": "ephemeral"},
			}}
		}
	case []map[string]any:
		cloned := slices.Clone(c)
		for i := len(cloned) - 1; i >= 0; i-- {
			kind, _ := cloned[i]["type"].(string)
			if kind == "thinking" || kind == "redacted_thinking" {
				continue
			}
			blk := maps.Clone(cloned[i])
			blk["cache_control"] = map[string]string{"type": "ephemeral"}
			cloned[i] = blk
			last.Content = cloned
			return
		}
	case []any:
		cloned := make([]map[string]any, 0, len(c))
		for _, item := range c {
			m, ok := item.(map[string]any)
			if !ok {
				return
			}
			cloned = append(cloned, m)
		}
		for i := len(cloned) - 1; i >= 0; i-- {
			kind, _ := cloned[i]["type"].(string)
			if kind == "thinking" || kind == "redacted_thinking" {
				continue
			}
			blk := maps.Clone(cloned[i])
			blk["cache_control"] = map[string]string{"type": "ephemeral"}
			cloned[i] = blk
			last.Content = cloned
			return
		}
	}
}
