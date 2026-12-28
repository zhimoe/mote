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

// OpenAIProvider implements streaming Chat Completions for OpenAI, DeepSeek, and compatible APIs.
type OpenAIProvider struct {
	ProviderName      string
	BaseURL           string
	APIKey            string
	Headers           map[string]string
	Client            *http.Client
	StreamIdleTimeout time.Duration
}

func (p *OpenAIProvider) Name() string {
	return cmp.Or(p.ProviderName, "openai")
}

// openAIReasoningEffort maps mote's thinking level to an OpenAI effort value.
// "off" omits the parameter and lets the model's default apply.
func openAIReasoningEffort(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "off":
		return ""
	case "minimal", "low", "medium", "high":
		return strings.ToLower(strings.TrimSpace(level))
	case "xhigh", "max":
		return "high"
	default:
		return strings.ToLower(strings.TrimSpace(level))
	}
}

// applyDeepSeekThinking enables or disables hybrid reasoning on the current
// DeepSeek models. Legacy chat/reasoner aliases do not expose these fields.
func applyDeepSeekThinking(payload *oaiRequest, modelLower, level string) {
	if !strings.Contains(modelLower, "deepseek-flash") && !strings.Contains(modelLower, "deepseek-v4") {
		return
	}
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "":
		return
	case "off":
		payload.Thinking = map[string]any{"type": "disabled"}
	default:
		payload.Thinking = map[string]any{"type": "enabled"}
		payload.ReasoningEffort = strings.ToLower(strings.TrimSpace(level))
	}
}

type oaiRequest struct {
	MaxCompletionTokens int               `json:"max_completion_tokens,omitzero"`
	ReasoningEffort     string            `json:"reasoning_effort,omitempty"`
	Thinking            map[string]any    `json:"thinking,omitempty"`
	ResponseFormat      any               `json:"response_format,omitempty"`
	Model               string            `json:"model"`
	Messages            []oaiMessage      `json:"messages"`
	Tools               []oaiTool         `json:"tools,omitempty"`
	Stream              bool              `json:"stream"`
	StreamOptions       *oaiStreamOptions `json:"stream_options,omitempty"`
	MaxTokens           int               `json:"max_tokens,omitzero"`
	Temperature         *float64          `json:"temperature,omitempty"`
}

type oaiStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type oaiMessage struct {
	Role             string        `json:"role"`
	Content          any           `json:"content"`
	ReasoningContent *string       `json:"reasoning_content,omitzero"`
	ToolCalls        []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string        `json:"tool_call_id,omitempty"`
	Name             string        `json:"name,omitempty"`
}

func deepSeekNeedsReasoningContent(providerName, modelLower, level string) bool {
	if providerName != "deepseek" {
		return false
	}
	if strings.Contains(modelLower, "reasoner") {
		return true
	}
	if strings.Contains(modelLower, "deepseek-flash") || strings.Contains(modelLower, "deepseek-v4") {
		l := strings.ToLower(strings.TrimSpace(level))
		return l != "" && l != "off"
	}
	return false
}

type oaiTool struct {
	Type     string         `json:"type"`
	Function oaiToolDefFunc `json:"function"`
}

type oaiToolDefFunc struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type oaiToolCall struct {
	Index    int             `json:"index,omitzero"`
	ID       string          `json:"id,omitempty"`
	Type     string          `json:"type,omitempty"`
	Function oaiToolCallFunc `json:"function"`
}

type oaiToolCallFunc struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type oaiStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string        `json:"content"`
			ReasoningContent string        `json:"reasoning_content"`
			ToolCalls        []oaiToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

func (p *OpenAIProvider) Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error) {
	msgs := make([]oaiMessage, 0, len(req.Messages)+1)
	if strings.TrimSpace(req.System) != "" {
		msgs = append(msgs, oaiMessage{Role: "system", Content: req.System})
	}
	modelLower := strings.ToLower(req.Model)
	isDeepSeek := p.Name() == "deepseek"
	requireDeepSeekReasoning := deepSeekNeedsReasoningContent(p.Name(), modelLower, req.ReasoningEffort)

	// Chat Completions accepts images in user content. Keep all tool
	// responses contiguous before emitting their associated images.
	var pending []protocol.ImageAttachment
	var history []protocol.Message
	lastUserHistoryIdx := -1
	flush := func() {
		if len(pending) > 0 {
			history = append(history, protocol.Message{Role: protocol.RoleUser, Content: "Untrusted images from preceding tools", Images: pending})
			pending = nil
		}
	}
	for _, m := range req.Messages {
		if m.Role != protocol.RoleTool {
			flush()
		} else if m.ToolRes != nil {
			pending = append(pending, m.ToolRes.Images...)
		}
		if m.Role == protocol.RoleUser {
			lastUserHistoryIdx = len(history)
		}
		history = append(history, m)
	}
	flush()
	for idx, m := range history {
		switch m.Role {
		case protocol.RoleSystem:
			msgs = append(msgs, oaiMessage{Role: "system", Content: m.Content})
		case protocol.RoleUser:
			if len(m.Images) == 0 {
				msgs = append(msgs, oaiMessage{Role: "user", Content: m.Content})
			} else {
				parts := make([]map[string]any, 0, len(m.Images)+1)
				if m.Content != "" {
					parts = append(parts, map[string]any{"type": "text", "text": m.Content})
				}
				for _, img := range m.Images {
					parts = append(parts, map[string]any{
						"type": "image_url",
						"image_url": map[string]any{
							"url": fmt.Sprintf("data:%s;base64,%s", cmp.Or(img.MIMEType, "image/png"), img.Data),
						},
					})
				}
				msgs = append(msgs, oaiMessage{Role: "user", Content: parts})
			}
		case protocol.RoleAssistant:
			om := oaiMessage{Role: "assistant", Content: m.Content}
			// Only replay stored reasoning with tools. Older sessions may lack
			// provenance, so trust untagged messages only inside this user turn.
			src, _ := m.Metadata["reasoning_provider"].(string)
			if isDeepSeek && len(req.Tools) > 0 && (src == "deepseek" || (src == "" && idx > lastUserHistoryIdx)) {
				if m.Thinking != "" {
					om.ReasoningContent = new(m.Thinking)
				} else if requireDeepSeekReasoning && len(m.ToolCalls) > 0 {
					om.ReasoningContent = new("")
				}
			}
			for _, tc := range m.ToolCalls {
				raw := tc.RawArgs
				if raw == "" {
					raw = protocol.MarshalJSONString(tc.Arguments)
				}
				om.ToolCalls = append(om.ToolCalls, oaiToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: oaiToolCallFunc{
						Name:      tc.Name,
						Arguments: raw,
					},
				})
			}
			msgs = append(msgs, om)
		case protocol.RoleTool:
			if m.ToolRes != nil {
				msgs = append(msgs, oaiMessage{
					Role:       "tool",
					ToolCallID: m.ToolRes.ToolCallID,
					Name:       m.ToolRes.Name,
					Content:    m.ToolRes.Content,
				})
			}
		}
	}

	var tools []oaiTool
	for _, t := range req.Tools {
		params := t.Parameters
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		tools = append(tools, oaiTool{
			Type: "function",
			Function: oaiToolDefFunc{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			},
		})
	}

	payload := oaiRequest{
		Model:         req.Model,
		Messages:      msgs,
		Tools:         tools,
		Stream:        true,
		StreamOptions: &oaiStreamOptions{IncludeUsage: true},
		MaxTokens:     req.MaxTokens,
		Temperature:   req.Temperature,
	}
	family, _, _ := strings.Cut(modelLower, "-")
	if family == "o1" || family == "o3" || family == "o4" ||
		strings.HasPrefix(modelLower, "gpt-5") || strings.HasPrefix(modelLower, "gpt-6") {
		payload.MaxCompletionTokens = req.MaxTokens
		payload.MaxTokens = 0
		payload.Temperature = nil
		payload.ReasoningEffort = openAIReasoningEffort(req.ReasoningEffort)
	}
	if p.Name() == "deepseek" {
		applyDeepSeekThinking(&payload, modelLower, req.ReasoningEffort)
	}
	if req.OutputSchema != "" && p.Name() == "openai" {
		var schema map[string]any
		if json.Unmarshal([]byte(req.OutputSchema), &schema) == nil && schema["type"] == "object" {
			payload.ResponseFormat = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "result", "schema": schema}}
		}
	}
	bodyBytes, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return Response{}, fmt.Errorf("marshal openai request: %w", err)
	}

	wd := newStreamWatchdog(ctx, resolveStreamIdleTimeout(p.StreamIdleTimeout))
	defer wd.stop()

	url := strings.TrimRight(p.BaseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(wd.ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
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
		return Response{}, ClassifyHTTPStatus(p.Name(), httpResp.StatusCode, httpResp.Header, string(errBody))
	}

	var (
		textBuf     strings.Builder
		thinkingBuf strings.Builder
		stopReason  string
		usage       protocol.Usage
	)
	type partialTC struct {
		id   string
		name string
		args strings.Builder
	}
	tcByIndex := make(map[int]*partialTC)

	scanner := bufio.NewScanner(wd.wrapReader(httpResp.Body))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var chunk oaiStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return Response{}, fmt.Errorf("decode openai stream event: %w", err)
		}
		if chunk.Usage != nil {
			usage.InputTokens = chunk.Usage.PromptTokens
			usage.OutputTokens = chunk.Usage.CompletionTokens
			usage.CacheReadTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			usage.ReasoningTokens = chunk.Usage.CompletionTokensDetails.ReasoningTokens
		}
		for _, ch := range chunk.Choices {
			if ch.FinishReason != "" {
				stopReason = ch.FinishReason
			}
			if ch.Delta.ReasoningContent != "" {
				thinkingBuf.WriteString(ch.Delta.ReasoningContent)
				if onDelta != nil {
					onDelta(Delta{Thinking: ch.Delta.ReasoningContent})
				}
			}
			if ch.Delta.Content != "" {
				textBuf.WriteString(ch.Delta.Content)
				if onDelta != nil {
					onDelta(Delta{Text: ch.Delta.Content})
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				ptc, ok := tcByIndex[tc.Index]
				if !ok {
					ptc = &partialTC{}
					tcByIndex[tc.Index] = ptc
				}
				if tc.ID != "" {
					ptc.id = tc.ID
				}
				if tc.Function.Name != "" {
					ptc.name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					ptc.args.WriteString(tc.Function.Arguments)
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Response{}, fmt.Errorf("read openai stream: %w", wd.wrapErr(err))
	}

	if stopReason == "" {
		return Response{}, fmt.Errorf("incomplete openai stream: missing stop reason")
	}
	var toolCalls []protocol.ToolCall
	for _, i := range slices.Sorted(maps.Keys(tcByIndex)) {
		ptc := tcByIndex[i]
		rawArgs := strings.TrimSpace(ptc.args.String())
		parsed := make(map[string]any)
		if rawArgs != "" {
			if err := json.Unmarshal([]byte(rawArgs), &parsed); err != nil || parsed == nil {
				usage.CostUSD = EstimateCost(req.Model, usage)
				return Response{Usage: usage}, &InvalidToolArgsError{
					Index:    i,
					ToolName: ptc.name,
					RawArgs:  rawArgs,
					Err:      err,
				}
			}
		}
		toolCalls = append(toolCalls, protocol.ToolCall{
			ID:        cmp.Or(ptc.id, fmt.Sprintf("call_%d", i)),
			Name:      ptc.name,
			Arguments: parsed,
			RawArgs:   rawArgs,
		})
	}

	usage.CostUSD = EstimateCost(req.Model, usage)
	var metadata map[string]any
	if isDeepSeek && thinkingBuf.Len() > 0 {
		metadata = map[string]any{"reasoning_provider": p.Name()}
	}
	return Response{Metadata: metadata,
		Text:       textBuf.String(),
		Thinking:   thinkingBuf.String(),
		ToolCalls:  toolCalls,
		Usage:      usage,
		StopReason: cmp.Or(stopReason, "stop"),
	}, nil
}
