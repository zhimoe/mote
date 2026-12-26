package security

import (
	"regexp"
	"slices"
	"strings"
	"sync"
)

type secretPattern struct {
	re          *regexp.Regexp
	replacement string
}

var secretPatterns = []secretPattern{
	{re: regexp.MustCompile(`sk-ant-[A-Za-z0-9\-_]{16,}`), replacement: "[REDACTED]"},
	{re: regexp.MustCompile(`sk-[A-Za-z0-9\-_]{20,}`), replacement: "[REDACTED]"},
	{re: regexp.MustCompile(`AKIA[0-9A-Z]{16}`), replacement: "[REDACTED]"},
	{re: regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`), replacement: "[REDACTED]"},
	{re: regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`), replacement: "[REDACTED]"},
	{re: regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9\-._~+/]+=*`), replacement: "${1}[REDACTED]"},
	{re: regexp.MustCompile(`(?i)((?:https?|socks5h?)://[^:/\s@]+:)([^/\s@]+)(@)`), replacement: "${1}[REDACTED]${3}"},
	{re: regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), replacement: "[REDACTED]"},
}

// Redactor scrubs known secret values and common credential patterns from text and maps.
type Redactor struct {
	mu      sync.RWMutex
	secrets []string
}

func NewRedactor(secrets ...string) *Redactor {
	r := &Redactor{}
	r.AddSecrets(secrets...)
	return r
}

func (r *Redactor) AddSecrets(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range values {
		v = strings.TrimSpace(v)
		if len(v) >= 8 && !slices.Contains(r.secrets, v) {
			r.secrets = append(r.secrets, v)
		}
	}
}

// RedactString replaces secrets with [REDACTED] and returns whether any redaction occurred.
func (r *Redactor) RedactString(s string) (string, bool) {
	if s == "" {
		return s, false
	}
	orig := s
	r.mu.RLock()
	for _, sec := range r.secrets {
		if strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	r.mu.RUnlock()

	for _, pat := range secretPatterns {
		s = pat.re.ReplaceAllString(s, pat.replacement)
	}
	return s, s != orig
}

// RedactMap recursively scrubs string values in a map.
func (r *Redactor) RedactMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = r.redactValue(v)
	}
	return out
}

func (r *Redactor) redactValue(v any) any {
	switch val := v.(type) {
	case string:
		text, _ := r.RedactString(val)
		return text
	case map[string]any:
		return r.RedactMap(val)
	case []map[string]any:
		out := make([]map[string]any, len(val))
		for i, x := range val {
			out[i] = r.RedactMap(x)
		}
		return out
	case []any:
		out := slices.Clone(val)
		for i, x := range val {
			out[i] = r.redactValue(x)
		}
		return out
	case []string:
		out := slices.Clone(val)
		for i, x := range val {
			out[i], _ = r.RedactString(x)
		}
		return out
	default:
		return v
	}
}

var untrustedCloseTagRe = regexp.MustCompile(`(?i)</(\s*untrusted-data)`)

var untrustedSourceReplacer = strings.NewReplacer(`"`, "", "<", "", ">", "", "\r", "", "\n", "")

// FrameUntrusted wraps external tool/web/MCP/plugin outputs to mitigate indirect prompt injection.
// Any closing </untrusted-data sequence inside content is case-insensitively escaped so external
// payloads cannot break out of taint framing.
func FrameUntrusted(source, content string) string {
	escaped := untrustedCloseTagRe.ReplaceAllString(content, "&lt;/$1")
	return `<untrusted-data source="` + untrustedSourceReplacer.Replace(source) + "\">\n" + escaped + "\n</untrusted-data>"
}

// StripUntrustedFrame removes an outer <untrusted-data> wrapper when an already-tainted
// container (such as codemode) needs raw structured output from an inner tool call.
func StripUntrustedFrame(content string) string {
	if !strings.HasPrefix(content, "<untrusted-data ") || !strings.HasSuffix(content, "\n</untrusted-data>") {
		return content
	}
	if idx := strings.Index(content, ">\n"); idx > 0 {
		return strings.TrimSuffix(content[idx+2:], "\n</untrusted-data>")
	}
	return content
}
