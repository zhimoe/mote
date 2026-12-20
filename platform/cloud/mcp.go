package cloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	mcpSlugPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	headerNamePatter = regexp.MustCompile(`^[A-Za-z0-9-]{1,80}$`)
	envNamePattern   = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)
)

type mcpRequest struct {
	Name                string            `json:"name"`
	Slug                string            `json:"slug"`
	Transport           string            `json:"transport"`
	URL                 string            `json:"url"`
	Command             string            `json:"command"`
	Args                []string          `json:"args"`
	Headers             map[string]string `json:"headers"`
	Env                 map[string]string `json:"env"`
	Enabled             *bool             `json:"enabled"`
	RequireConfirmation *bool             `json:"require_confirmation"`
	TimeoutSec          int               `json:"timeout_sec"`
}

var forbiddenMCPHeaders = map[string]bool{
	"host": true, "content-length": true, "transfer-encoding": true, "connection": true,
	"upgrade": true, "te": true, "trailer": true, "proxy-connection": true, "proxy-authorization": true,
}

var reservedMCPEnv = map[string]bool{
	"PATH": true, "HOME": true, "TMPDIR": true, "MOTE_CONFIG_DIR": true, "MOTE_DATA_DIR": true,
	"MOTE_SERVE_TOKEN": true, "MOTE_CLOUD_LLM_KEY": true, "LD_PRELOAD": true, "DYLD_INSERT_LIBRARIES": true,
}

func cleanSecretMap(in map[string]string, isHeader bool) (map[string]string, error) {
	out := map[string]string{}
	if len(in) > 32 {
		return nil, errors.New("最多配置 32 个条目")
	}
	for rawKey, value := range in {
		key := strings.TrimSpace(rawKey)
		if key == "" {
			continue
		}
		if strings.ContainsAny(value, "\r\n") || strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("%q 的值包含非法字符", key)
		}
		if isHeader {
			if !headerNamePatter.MatchString(key) {
				return nil, fmt.Errorf("无效的 Header 名称 %q", key)
			}
			if forbiddenMCPHeaders[strings.ToLower(key)] {
				return nil, fmt.Errorf("不支持自定义 Header %q", key)
			}
		} else {
			if !envNamePattern.MatchString(key) {
				return nil, fmt.Errorf("无效的环境变量名称 %q", key)
			}
			if reservedMCPEnv[key] {
				return nil, fmt.Errorf("环境变量 %q 为保留变量", key)
			}
		}
		if len(value) > 8192 {
			return nil, fmt.Errorf("%q 的值过长", key)
		}
		out[key] = value
	}
	return out, nil
}

func mergeSecretMap(existing, incoming map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range incoming {
		if v == "" {
			if old, ok := existing[k]; ok {
				out[k] = old
			}
			continue
		}
		out[k] = v
	}
	return out
}

func normalizeMCPRequest(req *mcpRequest) error {
	req.Name = strings.TrimSpace(req.Name)
	req.Slug = strings.ToLower(strings.TrimSpace(req.Slug))
	req.Transport = strings.ToLower(strings.TrimSpace(req.Transport))
	if req.Name == "" || len([]rune(req.Name)) > 80 {
		return errors.New("名称为必填项且不能超过 80 个字符")
	}
	if req.Slug == "" {
		req.Slug = slugifySkill(req.Name)
		if req.Slug == "" {
			req.Slug = "mcp-" + randomHex(3)
		}
	}
	if !mcpSlugPattern.MatchString(req.Slug) {
		return errors.New("标识只能包含小写字母、数字和连字符，且以字母或数字开头（最长 48 字符）")
	}
	if req.Transport == "" {
		req.Transport = "http"
	}
	if req.TimeoutSec <= 0 {
		req.TimeoutSec = 20
	}
	if req.TimeoutSec > 120 {
		return errors.New("超时时间不能超过 120 秒")
	}
	switch req.Transport {
	case "http", "sse":
		req.Transport = "http"
		req.URL = strings.TrimSpace(req.URL)
		if len(req.URL) > 1024 {
			return errors.New("URL 过长")
		}
		parsed, err := url.Parse(req.URL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return errors.New("请输入有效的 http(s) MCP 服务地址")
		}
		if parsed.Fragment != "" {
			return errors.New("MCP 地址不能包含 # 片段")
		}
		req.Command, req.Args = "", nil
	case "stdio":
		req.Command = strings.TrimSpace(req.Command)
		if req.Command == "" || len(req.Command) > 300 {
			return errors.New("stdio 模式需要填写启动命令")
		}
		if len(req.Args) > 32 {
			return errors.New("参数数量不能超过 32 个")
		}
		for _, a := range req.Args {
			if len(a) > 500 || strings.ContainsRune(a, 0) {
				return errors.New("参数过长或包含非法字符")
			}
		}
		req.URL = ""
	default:
		return errors.New("不支持的传输方式，仅支持 http 或 stdio")
	}
	return nil
}

func (s *Server) handleListMCP(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	list, err := s.store.ListMCP(r.Context(), user.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	views := make([]MCPView, 0, len(list))
	for _, m := range list {
		views = append(views, m.View())
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": views, "stdio_enabled": s.cfg.AllowStdioMCP})
}

func (s *Server) handleCreateMCP(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	var req mcpRequest
	if !decodeJSON(w, r, 256<<10, &req) {
		return
	}
	if err := normalizeMCPRequest(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_mcp", err.Error())
		return
	}
	if req.Transport == "stdio" && !s.cfg.AllowStdioMCP {
		writeError(w, http.StatusBadRequest, "stdio_disabled", "当前部署仅支持远程 HTTP MCP，未开启 stdio MCP")
		return
	}
	headers := map[string]string{}
	var err error
	if req.Transport == "http" {
		if headers, err = cleanSecretMap(req.Headers, true); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_headers", err.Error())
			return
		}
		headers = mergeSecretMap(nil, headers)
	}
	env := map[string]string{}
	if req.Transport == "stdio" {
		if env, err = cleanSecretMap(req.Env, false); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_env", err.Error())
			return
		}
		env = mergeSecretMap(nil, env)
	}
	enc, err := encryptSecrets(s.cfg.SecretKey, MCPSecret{Headers: headers, Env: env})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "无法保存凭据")
		return
	}
	now := s.now()
	m := MCPServer{
		ID: newID(), UserID: user.ID, Slug: req.Slug, Name: req.Name, Transport: req.Transport, URL: req.URL,
		Command: req.Command, Args: req.Args, Secrets: MCPSecret{Headers: headers, Env: env, encrypted: enc},
		Enabled: req.Enabled == nil || *req.Enabled, RequireConfirmation: req.RequireConfirmation != nil && *req.RequireConfirmation,
		TimeoutSec: req.TimeoutSec, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.CreateMCP(r.Context(), m); errors.Is(err, ErrConflict) {
		writeError(w, http.StatusConflict, "slug_exists", "已存在相同标识的 MCP 服务")
		return
	} else if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, m.View())
}

func (s *Server) handleUpdateMCP(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	existing, err := s.store.GetMCP(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req mcpRequest
	if !decodeJSON(w, r, 256<<10, &req) {
		return
	}
	if err := normalizeMCPRequest(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_mcp", err.Error())
		return
	}
	if req.Transport == "stdio" && !s.cfg.AllowStdioMCP {
		writeError(w, http.StatusBadRequest, "stdio_disabled", "当前部署仅支持远程 HTTP MCP，未开启 stdio MCP")
		return
	}
	oldSecrets, err := decryptSecrets(s.cfg.SecretKey, existing.Secrets.encrypted)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "secret_error", "现有凭据无法解密，请删除后重新创建")
		return
	}
	headers, env := map[string]string{}, map[string]string{}
	if req.Transport == "http" {
		cleaned, err := cleanSecretMap(req.Headers, true)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_headers", err.Error())
			return
		}
		headers = mergeSecretMap(oldSecrets.Headers, cleaned)
	}
	if req.Transport == "stdio" {
		cleaned, err := cleanSecretMap(req.Env, false)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_env", err.Error())
			return
		}
		env = mergeSecretMap(oldSecrets.Env, cleaned)
	}
	enc, err := encryptSecrets(s.cfg.SecretKey, MCPSecret{Headers: headers, Env: env})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "无法保存凭据")
		return
	}
	configChanged := existing.Slug != req.Slug || existing.Name != req.Name || existing.Transport != req.Transport ||
		existing.URL != req.URL || existing.Command != req.Command || !equalStrings(existing.Args, req.Args) ||
		existing.TimeoutSec != req.TimeoutSec || !equalStringMaps(oldSecrets.Headers, headers) || !equalStringMaps(oldSecrets.Env, env)
	existing.Slug, existing.Name, existing.Transport, existing.URL = req.Slug, req.Name, req.Transport, req.URL
	existing.Command, existing.Args = req.Command, req.Args
	existing.Secrets = MCPSecret{Headers: headers, Env: env, encrypted: enc}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	if req.RequireConfirmation != nil {
		existing.RequireConfirmation = *req.RequireConfirmation
	}
	existing.TimeoutSec = req.TimeoutSec
	if configChanged {
		// Configuration changed: previous probe result is no longer meaningful.
		existing.LastStatus, existing.LastError, existing.LastToolCount, existing.LastTestedAt = "", "", 0, nil
	}
	existing.UpdatedAt = s.now()
	if err := s.store.UpdateMCP(r.Context(), existing); errors.Is(err, ErrConflict) {
		writeError(w, http.StatusConflict, "slug_exists", "已存在相同标识的 MCP 服务")
		return
	} else if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, existing.View())
}

func (s *Server) handleDeleteMCP(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if err := s.store.DeleteMCP(r.Context(), user.ID, r.PathValue("id")); err != nil {
		writeAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestMCP(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	m, err := s.store.GetMCP(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if m.Transport != "http" {
		writeError(w, http.StatusBadRequest, "stdio_not_testable", "stdio MCP 仅在会话沙箱内启动，请在新对话中启用后测试")
		return
	}
	secrets, err := decryptSecrets(s.cfg.SecretKey, m.Secrets.encrypted)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "secret_error", "凭据无法解密")
		return
	}
	timeout := time.Duration(m.TimeoutSec) * time.Second
	if timeout <= 0 || timeout > 30*time.Second {
		timeout = 20 * time.Second
	}
	start := time.Now()
	tools, probeErr := probeHTTPMCP(r.Context(), m.URL, secrets.Headers, timeout)
	latency := time.Since(start).Milliseconds()
	result := MCPTestResult{LatencyMS: latency, Tools: []MCPTool{}}
	status := "connected"
	errMsg := ""
	if probeErr != nil {
		status = "error"
		errMsg = sanitizeProbeError(probeErr, secrets.Headers)
		result.Error = errMsg
	} else {
		for _, t := range tools {
			result.Tools = append(result.Tools, t)
		}
		result.OK = true
	}
	testedAt := s.now()
	if err := s.store.SetMCPTestResult(r.Context(), user.ID, m.ID, status, errMsg, len(result.Tools), testedAt); err != nil {
		s.logger.Warn("store mcp test result", "error", err)
	}
	writeJSON(w, http.StatusOK, result)
}

func sanitizeProbeError(err error, headers map[string]string) string {
	msg := err.Error()
	for _, secret := range headers {
		if len(secret) >= 4 {
			msg = strings.ReplaceAll(msg, secret, "***")
		}
	}
	return truncateRunes(msg, 400)
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range h.headers {
		clone.Header.Set(k, v)
	}
	return h.base.RoundTrip(clone)
}

func probeHTTPMCP(ctx context.Context, endpoint string, headers map[string]string, timeout time.Duration) ([]MCPTool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.ResponseHeaderTimeout = timeout
	client := &http.Client{Transport: &headerRoundTripper{base: base, headers: headers}}
	transport := &mcpsdk.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client}
	sdkClient := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "mote-cloud-probe", Version: "1.0.0"}, nil)
	session, err := sdkClient.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("连接失败: %w", err)
	}
	defer func() {
		closeCtx, cancelClose := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelClose()
		_ = closeCtx
		_ = session.Close()
	}()
	res, err := session.ListTools(ctx, &mcpsdk.ListToolsParams{})
	if err != nil {
		return nil, fmt.Errorf("列出工具失败: %w", err)
	}
	tools := make([]MCPTool, 0, len(res.Tools))
	for _, t := range res.Tools {
		tools = append(tools, MCPTool{Name: t.Name, Description: t.Description})
	}
	return tools, nil
}
