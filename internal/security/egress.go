package security

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/config"
)

// EgressPolicy restricts outbound HTTP(S) hosts for web tools. Deny rules take
// precedence over the allowlist. An empty allowlist permits every host that is
// not denied; a non-empty allowlist permits only matching hosts.
type EgressPolicy struct {
	allow   []string
	deny    []string
	denyAll bool
}

// DenyAllEgress returns a fail-closed policy used when configuration is invalid.
func DenyAllEgress() *EgressPolicy { return &EgressPolicy{denyAll: true} }

// NewEgressPolicy validates and compiles domain rules.
func NewEgressPolicy(allow, deny []string) (*EgressPolicy, error) {
	p := &EgressPolicy{}
	for _, raw := range allow {
		rule, err := config.NormalizeDomainRule(raw)
		if err != nil {
			return nil, fmt.Errorf("egress allowlist: %w", err)
		}
		if !slices.Contains(p.allow, rule) {
			p.allow = append(p.allow, rule)
		}
	}
	for _, raw := range deny {
		rule, err := config.NormalizeDomainRule(raw)
		if err != nil {
			return nil, fmt.Errorf("egress denylist: %w", err)
		}
		if !slices.Contains(p.deny, rule) {
			p.deny = append(p.deny, rule)
		}
	}
	return p, nil
}

// AllowedDomains returns the normalized allowlist for passing to external
// browser guards. An empty result means no allowlist is configured.
func (p *EgressPolicy) AllowedDomains() []string {
	if p == nil || p.denyAll {
		return nil
	}
	return append([]string(nil), p.allow...)
}

// CheckURL validates the scheme, rejects embedded credentials, and applies host rules.
func (p *EgressPolicy) CheckURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q (only http/https allowed)", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("URL credentials are not allowed")
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("URL missing host")
	}
	if err := p.CheckHost(host); err != nil {
		return nil, err
	}
	return u, nil
}

// CheckHost applies allow and deny rules to a hostname or host:port.
func (p *EgressPolicy) CheckHost(hostport string) error {
	if p == nil {
		return nil
	}
	host := normalizeHost(hostport)
	if host == "" {
		return fmt.Errorf("empty egress host")
	}
	if p.denyAll {
		return fmt.Errorf("blocked by egress policy: invalid configuration")
	}
	for _, rule := range p.deny {
		if domainMatches(rule, host) {
			return fmt.Errorf("blocked by egress deny rule %q", rule)
		}
	}
	if len(p.allow) == 0 {
		return nil
	}
	for _, rule := range p.allow {
		if domainMatches(rule, host) {
			return nil
		}
	}
	return fmt.Errorf("host %q is not in the egress allowlist", host)
}

func normalizeHost(hostport string) string {
	hostport = strings.TrimSpace(strings.ToLower(hostport))
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		hostport = host
	}
	hostport = strings.TrimPrefix(hostport, "[")
	hostport = strings.TrimSuffix(hostport, "]")
	return strings.TrimSuffix(hostport, ".")
}

func domainMatches(rule, host string) bool {
	if base, ok := strings.CutPrefix(rule, "*."); ok {
		return host == base || strings.HasSuffix(host, "."+base)
	}
	return host == rule
}
