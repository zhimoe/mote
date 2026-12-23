package security

import (
	"regexp"
	"strings"
)

// Stream keeps only the suffix that might still grow into a credential.
// Use a separate instance for each independent output channel.
type Stream struct {
	redactor   *Redactor
	pending    string
	suppressed bool
}

func (r *Redactor) Stream() *Stream { return &Stream{redactor: r} }

var openToken = regexp.MustCompile(`sk-[a-zA-Z0-9_-]*$|AKIA[A-Z0-9]{0,15}$|gh[pousr]_[A-Za-z0-9]*$|github_pat_[a-zA-Z0-9_]*$|(?i:bearer)\s+[A-Za-z0-9._~+/-]*=*$`)
var tokenStarts = []string{"sk-", "AKIA", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "bearer", "-----BEGIN "}

func (s *Stream) Push(chunk string) string {
	if chunk == "" || s.suppressed {
		return ""
	}
	if s.redactor == nil {
		return chunk
	}
	raw := s.pending + chunk
	cut := len(raw)
	if loc := openToken.FindStringIndex(raw); loc != nil {
		cut = loc[0]
	}
	if i := strings.LastIndex(raw, "-----BEGIN "); i >= 0 {
		tail := raw[i:]
		hdrLine, _, hasNL := strings.Cut(tail, "\n")
		if !hasNL {
			if _, afterBegin, ok := strings.Cut(hdrLine, "-----BEGIN "); ok && (!strings.Contains(afterBegin, "-----") || strings.Contains(hdrLine, "PRIVATE KEY")) {
				cut = min(cut, i)
			}
		} else if strings.Contains(hdrLine, "PRIVATE KEY-----") {
			endIdx := strings.LastIndex(tail, "-----END ")
			if endIdx < 0 || !strings.Contains(tail[endIdx:], "PRIVATE KEY-----") {
				cut = min(cut, i)
			}
		}
	}
	// Only test prefixes ending at the right edge, including partial configured secrets.
	hold := func(key string, fold bool) {
		for n := min(len(raw), len(key)); n > 0; n-- {
			tail := raw[len(raw)-n:]
			if tail == key[:n] || fold && strings.EqualFold(tail, key[:n]) {
				cut = min(cut, len(raw)-n)
				break
			}
		}
	}
	for _, prefix := range tokenStarts {
		hold(prefix, prefix == "bearer")
	}
	s.redactor.mu.RLock()
	for _, key := range s.redactor.secrets {
		hold(key, false)
	}
	s.redactor.mu.RUnlock()
	if cut < len(raw) {
		// Never cut through an already complete match.
		for _, pattern := range secretPatterns {
			for _, loc := range pattern.re.FindAllStringIndex(raw, -1) {
				if loc[0] < cut && cut < loc[1] {
					cut = loc[0]
				}
			}
		}
		s.redactor.mu.RLock()
		for _, key := range s.redactor.secrets {
			if i := strings.LastIndex(raw, key); i >= 0 && i < cut && i+len(key) > cut {
				cut = i
			}
		}
		s.redactor.mu.RUnlock()
	}
	out, _ := s.redactor.RedactString(raw[:cut])
	s.pending = raw[cut:]
	// A malformed or arbitrarily long credential must not force unbounded buffering.
	if len(s.pending) > 16384 {
		s.suppressed = true
		s.pending = ""
		out += "[REDACTED]"
	}
	return out
}

func (s *Stream) Flush() string {
	if s.pending == "" {
		return ""
	}
	out, _ := s.redactor.RedactString(s.pending)
	s.pending = ""
	return out
}
