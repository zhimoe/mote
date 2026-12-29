package llm

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrorKind classifies LLM HTTP/API failures for retry & recovery decisions.
type ErrorKind string

const (
	ErrKindAuth            ErrorKind = "auth"
	ErrKindRateLimit       ErrorKind = "rate_limit"
	ErrKindOverloaded      ErrorKind = "overloaded"
	ErrKindServer          ErrorKind = "server"
	ErrKindBadRequest      ErrorKind = "bad_request"
	ErrKindContextOverflow ErrorKind = "context_overflow"
	ErrKindNetwork         ErrorKind = "network"
)

// incompleteStreamError marks an SSE stream that hit EOF before emitting a
// terminal stop/finish reason (for example an upstream provider mid-stream drop).
type incompleteStreamError struct {
	provider string
}

func (e *incompleteStreamError) Error() string {
	return fmt.Sprintf("incomplete %s stream: missing stop reason", e.provider)
}

// APIError is a classified error returned by a Provider.
type APIError struct {
	Provider   string
	StatusCode int
	Kind       ErrorKind
	Message    string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s API error (%s, HTTP %d): %s", e.Provider, e.Kind, e.StatusCode, e.Message)
}

func (e *APIError) Retryable() bool {
	return e.Kind == ErrKindRateLimit || e.Kind == ErrKindOverloaded || e.Kind == ErrKindServer || e.Kind == ErrKindNetwork
}

// ClassifyHTTPStatus builds a classified APIError from an HTTP status, headers, and body.
func ClassifyHTTPStatus(provider string, status int, hdr http.Header, body string) *APIError {
	msg := strings.TrimSpace(body)
	if len(msg) > 512 {
		cut := 512
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "..."
	}
	lower := strings.ToLower(msg)
	kind := ErrKindServer
	switch {
	case status == 401 || status == 403:
		kind = ErrKindAuth
	case status == 429:
		kind = ErrKindRateLimit
	case status == 529 || strings.Contains(lower, "overloaded"):
		kind = ErrKindOverloaded
	case status >= 500:
		kind = ErrKindServer
	case status == 413:
		kind = ErrKindContextOverflow
	case status == 400 || status == 422:
		if strings.Contains(lower, "context_length") ||
			strings.Contains(lower, "maximum context") ||
			strings.Contains(lower, "too many tokens") ||
			strings.Contains(lower, "token count exceeds") ||
			strings.Contains(lower, "request_too_large") ||
			strings.Contains(lower, "prompt is too long") {
			kind = ErrKindContextOverflow
		} else {
			kind = ErrKindBadRequest
		}
	}
	return &APIError{
		Provider:   provider,
		StatusCode: status,
		Kind:       kind,
		Message:    msg,
		RetryAfter: parseRetryAfter(hdr),
	}
}

func parseRetryAfter(hdr http.Header) time.Duration {
	if hdr == nil {
		return 0
	}
	if ms := strings.TrimSpace(hdr.Get("retry-after-ms")); ms != "" {
		if v, err := strconv.ParseInt(ms, 10, 64); err == nil && v > 0 {
			return time.Duration(v) * time.Millisecond
		}
	}
	if ra := strings.TrimSpace(hdr.Get("Retry-After")); ra != "" {
		if secs, err := strconv.ParseFloat(ra, 64); err == nil && secs > 0 {
			return time.Duration(secs * float64(time.Second))
		}
		if t, err := http.ParseTime(ra); err == nil {
			if d := time.Until(t); d > 0 {
				return d
			}
		}
	}
	return 0
}

// RetryProvider wraps a Provider with exponential backoff, jitter, and Retry-After handling.
type RetryProvider struct {
	Inner       Provider
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

func (r *RetryProvider) Name() string {
	return r.Inner.Name()
}

func (r *RetryProvider) Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error) {
	attempts := max(1, r.MaxAttempts)
	baseDelay := r.BaseDelay
	if baseDelay <= 0 {
		baseDelay = time.Second
	}
	maxDelay := r.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 30 * time.Second
	}

	var lastErr error
	idleRetries := 0
	incompleteRetries := 0
	for attempt := range attempts {
		emitted := false
		emittedText := false
		wrappedDelta := func(d Delta) {
			emitted = true
			if d.Text != "" {
				emittedText = true
			}
			if onDelta != nil {
				onDelta(d)
			}
		}
		resp, err := r.Inner.Stream(ctx, req, wrappedDelta)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil || attempt == attempts-1 {
			return resp, err
		}
		var delay time.Duration
		if _, ok := errors.AsType[*incompleteStreamError](err); ok {
			// Retry an upstream mid-stream drop at most once when no visible
			// assistant text has been streamed yet (thinking-only drops are safe).
			if emittedText || incompleteRetries >= 1 {
				return resp, err
			}
			incompleteRetries++
			if emitted && onDelta != nil {
				onDelta(Delta{ResetThinking: true})
			}
		} else if emitted {
			return resp, err
		} else if apiErr, ok := errors.AsType[*APIError](err); ok {
			if !apiErr.Retryable() {
				return resp, err
			}
			delay = apiErr.RetryAfter
		} else if _, ok := errors.AsType[*streamIdleError](err); ok {
			// Cap pre-header idle stall retries at 1 to avoid repeated billing
			// when a slow reasoning model exceeds stream_idle_timeout_sec.
			if idleRetries >= 1 {
				return resp, err
			}
			idleRetries++
		} else if !isTransientNetErr(err) {
			return resp, err
		}

		if delay <= 0 {
			shift := min(attempt, 30)
			if baseDelay > maxDelay>>shift {
				delay = maxDelay
			} else {
				delay = min(baseDelay<<shift, maxDelay)
			}
			// Add +/- 20% jitter.
			jitter := time.Duration(float64(delay) * (0.8 + rand.Float64()*0.4))
			delay = jitter
		}
		if delay > maxDelay {
			delay = maxDelay
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Response{}, ctx.Err()
		case <-timer.C:
		}
	}
	return Response{}, lastErr
}

func isTransientNetErr(err error) bool {
	if _, ok := errors.AsType[*streamIdleError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*incompleteStreamError](err); ok {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}
