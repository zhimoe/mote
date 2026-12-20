package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

var builtinSkillCatalog = []RuntimeSkill{
	{Name: "docx", Description: "Word 文档读取、生成与编辑", Source: "builtin", Builtin: true},
	{Name: "xlsx", Description: "Excel 工作簿读取、统计与公式图表", Source: "builtin", Builtin: true},
	{Name: "pdf", Description: "PDF 文本与表格提取", Source: "builtin", Builtin: true},
	{Name: "pptx", Description: "PowerPoint 演示文稿生成与读取", Source: "builtin", Builtin: true},
}

type agentPlan struct {
	Config       map[string]any
	Skills       []SandboxSkill
	Env          map[string]string
	Hash         string
	Runtime      SessionRuntime
	SkillObjects []string
}

// buildAgentPlan resolves the session's selected skills and MCP servers into
// a deterministic Mote worker configuration, env, and skill package set.
func (s *Server) buildAgentPlan(ctx context.Context, sess Session) (agentPlan, error) {
	plan := agentPlan{Runtime: SessionRuntime{Model: s.cfg.LLM.Model, Skills: []RuntimeSkill{}, MCP: []RuntimeMCP{}}}
	plan.Runtime.Skills = append(plan.Runtime.Skills, builtinSkillCatalog...)

	skills, err := s.store.GetSkillsByIDs(ctx, sess.UserID, sess.SelectedSkillIDs)
	if err != nil {
		return plan, fmt.Errorf("load selected skills: %w", err)
	}
	type skillSeal struct {
		ID      string `json:"id"`
		Slug    string `json:"slug"`
		Version int    `json:"version"`
	}
	seals := make([]skillSeal, 0, len(skills))
	for _, sk := range skills {
		if !sk.Enabled {
			continue
		}
		pkg, err := s.readSkillPackage(ctx, sk.ObjectKey)
		if err != nil {
			return plan, apiErr(http.StatusBadGateway, "skill_storage_error", fmt.Sprintf("加载技能「%s」失败：%s", sk.Name, err.Error()))
		}
		plan.Skills = append(plan.Skills, SandboxSkill{Slug: sk.Slug, Files: pkg})
		plan.Runtime.Skills = append(plan.Runtime.Skills, RuntimeSkill{
			ID: sk.ID, Slug: sk.Slug, Name: sk.Name, Description: sk.Description, Source: "user",
		})
		seals = append(seals, skillSeal{ID: sk.ID, Slug: sk.Slug, Version: sk.Version})
	}

	mcps, err := s.store.GetMCPByIDs(ctx, sess.UserID, sess.SelectedMCPIDs)
	if err != nil {
		return plan, fmt.Errorf("load selected mcp servers: %w", err)
	}
	mcpConfigs := map[string]any{}
	for _, m := range mcps {
		if !m.Enabled {
			continue
		}
		secrets, err := decryptSecrets(s.cfg.SecretKey, m.Secrets.encrypted)
		if err != nil {
			return plan, apiErr(http.StatusInternalServerError, "secret_error", fmt.Sprintf("MCP「%s」的凭据无法解密，请重新保存配置", m.Name))
		}
		entry := map[string]any{
			"enabled":              true,
			"require_confirmation": m.RequireConfirmation,
			"timeout_sec":          m.TimeoutSec,
		}
		if m.Transport == "stdio" {
			if !s.cfg.AllowStdioMCP {
				continue
			}
			entry["transport"] = "stdio"
			entry["command"] = m.Command
			entry["args"] = m.Args
			if len(secrets.Env) > 0 {
				entry["env"] = secrets.Env
			}
		} else {
			entry["transport"] = "http"
			entry["url"] = m.URL
			if len(secrets.Headers) > 0 {
				entry["headers"] = secrets.Headers
			}
		}
		mcpConfigs[m.Slug] = entry
		plan.Runtime.MCP = append(plan.Runtime.MCP, RuntimeMCP{Slug: m.Slug, Name: m.Name, Status: "configured"})
	}

	plan.Env = map[string]string{}
	if s.cfg.LLM.APIKey != "" {
		plan.Env["MOTE_CLOUD_LLM_KEY"] = s.cfg.LLM.APIKey
	}

	plan.Config = map[string]any{
		"default_provider": "cloud",
		"show_thoughts":    true,
		"profiles": map[string]any{
			"cloud": s.cfg.LLM.ProfileConfig(),
		},
		"agent": map[string]any{
			"max_turns":                40,
			"turn_timeout_sec":         600,
			"compact_threshold":        100000,
			"max_tool_output_bytes":    30720,
			"max_parallel_tools":       4,
			"max_parallel_agents":      2,
			"max_output_continuations": 2,
		},
		"permissions": map[string]any{
			"mode":              "auto",
			"allow_private_net": false,
		},
		"sandbox": map[string]any{
			"mode":       "workspace-write",
			"require":    false,
			"no_network": false,
		},
		"web": map[string]any{
			"fetch_enabled":   true,
			"search_provider": "duckduckgo",
			"browser_enabled": false,
			"allowed_domains": []string{},
			"denied_domains":  []string{},
		},
		"plugins": map[string]any{"enabled": false},
		"server":  map[string]any{"enable_web_ui": false},
		"files": map[string]any{
			"max_upload_bytes":      s.cfg.MaxUploadBytes,
			"max_session_artifacts": s.cfg.MaxArtifacts,
		},
		"mcp_servers": mcpConfigs,
	}

	hashInput := struct {
		Config    map[string]any    `json:"config"`
		Skills    []SandboxSkill    `json:"skills"`
		SkillSeal []skillSeal       `json:"skill_seal"`
		Env       map[string]string `json:"env"`
		Upload    int64             `json:"max_upload_bytes"`
	}{
		Config: plan.Config, SkillSeal: seals, Env: plan.Env, Upload: s.cfg.MaxUploadBytes,
	}
	// Include skill package digests in the hash so content changes always restart the worker.
	for _, sk := range plan.Skills {
		hashInput.Skills = append(hashInput.Skills, SandboxSkill{Slug: sk.Slug, Files: sk.Files})
	}
	raw, err := json.Marshal(hashInput)
	if err != nil {
		return plan, err
	}
	sum := sha256.Sum256(raw)
	plan.Hash = hex.EncodeToString(sum[:])
	return plan, nil
}

func (s *Server) ensureSandbox(ctx context.Context, sess *Session, plan agentPlan, allowBusyCheck bool) (Session, error) {
	hasBinding := sess.SandboxURL != ""
	ready := hasBinding && s.workerReady(ctx, *sess)
	if ready && sess.ConfigHash == plan.Hash {
		_ = s.cache.CacheRoute(ctx, sess.ID, Route{SandboxID: sess.SandboxID, URL: sess.SandboxURL, ConfigHash: sess.ConfigHash}, 15*time.Minute)
		return *sess, nil
	}
	if ready && sess.ConfigHash != plan.Hash && allowBusyCheck {
		st, err := s.workerState(ctx, *sess, sess.ID)
		if err == nil && st.Busy {
			return *sess, apiErr(http.StatusConflict, "session_busy", "当前对话正在生成中，请停止或等待完成后再修改技能 / MCP 配置")
		}
	}
	ensureCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	inst, err := s.sandbox.Ensure(ensureCtx, SandboxSpec{
		Key: sandboxKeyForSession(sess.ID), ConfigHash: plan.Hash, Config: plan.Config,
		Skills: plan.Skills, Env: plan.Env, MaxUploadBytes: s.cfg.MaxUploadBytes,
	})
	if err != nil {
		s.logger.Error("sandbox ensure failed", "session_id", sess.ID, "error", err)
		return *sess, apiErr(http.StatusBadGateway, "sandbox_unavailable", "沙箱服务暂时不可用，请稍后重试")
	}
	now := s.now()
	if err := s.store.UpdateSessionSandbox(ctx, sess.ID, inst.ID, inst.BaseURL, inst.Token, plan.Hash, now); err != nil {
		return *sess, err
	}
	sess.SandboxID, sess.SandboxURL, sess.SandboxToken, sess.ConfigHash = inst.ID, inst.BaseURL, inst.Token, plan.Hash
	_ = s.cache.CacheRoute(ctx, sess.ID, Route{SandboxID: inst.ID, URL: inst.BaseURL, ConfigHash: plan.Hash}, 15*time.Minute)
	return *sess, nil
}

// resolveWorkerForRead returns a session with a live worker when the session
// already has a sandbox binding. Dead workers are restarted under the Redis lock.
// Sessions that never started a sandbox stay offline and are not provisioned.
func (s *Server) resolveWorkerForRead(ctx context.Context, sess Session) (Session, error) {
	if sess.SandboxURL == "" {
		return sess, nil
	}
	if route, err := s.cache.GetRoute(ctx, sess.ID); err == nil && route != nil && route.URL != "" {
		candidate := sess
		// The worker token always comes from MySQL: the route cache is only a locator
		// and may be stale right after another replica restarted the worker.
		candidate.SandboxID, candidate.SandboxURL = route.SandboxID, route.URL
		if s.workerReady(ctx, candidate) {
			return candidate, nil
		}
	}
	if s.workerReady(ctx, sess) {
		_ = s.cache.CacheRoute(ctx, sess.ID, Route{SandboxID: sess.SandboxID, URL: sess.SandboxURL, ConfigHash: sess.ConfigHash}, 15*time.Minute)
		return sess, nil
	}
	lock, err := s.cache.Lock(ctx, SessionLockKey(sess.ID), 60*time.Second, 15*time.Second)
	if err != nil {
		return sess, apiErr(http.StatusServiceUnavailable, "lock_timeout", "会话正忙，请稍后重试")
	}
	defer lock.Release()
	fresh, err := s.store.GetSession(ctx, sess.ID)
	if err != nil {
		return sess, err
	}
	if fresh.SandboxURL != "" && s.workerReady(ctx, fresh) {
		return fresh, nil
	}
	plan, err := s.buildAgentPlan(ctx, fresh)
	if err != nil {
		return fresh, err
	}
	// Reads must not silently destroy a worker that is still running an active turn.
	if fresh.SandboxURL != "" && s.workerReady(ctx, fresh) {
		return fresh, nil
	}
	updated, err := s.ensureSandbox(ctx, &fresh, plan, false)
	if err != nil {
		return fresh, err
	}
	if err := s.workerEnsureSession(ctx, updated, updated.ID, updated.Title); err != nil {
		s.logger.Warn("ensure worker session after restart", "session_id", updated.ID, "error", err)
	}
	return updated, nil
}

func (s *Server) workerMCPMap(ctx context.Context, sess Session) map[string]workerMCPStatus {
	out := map[string]workerMCPStatus{}
	statuses, err := s.workerMCPStatuses(ctx, sess)
	if err != nil {
		return out
	}
	for _, st := range statuses {
		out[st.Name] = st
	}
	return out
}

func (s *Server) buildRuntimeView(ctx context.Context, sess Session, plan agentPlan, online bool) SessionRuntime {
	rt := plan.Runtime
	if online && sess.SandboxURL != "" {
		statuses := s.workerMCPMap(ctx, sess)
		for i := range rt.MCP {
			if st, ok := statuses[rt.MCP[i].Slug]; ok {
				rt.MCP[i].Connected = st.Connected
				rt.MCP[i].ToolCount = st.ToolCount
				rt.MCP[i].Error = st.Error
				if st.Connected {
					rt.MCP[i].Status = "connected"
				} else {
					rt.MCP[i].Status = "error"
				}
			} else {
				rt.MCP[i].Status = "idle"
			}
		}
	}
	return rt
}

func (s *Server) runtimeSummary(ctx context.Context, sess Session, online bool) SessionRuntime {
	rt := SessionRuntime{Model: s.cfg.LLM.Model, Skills: []RuntimeSkill{}, MCP: []RuntimeMCP{}}
	rt.Skills = append(rt.Skills, builtinSkillCatalog...)
	if skills, err := s.store.GetSkillsByIDs(ctx, sess.UserID, sess.SelectedSkillIDs); err == nil {
		for _, sk := range skills {
			if !sk.Enabled {
				continue
			}
			rt.Skills = append(rt.Skills, RuntimeSkill{ID: sk.ID, Slug: sk.Slug, Name: sk.Name, Description: sk.Description, Source: "user"})
		}
	}
	statuses := map[string]workerMCPStatus{}
	if online && sess.SandboxURL != "" {
		statuses = s.workerMCPMap(ctx, sess)
	}
	if mcps, err := s.store.GetMCPByIDs(ctx, sess.UserID, sess.SelectedMCPIDs); err == nil {
		for _, m := range mcps {
			if !m.Enabled || (m.Transport == "stdio" && !s.cfg.AllowStdioMCP) {
				continue
			}
			entry := RuntimeMCP{Slug: m.Slug, Name: m.Name, Status: "idle"}
			if st, ok := statuses[m.Slug]; ok {
				entry.Connected = st.Connected
				entry.ToolCount = st.ToolCount
				entry.Error = st.Error
				if st.Connected {
					entry.Status = "connected"
				} else {
					entry.Status = "error"
				}
			}
			rt.MCP = append(rt.MCP, entry)
		}
	}
	return rt
}
