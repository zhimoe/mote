package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
)

var (
	telemetryClient = &http.Client{
		Timeout:       time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	telemetrySem = make(chan struct{}, 8)
)

// Export only numeric usage and timing fields. Never send prompt text,
// arguments, identifiers, model names, raw errors or tool results.
func exportTrace(ctx context.Context, t protocol.TurnTrace) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	if endpoint == "" || t.FinishedAt.IsZero() || t.StartedAt.IsZero() {
		return
	}
	type obj = map[string]any
	id := func(n int) string { data := make([]byte, n); _, _ = rand.Read(data); return hex.EncodeToString(data) }
	attr := func(key string, n int) obj { return obj{"key": key, "value": obj{"intValue": fmt.Sprint(n)}} }
	status := 1
	if t.Error != "" {
		status = 2
	}
	span := obj{"name": "mote.turn", "kind": 1, "traceId": id(16), "spanId": id(8), "startTimeUnixNano": fmt.Sprint(t.StartedAt.UnixNano()), "endTimeUnixNano": fmt.Sprint(t.FinishedAt.UnixNano()), "status": obj{"code": status}, "attributes": []obj{attr("gen_ai.usage.input_tokens", t.Usage.InputTokens), attr("gen_ai.usage.output_tokens", t.Usage.OutputTokens), attr("mote.tool_calls", t.ToolCalls), attr("mote.model_duration_ms", int(t.ModelDurationMS)), attr("mote.tool_duration_ms", int(t.ToolDurationMS)), attr("mote.cost_microusd", int(t.Usage.CostUSD*1e6))}}
	resource := obj{"attributes": []obj{{"key": "service.name", "value": obj{"stringValue": "mote"}}}}
	payload := obj{"resourceSpans": []obj{{"resource": resource, "scopeSpans": []obj{{"scope": obj{"name": "mote.runtime"}, "spans": []obj{span}}}}}}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	select {
	case telemetrySem <- struct{}{}:
	default:
		return
	}
	baseCtx := context.WithoutCancel(ctx)
	go func() {
		defer func() { <-telemetrySem }()
		reqCtx, cancel := context.WithTimeout(baseCtx, time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := telemetryClient.Do(req)
		if err == nil {
			_, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			if closeErr := resp.Body.Close(); drainErr != nil || closeErr != nil {
				slog.Debug("telemetry response cleanup failed")
			}
		}
	}()
}
