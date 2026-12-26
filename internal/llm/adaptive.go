package llm

import (
	"context"
	"errors"
	"fmt"

	"github.com/zhimoe/mote/internal/config"
)

type adaptive struct {
	Provider
	profile config.ProviderProfile
}

func (p *adaptive) Stream(ctx context.Context, r Request, emit func(Delta)) (Response, error) {
	c := p.profile.Features(r.Model)
	if !*c.Vision {
		for _, m := range r.Messages {
			if len(m.Images) > 0 || (m.ToolRes != nil && len(m.ToolRes.Images) > 0) {
				return Response{}, fmt.Errorf("model %s has vision disabled; switch to a vision model", r.Model)
			}
		}
	}
	if !*c.Tools {
		r.Tools = nil
	}
	if !*c.Structured {
		r.OutputSchema = ""
	}
	if !*c.Reasoning {
		r.ThinkingBudget = 0
		r.ReasoningEffort = ""
	}
	if !*c.Temperature {
		r.Temperature = nil
	}
	return p.Provider.Stream(ctx, r, emit)
}

type failover struct {
	Provider
	secondary Provider
	profile   config.ProviderProfile
}

func (p *failover) Stream(ctx context.Context, r Request, emit func(Delta)) (Response, error) {
	sent := false
	res, err := p.Provider.Stream(ctx, r, func(d Delta) {
		sent = true
		if emit != nil {
			emit(d)
		}
	})
	if err == nil || sent || ctx.Err() != nil {
		return res, err
	}
	api, ok := errors.AsType[*APIError](err)
	if !(ok && api.Retryable() || isTransientNetErr(err)) {
		return res, err
	}
	f := p.profile
	if len(r.Tools) > 0 && !*f.Features(f.Model).Tools {
		return res, err
	}
	r.Model = f.Model
	r.ExtraHeaders = nil
	r.Temperature = f.Temperature
	r.ReasoningEffort = f.ReasoningEffort
	r.ThinkingBudget = f.ThinkingBudget
	if f.MaxTokens > 0 {
		r.MaxTokens = min(r.MaxTokens, f.MaxTokens)
	}
	out, err := p.secondary.Stream(ctx, r, emit)
	if out.Metadata == nil {
		out.Metadata = map[string]any{}
	}
	out.Metadata["fallback_model"] = f.Model
	return out, err
}
