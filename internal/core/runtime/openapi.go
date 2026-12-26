package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/tools"
	"github.com/zhimoe/mote/internal/workspace"
	"gopkg.in/yaml.v3"
)

type apiParam struct {
	Name        string `yaml:"name"`
	In          string `yaml:"in"`
	Required    bool   `yaml:"required"`
	Description string `yaml:"description"`
}
type apiDocument struct {
	OpenAPI string `yaml:"openapi"`
	Servers []struct {
		URL string `yaml:"url"`
	} `yaml:"servers"`
	Paths map[string]struct {
		Parameters []apiParam `yaml:"parameters"`
		Get        *struct {
			ID         string     `yaml:"operationId"`
			Summary    string     `yaml:"summary"`
			Parameters []apiParam `yaml:"parameters"`
		} `yaml:"get"`
	} `yaml:"paths"`
}

var apiName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,60}$`)

// Only expose explicitly configured read operations. HTTP policy, credentials,
// approval, origin grants and response size limits remain owned by web_fetch.
func (r *Runtime) registerAPI(file string) error {
	if !filepath.IsLocal(file) {
		return errors.New("OpenAPI file must be workspace relative")
	}
	root, err := os.OpenRoot(r.Config.Workspace)
	if err != nil {
		return err
	}
	defer func() {
		if err := root.Close(); err != nil {
			slog.Debug("failed to close root")
		}
	}()
	data, err := workspace.ReadLimited(root, file, 1<<20)
	if err != nil {
		return err
	}
	if !data.Exists {
		return os.ErrNotExist
	}
	var doc apiDocument
	if err := yaml.Unmarshal(data.Data, &doc); err != nil {
		return err
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.") || len(doc.Servers) == 0 {
		return errors.New("expected OpenAPI 3 with servers")
	}
	base, err := url.Parse(doc.Servers[0].URL)
	if err != nil || base.Scheme != "https" && base.Scheme != "http" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || strings.ContainsAny(base.Host, "{}") || strings.ContainsAny(base.Path, "{}") {
		return errors.New("invalid OpenAPI base URL")
	}
	for _, path := range slices.Sorted(maps.Keys(doc.Paths)) {
		spec := doc.Paths[path]
		op := spec.Get
		if op == nil || !apiName.MatchString(op.ID) || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#") {
			continue
		}
		props := map[string]any{}
		required := []string{}
		params := append(slices.Clone(spec.Parameters), op.Parameters...)
		valid := true
		for _, p := range params {
			if p.Name == "" || p.In != "path" && p.In != "query" {
				valid = false
				break
			}
			props[p.Name] = map[string]any{"type": "string", "description": p.Description}
			if p.Required || p.In == "path" {
				required = append(required, p.Name)
			}
		}
		if !valid {
			continue
		}
		name := "api_" + op.ID
		// Inner web_fetch enforces egress/origin-scoped approval and SSRF; keep
		// IsTainted so the stripped inner output is framed once cleanly.
		t := &tools.FuncTool{ToolName: name, Risk: protocol.RiskRead, IsTainted: true, ToolDesc: "GET " + base.Host + path + " " + op.Summary, ToolParams: map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}, ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			route := path
			q := url.Values{}
			for _, p := range params {
				value, ok := args[p.Name].(string)
				if !ok {
					if p.Required || p.In == "path" {
						return "", fmt.Errorf("missing %s", p.Name)
					}
					continue
				}
				if p.In == "path" {
					if value == "" || value == "." || value == ".." || strings.ContainsAny(value, "/\\") {
						return "", errors.New("expected a single path segment")
					}
					route = strings.ReplaceAll(route, "{"+p.Name+"}", url.PathEscape(value))
				} else {
					q.Set(p.Name, value)
				}
			}
			if strings.ContainsAny(route, "{}") {
				return "", errors.New("missing path parameter")
			}
			endpoint := strings.TrimRight(base.String(), "/") + route
			if len(q) > 0 {
				endpoint += "?" + q.Encode()
			}
			return r.invoke(ctx, "web_fetch", map[string]any{"url": endpoint})
		}}
		if err := r.Registry.Register(t); err != nil {
			return err
		}
		r.Registry.Defer(name)
	}
	return nil
}
