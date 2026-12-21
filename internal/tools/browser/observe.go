package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

type browserError struct{ code, message string }

func (e *browserError) Error() string {
	return fmt.Sprintf("agent-browser [%s]: %s", e.code, e.message)
}

func failure(code string, detail any) error {
	msg := fmt.Sprint(detail)
	if strings.HasPrefix(msg, "Unknown ref:") {
		code = "stale_ref"
	}
	switch code {
	case "session_limit":
		msg = "browser session limit reached; close an unused label from tabs or raise web.browser_max_sessions"
	case "engine_not_installed", "driver_not_installed", "driver_failed_to_start", "engine_unsupported_version":
		msg += "; check Chrome and agent-browser in browser settings"
	case "":
		code = "command_failed"
	}
	return &browserError{code, msg}
}

// Keep request diagnostics useful without forwarding headers, queries, error
// stacks or pending request payloads into the model context.
func cleanObservation(raw json.RawMessage) (json.RawMessage, error) {
	var obs map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obs); err != nil {
		return nil, err
	}
	if network := obs["network"]; len(network) > 0 {
		var n struct {
			Requests int  `json:"requests"`
			Settled  bool `json:"settled"`
			Waited   int  `json:"waitedMs"`
			Failed   []struct {
				Method string `json:"method"`
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"failed"`
			Pending    []json.RawMessage `json:"pending"`
			PageErrors []json.RawMessage `json:"pageErrors"`
		}
		if err := json.Unmarshal(network, &n); err != nil {
			return nil, err
		}
		for i, r := range n.Failed {
			n.Failed[i].URL = ""
			if u, err := url.Parse(r.URL); err == nil && (u.Scheme == "" || u.Scheme == "http" || u.Scheme == "https") {
				n.Failed[i].URL = u.EscapedPath()
			}
		}
		obs["network"], _ = json.Marshal(map[string]any{"requests": n.Requests, "settled": n.Settled, "waitedMs": n.Waited, "failed": n.Failed, "pending": len(n.Pending), "pageErrors": len(n.PageErrors)})
	}
	return json.Marshal(obs)
}

func canObserve(action string) bool {
	switch action {
	case "open", "click", "fill", "type", "press", "wait", "back", "forward", "reload", "act":
		return true
	}
	return false
}

// A fallback may only read the resulting page, never repeat an action.
func observeResult(ctx context.Context, run runner, base []string, action, mode, out string, full bool) (string, error) {
	var data struct {
		RefsValid   *bool `json:"refsValid"`
		Observation *struct{ Snapshot struct{ Kind string } }
	}
	_ = json.Unmarshal([]byte(out), &data)
	history := action == "back" || action == "forward"
	if mode == "" {
		if !history || data.RefsValid == nil || *data.RefsValid {
			return out, nil
		}
		mode = "snapshot"
	}
	if data.Observation != nil && (mode == "auto" || mode == "snapshot" && data.Observation.Snapshot.Kind == "full") {
		return out, nil
	}
	obs := []string{"snapshot", "-i"}
	if full {
		obs = obs[:1]
	}
	if mode == "diff" {
		obs = []string{"diff", "snapshot"}
	}
	result, err := run(ctx, mode, append(slices.Clone(base), obs...))
	if err != nil {
		return "", fmt.Errorf("%s succeeded, observation failed; do not repeat the action: %w", action, err)
	}
	if history || data.Observation != nil {
		if json.Valid([]byte(result)) && json.Valid([]byte(out)) {
			b, _ := json.Marshal(map[string]json.RawMessage{"actionResult": []byte(out), "page": []byte(result)})
			return string(b), nil
		}
	}
	return result, nil
}

func recoverRef(ctx context.Context, run runner, base []string, err error) (string, error) {
	var failed *browserError
	if !errors.As(err, &failed) || failed.code != "stale_ref" {
		return "", err
	}
	page, readErr := run(ctx, "snapshot", append(slices.Clone(base), "snapshot", "-i"))
	if readErr != nil {
		return "", errors.Join(err, readErr)
	}
	return "", fmt.Errorf("%w; reselect from this fresh snapshot before continuing; no retry was attempted: %s", err, page)
}

// Native flow steps include raw commands, labels and URLs. Export only an
// allowlisted outline. A scheduled run must re-resolve controls and approvals.
func flowOutline(raw string) (string, error) {
	var response struct {
		Steps []struct {
			Seq      int
			Command  string
			OK       bool
			Requests int
		}
	}
	if err := json.Unmarshal([]byte(raw), &response); err != nil {
		return "", err
	}
	var draft strings.Builder
	draft.WriteString("SOP draft — replace placeholders with verified semantic labels. Never replay raw HTTP.\n")
	for _, step := range response.Steps {
		action, _, _ := strings.Cut(step.Command, " ")
		switch action {
		case "navigate":
			action = "open [approved URL]"
		case "fill", "type":
			action += " [field] [parameter]"
		case "click", "press", "upload", "download":
			action += " [verified target; check approval]"
		case "wait", "snapshot", "back", "forward", "reload", "get":
		default:
			action = "manual review"
		}
		fmt.Fprintf(&draft, "%d. %s (ok=%t, requests=%d)\n", step.Seq, action, step.OK, step.Requests)
	}
	draft.WriteString("Schedule only after review: use browser with fresh refs, verify the result, stop on login/approval or unexpected changes, and close this label.")
	return draft.String(), nil
}
