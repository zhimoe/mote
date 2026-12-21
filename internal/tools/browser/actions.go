package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/workspace"
)

func decodeResult(raw string) (string, error) {
	var reply struct {
		Type    string
		Code    string
		Success bool
		Data    map[string]json.RawMessage
		Error   any
	}
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		if strings.HasPrefix(strings.TrimSpace(raw), "{") {
			return "", fmt.Errorf("invalid or truncated agent-browser JSON: %w", err)
		}
		return strings.TrimSpace(raw), nil
	}
	if !reply.Success {
		if reply.Code == "" {
			reply.Code = reply.Type
		}
		return "", failure(reply.Code, reply.Error)
	}
	for _, k := range []string{"lifecycle", "refs", "removedRefs"} {
		delete(reply.Data, k)
	}
	if obs := reply.Data["observation"]; len(obs) > 0 {
		clean, err := cleanObservation(obs)
		if err != nil {
			return "", fmt.Errorf("action succeeded, cannot parse observation; do not repeat: %w", err)
		}
		reply.Data["observation"] = clean
	}
	b, err := json.Marshal(reply.Data)
	return string(b), err
}

func waitArgs(kind, value string) ([]string, error) {
	switch kind {
	case "", "selector", "ms":
		if value == "" && kind == "" {
			value = "1000"
		}
		if value != "" && !strings.HasPrefix(value, "-") {
			return []string{"wait", value}, nil
		}
	case "text", "url", "load":
		if value != "" && !strings.HasPrefix(value, "-") {
			return []string{"wait", "--" + kind, value}, nil
		}
	}
	return nil, errors.New("wait requires a selector, milliseconds, text, URL pattern or load state")
}

type step struct {
	Action  string `json:"action"`
	Ref     string `json:"ref"`
	Value   string `json:"value"`
	Confirm bool   `json:"confirm"`
	Reason  string `json:"reason"`
}

func parseSteps(input any) ([]step, error) {
	b, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	var steps []step
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&steps); err != nil || len(steps) < 1 || len(steps) > 8 {
		return nil, errors.New("act requires 1–8 fill, type or final click steps")
	}
	for i, s := range steps {
		if s.Ref == "" || strings.HasPrefix(s.Ref, "-") || strings.HasPrefix(s.Value, "--") || s.Value == "-p" {
			return nil, fmt.Errorf("invalid step %d ref/value", i+1)
		}
		if s.Action != "fill" && s.Action != "type" && !(s.Action == "click" && i == len(steps)-1) {
			return nil, errors.New("only fill/type and one optional final click are allowed; navigate separately")
		}
	}
	return steps, nil
}

func (h Hooks) batch(ctx context.Context, steps []step, base []string, run runner) (string, error) {
	if h.Policy == nil {
		return "", errors.New("act requires a browser policy evaluator")
	}
	url := func() (string, error) {
		raw, err := run(ctx, "get url", append(slices.Clone(base), "get", "url"))
		if err != nil {
			return "", err
		}
		var data struct{ URL string }
		if json.Unmarshal([]byte(raw), &data) != nil || data.URL == "" {
			return "", errors.New("cannot verify batch page")
		}
		return data.URL, nil
	}
	start, err := url()
	if err != nil {
		return "", err
	}
	var out string
	for i, s := range steps {
		decision, reason := h.Policy(ctx, map[string]any{"action": s.Action, "ref": s.Ref, "value": s.Value, "confirm": s.Confirm, "reason": s.Reason})
		if decision == security.DecisionDeny {
			return "", fmt.Errorf("step %d denied: %s", i+1, reason)
		}
		if decision != security.DecisionAllow || s.Confirm {
			if h.Confirm == nil {
				return "", errors.New("batch needs interactive confirmation")
			}
			approved, err := h.Confirm(ctx, "browser "+s.Action+" "+s.Ref, strings.TrimSpace(reason+" "+s.Reason))
			if err != nil {
				return "", err
			}
			if !approved {
				return "", fmt.Errorf("step %d denied by user", i+1)
			}
		}
		current, err := url()
		if err != nil {
			return "", err
		}
		if start != current {
			return "", fmt.Errorf("page changed before step %d; take a fresh snapshot", i+1)
		}
		args := append(slices.Clone(base), s.Action, s.Ref)
		if s.Action != "click" {
			args = append(args, s.Value)
		}
		out, err = run(ctx, s.Action, args)
		if err != nil {
			return "", fmt.Errorf("step %d failed; earlier steps may have completed: %w", i+1, err)
		}
	}
	return out, nil
}

// Do not return cookies, headers, request bodies, credentials or query strings.
func networkSummary(raw string) (string, error) {
	var payload struct {
		Requests []struct {
			Method string `json:"method"`
			URL    string `json:"url"`
			Status int    `json:"status"`
			Type   string `json:"resourceType"`
		}
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return "", err
	}
	for i := range payload.Requests {
		request := &payload.Requests[i]
		u, err := url.Parse(request.URL)
		request.URL = ""
		if err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			request.URL = u.Scheme + "://" + u.Host + u.EscapedPath()
		}
	}
	data, err := json.Marshal(payload.Requests)
	return string(data), err
}

// Chrome can defer reading the selected file until the form is submitted.
// Hold the approved copy until the task closes.
func stageUpload(ws, name string) (string, error) {
	if !validDownloadTarget(name) {
		return "", errors.New("upload requires a non-hidden filename in the workspace root")
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		return "", err
	}
	defer root.Close()
	img, err := workspace.Read(root, name)
	if err != nil {
		return "", err
	}
	if !img.Exists {
		return "", os.ErrNotExist
	}
	dir, err := os.MkdirTemp(ws, ".mote-upload-")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, img.Data, 0600); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return path, nil
}
