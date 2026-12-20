package cloud

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the runtime configuration of the stateless cloud control plane.
// Every value comes from the environment so the same image can run as many
// replicas behind a random load balancer.
type Config struct {
	Listen         string
	MySQLDSN       string
	RedisAddrs     []string
	RedisUsername  string
	RedisPassword  string
	CookieSecure   bool
	SessionTTL     time.Duration
	COS            COSConfig
	SandboxURL     string
	SandboxToken   string
	LLM            LLMConfig
	SecretKey      []byte
	MaxUploadBytes int64
	MaxArtifacts   int
	AllowStdioMCP  bool
	TempDir        string
	InstanceID     string
	DisableSignup  bool
	DemoMCPURL     string
}

// COSConfig configures Tencent COS native XML API access.
type COSConfig struct {
	SecretID     string
	SecretKey    string
	SessionToken string
	Region       string
	Bucket       string
	Endpoint     string // optional host, e.g. 127.0.0.1:19010 for a mock
	UseSSL       bool
}

// LLMConfig describes the model profile injected into every workspace worker.
type LLMConfig struct {
	Provider        string
	BaseURL         string
	Model           string
	APIKey          string
	RequiresAPIKey  bool
	MaxTokens       int
	ContextWindow   int
	ReasoningEffort string
}

// LoadConfig reads configuration from environment variables.
func LoadConfig() (Config, error) {
	cfg := Config{
		Listen:         envOr("MOTE_CLOUD_LISTEN", ":8080"),
		MySQLDSN:       strings.TrimSpace(os.Getenv("MYSQL_DSN")),
		RedisUsername:  strings.TrimSpace(os.Getenv("REDIS_USERNAME")),
		RedisPassword:  os.Getenv("REDIS_PASSWORD"),
		CookieSecure:   envBool("COOKIE_SECURE", true),
		SessionTTL:     envDuration("SESSION_TTL", 7*24*time.Hour),
		SandboxURL:     strings.TrimRight(strings.TrimSpace(os.Getenv("SANDBOX_URL")), "/"),
		SandboxToken:   os.Getenv("SANDBOX_TOKEN"),
		AllowStdioMCP:  envBool("ALLOW_STDIO_MCP", false),
		DisableSignup:  envBool("DISABLE_SIGNUP", false),
		DemoMCPURL:     strings.TrimSpace(os.Getenv("DEMO_MCP_URL")),
		MaxUploadBytes: envInt64("MAX_UPLOAD_BYTES", 50<<20),
		MaxArtifacts:   int(envInt64("MAX_SESSION_ARTIFACTS", 64)),
	}
	if cfg.MySQLDSN == "" {
		return Config{}, errors.New("MYSQL_DSN is required")
	}
	for _, addr := range strings.Split(os.Getenv("REDIS_ADDRS"), ",") {
		if addr = strings.TrimSpace(addr); addr != "" {
			cfg.RedisAddrs = append(cfg.RedisAddrs, addr)
		}
	}
	if len(cfg.RedisAddrs) == 0 {
		return Config{}, errors.New("REDIS_ADDRS is required (Redis Cluster nodes, comma separated)")
	}
	if cfg.SandboxURL == "" {
		return Config{}, errors.New("SANDBOX_URL is required")
	}
	if cfg.MaxUploadBytes < 1<<20 {
		cfg.MaxUploadBytes = 1 << 20
	}
	if cfg.MaxUploadBytes > 1<<30 {
		cfg.MaxUploadBytes = 1 << 30
	}
	if cfg.MaxArtifacts < 1 || cfg.MaxArtifacts > 512 {
		cfg.MaxArtifacts = 64
	}
	cfg.TempDir = envOr("MOTE_CLOUD_TMP", os.TempDir())
	cfg.COS = COSConfig{
		SecretID:     strings.TrimSpace(os.Getenv("COS_SECRET_ID")),
		SecretKey:    os.Getenv("COS_SECRET_KEY"),
		SessionToken: os.Getenv("COS_SESSION_TOKEN"),
		Region:       envOr("COS_REGION", "ap-guangzhou"),
		Bucket:       strings.TrimSpace(os.Getenv("COS_BUCKET")),
		Endpoint:     strings.TrimSpace(os.Getenv("COS_ENDPOINT")),
	}
	if cfg.COS.SecretID == "" || cfg.COS.SecretKey == "" || cfg.COS.Bucket == "" {
		return Config{}, errors.New("COS_SECRET_ID, COS_SECRET_KEY and COS_BUCKET are required")
	}
	if cfg.COS.Endpoint != "" {
		cfg.COS.UseSSL = envBool("COS_USE_SSL", strings.HasPrefix(strings.ToLower(cfg.COS.Endpoint), "https://"))
		cfg.COS.Endpoint = strings.TrimPrefix(strings.TrimPrefix(cfg.COS.Endpoint, "https://"), "http://")
		cfg.COS.Endpoint = strings.TrimRight(cfg.COS.Endpoint, "/")
	} else {
		cfg.COS.UseSSL = envBool("COS_USE_SSL", true)
	}
	cfg.LLM = loadLLMConfig()
	secret := os.Getenv("MOTE_CLOUD_SECRET_KEY")
	if strings.TrimSpace(secret) == "" {
		return Config{}, errors.New("MOTE_CLOUD_SECRET_KEY is required and must be identical on every replica")
	}
	sum := sha256.Sum256([]byte(secret))
	cfg.SecretKey = sum[:]
	cfg.InstanceID = strings.TrimSpace(os.Getenv("INSTANCE_ID"))
	if cfg.InstanceID == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "mote-cloud"
		}
		cfg.InstanceID = host + "-" + randomHex(3)
	}
	return cfg, nil
}

func loadLLMConfig() LLMConfig {
	provider := strings.ToLower(envOr("LLM_PROVIDER", "deepseek"))
	llm := LLMConfig{
		Provider:        provider,
		BaseURL:         strings.TrimRight(strings.TrimSpace(os.Getenv("LLM_BASE_URL")), "/"),
		Model:           strings.TrimSpace(os.Getenv("LLM_MODEL")),
		APIKey:          os.Getenv("LLM_API_KEY"),
		ReasoningEffort: strings.TrimSpace(os.Getenv("LLM_REASONING_EFFORT")),
	}
	defaults := map[string][3]any{
		"deepseek":  {"https://api.deepseek.com/v1", "deepseek-flash", 65536},
		"openai":    {"https://api.openai.com/v1", "gpt-4.1", 32768},
		"anthropic": {"https://api.anthropic.com", "claude-sonnet-4-20250514", 32768},
	}
	if d, ok := defaults[provider]; ok {
		if llm.BaseURL == "" {
			llm.BaseURL = d[0].(string)
		}
		if llm.Model == "" {
			llm.Model = d[1].(string)
		}
		llm.MaxTokens = d[2].(int)
	} else {
		// Any unknown name behaves as an OpenAI-compatible endpoint.
		llm.Provider = "openai"
		llm.MaxTokens = 32768
	}
	if v := strings.TrimSpace(os.Getenv("LLM_MAX_TOKENS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			llm.MaxTokens = n
		}
	}
	llm.ContextWindow = int(envInt64("LLM_CONTEXT_WINDOW", 128000))
	llm.RequiresAPIKey = envBool("LLM_REQUIRES_API_KEY", true)
	return llm
}

// ProfileConfig renders the Mote provider profile injected into workspace configs.
func (l LLMConfig) ProfileConfig() map[string]any {
	profile := map[string]any{
		"provider":       l.Provider,
		"base_url":       l.BaseURL,
		"model":          l.Model,
		"api_key_env":    "MOTE_CLOUD_LLM_KEY",
		"max_tokens":     l.MaxTokens,
		"context_window": l.ContextWindow,
	}
	if l.ReasoningEffort != "" {
		profile["reasoning_effort"] = l.ReasoningEffort
	}
	if !l.RequiresAPIKey {
		profile["requires_api_key"] = false
	}
	return profile
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "" {
		return fallback
	}
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func envInt64(key string, fallback int64) int64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

func envDuration(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
