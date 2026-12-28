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

var openToken = regexp.MustCompile(`sk-[a-zA-Z0-9_-]*$|AKIA[A-Z0-9]{0,15}$|gh[pousr]_[A-Za-z0-9]*$|github_pat_[a-zA-Z0-9_]*$|(?i:bearer)\s+[A-Za-z0-9._~+/-]*=*$|(?i)(?:https?|socks5h?)://(?:[^:/\s@]*|[^:/\s@]+:[^/\s@]*)$`)
var tokenStarts = []string{"sk-", "AKIA", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "bearer", "-----BEGIN ", "http://", "https://", "socks5://", "socks5h://"}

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
		fold := prefix == "bearer" || strings.HasPrefix(prefix, "http") || strings.HasPrefix(prefix, "socks5")
		hold(prefix, fold)
	}
	s.redactor.mu.RLock()
	for _, key := range s.redactor.secrets {
		hold(key, false)
	}
	s.redactor.mu.RUnlock()
	if cut < len(raw) {
		// Never cut through an already complete match. Lowering the cut can move
		// it into an earlier match, so repeat until no match straddles it.
		for {
			changed := false
			for _, pattern := range secretPatterns {
				for _, loc := range pattern.re.FindAllStringIndex(raw, -1) {
					if loc[0] < cut && cut < loc[1] {
						cut = loc[0]
						changed = true
					}
				}
			}
			s.redactor.mu.RLock()
			for _, key := range s.redactor.secrets {
				if key == "" {
					continue
				}
				for cut > 0 {
					lo := max(0, cut-len(key)+1)
					hi := min(len(raw), cut+len(key)-1)
					if hi-lo < len(key) {
						break
					}
					off := strings.Index(raw[lo:hi], key)
					if off < 0 {
						break
					}
					start := lo + off
					if start >= cut {
						break
					}
					cut = start
					changed = true
				}
			}
			s.redactor.mu.RUnlock()
			if !changed {
				break
			}
		}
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
