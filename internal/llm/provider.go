package llm

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
)

// Delta represents a single streaming increment from an LLM provider.
type Delta struct {
	Text          string
	Thinking      string
	ResetThinking bool
}

// Request is the normalized provider-agnostic LLM request.
type Request struct {
	ThinkingBudget  int
	ReasoningEffort string
	OutputSchema    string
	Model           string
	System          string
	// SystemStable is the byte-stable prefix of System (when non-empty). Providers
	// may place a cache breakpoint at its end; it must be a prefix of System.
	SystemStable string
	// PromptCacheKey hints upstream providers (e.g. OpenAI Responses API) to
	// route requests from the same session to a sticky KV-cache shard.
	PromptCacheKey string
	// StableToolCount is the number of leading static base tools in Tools before
	// any per-turn/session activated deferred tools.
	StableToolCount int
	Messages        []protocol.Message
	Tools           []protocol.ToolSpec
	MaxTokens       int
	Temperature     *float64
	ExtraHeaders    map[string]string
}

// Response is the final assembled response from a streaming LLM call.
type Response struct {
	Metadata   map[string]any
	Text       string
	Thinking   string
	ToolCalls  []protocol.ToolCall
	Usage      protocol.Usage
	StopReason string
}

// Provider is the unified streaming interface implemented by DeepSeek, OpenAI (Chat Completions & Responses), Anthropic, and Gemini adapters.
type Provider interface {
	Name() string
	Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error)
}

// InvalidToolArgsError indicates the model streamed tool call arguments that
// could not be decoded as a JSON object.
type InvalidToolArgsError struct {
	Index    int
	ToolName string
	RawArgs  string
	Err      error
}

func (e *InvalidToolArgsError) Error() string {
	if e.ToolName != "" {
		return fmt.Sprintf("invalid tool arguments for %s at index %d: expected JSON object", e.ToolName, e.Index)
	}
	return fmt.Sprintf("invalid tool arguments at index %d: expected JSON object", e.Index)
}

func (e *InvalidToolArgsError) Unwrap() error { return e.Err }

// NewProvider builds a retry-wrapped streaming Provider for the given profile.
// An optional fallbackAPIKey supplies a pre-resolved credential for profile.Fallback.
func NewProvider(profile config.ProviderProfile, apiKey string, httpClient *http.Client, fallbackAPIKey ...string) (Provider, error) {
	if profile.Keyless() {
		apiKey = ""
	} else if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("missing API key for provider %q (run `mote login` or set %s)", profile.Provider, profile.APIKeyEnv)
	}
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: 0} // streaming governed by caller context and per-stream idle watchdog
	}
	idleTimeout := time.Duration(profile.StreamIdleTimeoutSec) * time.Second
	var base Provider
	switch profile.Provider {
	case config.ProviderResponses, config.ProviderGemini:
		base = &nativeProvider{profile: profile, key: apiKey, client: client, streamIdleTimeout: idleTimeout}
	case config.ProviderAnthropic:
		baseURL := cmp.Or(strings.TrimRight(profile.BaseURL, "/"), "https://api.anthropic.com")
		base = &AnthropicProvider{
			BaseURL:           baseURL,
			APIKey:            apiKey,
			Headers:           profile.Headers,
			Client:            client,
			StreamIdleTimeout: idleTimeout,
		}
	case config.ProviderDeepSeek:
		baseURL := cmp.Or(strings.TrimRight(profile.BaseURL, "/"), "https://api.deepseek.com/v1")
		base = &OpenAIProvider{
			ProviderName:      "deepseek",
			BaseURL:           baseURL,
			APIKey:            apiKey,
			Headers:           profile.Headers,
			Client:            client,
			StreamIdleTimeout: idleTimeout,
		}
	case config.ProviderQwen:
		baseURL := cmp.Or(strings.TrimRight(profile.BaseURL, "/"), "https://dashscope.aliyuncs.com/compatible-mode/v1")
		base = &OpenAIProvider{
			ProviderName:      "qwen",
			BaseURL:           baseURL,
			APIKey:            apiKey,
			Headers:           profile.Headers,
			Client:            client,
			StreamIdleTimeout: idleTimeout,
		}
	case config.ProviderOpenAI, "":
		baseURL := cmp.Or(strings.TrimRight(profile.BaseURL, "/"), "https://api.openai.com/v1")
		base = &OpenAIProvider{
			ProviderName:      "openai",
			BaseURL:           baseURL,
			APIKey:            apiKey,
			Headers:           profile.Headers,
			Client:            client,
			StreamIdleTimeout: idleTimeout,
		}
	default:
		// OpenAI-compatible fallback
		baseURL := strings.TrimRight(profile.BaseURL, "/")
		if baseURL == "" {
			return nil, fmt.Errorf("custom provider %q requires base_url", profile.Provider)
		}
		base = &OpenAIProvider{
			ProviderName:      string(profile.Provider),
			BaseURL:           baseURL,
			APIKey:            apiKey,
			Headers:           profile.Headers,
			Client:            client,
			StreamIdleTimeout: idleTimeout,
		}
	}
	if profile.Prices != nil {
		base = pricedProvider{base, *profile.Prices}
	}
	var guarded Provider = &adaptive{Provider: base, profile: profile}
	if f := profile.Fallback; f != nil {
		if f.Fallback != nil || f.Model == "" {
			return nil, fmt.Errorf("invalid nested fallback")
		}
		fKey := ""
		if len(fallbackAPIKey) > 0 {
			fKey = strings.TrimSpace(fallbackAPIKey[0])
		}
		if fKey == "" {
			fKey = f.ResolveKey(nil)
		}
		if f.Keyless() || fKey != "" {
			secondary, err := NewProvider(*f, fKey, client)
			if err != nil {
				return nil, err
			}
			// Use a single retry budget across both endpoints.
			if retry, ok := secondary.(*RetryProvider); ok {
				secondary = retry.Inner
			}
			guarded = &failover{guarded, secondary, *f}
		}
	}
	return &RetryProvider{
		Inner:       guarded,
		MaxAttempts: 5,
		BaseDelay:   time.Second,
		MaxDelay:    30 * time.Second,
	}, nil
}

// EstimateCost returns an approximate USD cost for models via the unified catalog
// (embedded offline curated models + refreshed models.dev cache), with fallback heuristics.
func EstimateCost(model string, u protocol.Usage) float64 {
	if spec, _, ok := config.LookupModelSpec("", model); ok && (spec.Cost.Input > 0 || spec.Cost.Output > 0) {
		p := spec.Cost
		if p.CacheWrite == 0 {
			p.CacheWrite = p.Input * 1.25
		}
		return price(u, p)
	}
	m := strings.ToLower(model)
	var inPerM, outPerM, cachePerM float64
	switch {
	case strings.Contains(m, "deepseek-v4-pro"):
		inPerM, outPerM, cachePerM = 1.32, 3.96, 0.044
	case strings.Contains(m, "deepseek-flash"):
		inPerM, outPerM, cachePerM = 0.30, 1.20, 0.006
	case strings.Contains(m, "deepseek-reasoner"):
		inPerM, outPerM, cachePerM = 0.55, 2.19, 0.14
	case strings.Contains(m, "deepseek"):
		inPerM, outPerM, cachePerM = 0.27, 1.10, 0.07
	case strings.Contains(m, "claude-opus"):
		inPerM, outPerM, cachePerM = 15.0, 75.0, 1.50
	case strings.Contains(m, "claude-sonnet"):
		inPerM, outPerM, cachePerM = 3.0, 15.0, 0.30
	case strings.Contains(m, "claude-3-5-haiku"), strings.Contains(m, "claude-haiku"):
		inPerM, outPerM, cachePerM = 0.80, 4.0, 0.08
	case strings.Contains(m, "gemini-2.5-flash-lite"), strings.Contains(m, "gemini-2.0-flash-lite"):
		inPerM, outPerM, cachePerM = 0.10, 0.40, 0.025
	case strings.Contains(m, "gemini-2.5-flash"), strings.Contains(m, "gemini-2.0-flash"), strings.Contains(m, "gemini-flash"):
		inPerM, outPerM, cachePerM = 0.30, 2.50, 0.075
	case strings.Contains(m, "gemini-2.5-pro"), strings.Contains(m, "gemini-pro"), strings.Contains(m, "gemini"):
		inPerM, outPerM, cachePerM = 1.25, 10.0, 0.31
	case strings.Contains(m, "gpt-5-nano"):
		inPerM, outPerM, cachePerM = 0.05, 0.40, 0.005
	case strings.Contains(m, "gpt-5-mini"):
		inPerM, outPerM, cachePerM = 0.25, 2.0, 0.025
	case strings.Contains(m, "gpt-5"):
		inPerM, outPerM, cachePerM = 1.25, 10.0, 0.125
	case strings.Contains(m, "gpt-4.1-nano"):
		inPerM, outPerM, cachePerM = 0.10, 0.40, 0.025
	case strings.Contains(m, "gpt-4.1-mini"), strings.Contains(m, "gpt-4o-mini"):
		inPerM, outPerM, cachePerM = 0.40, 1.60, 0.10
	case strings.Contains(m, "gpt-4.1"), strings.Contains(m, "gpt-4o"):
		inPerM, outPerM, cachePerM = 2.0, 8.0, 0.50
	case strings.Contains(m, "o4-mini"), strings.Contains(m, "o3-mini"):
		inPerM, outPerM, cachePerM = 1.10, 4.40, 0.275
	case strings.Contains(m, "o3-pro"), strings.Contains(m, "o1-pro"):
		inPerM, outPerM, cachePerM = 20.0, 80.0, 5.0
	case strings.Contains(m, "o3"), strings.Contains(m, "o1"):
		inPerM, outPerM, cachePerM = 2.0, 8.0, 0.50
	default:
		// Budget fallback for unlisted models. Override using prices_per_million.
		inPerM, outPerM, cachePerM = 15, 75, 15
	}
	return price(u, config.Prices{Input: inPerM, Output: outPerM, CacheRead: cachePerM, CacheWrite: inPerM * 1.25})
}

func price(u protocol.Usage, p config.Prices) float64 {
	uncached := max(0, u.InputTokens-u.CacheReadTokens-u.CacheWriteTokens)
	return (float64(uncached)*p.Input + float64(u.CacheReadTokens)*p.CacheRead + float64(u.CacheWriteTokens)*p.CacheWrite + float64(u.OutputTokens)*p.Output) / 1e6
}

type pricedProvider struct {
	Provider
	prices config.Prices
}

func (p pricedProvider) Stream(ctx context.Context, req Request, delta func(Delta)) (Response, error) {
	resp, err := p.Provider.Stream(ctx, req, delta)
	resp.Usage.CostUSD = price(resp.Usage, p.prices)
	return resp, err
}
