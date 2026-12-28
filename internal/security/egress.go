package security

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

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

var (
	thisNetPrefix    = netip.MustParsePrefix("0.0.0.0/8")
	cgnatPrefix      = netip.MustParsePrefix("100.64.0.0/10")
	ietfProtoPrefix  = netip.MustParsePrefix("192.0.0.0/24")
	benchPrefix      = netip.MustParsePrefix("198.18.0.0/15")
	reservedPrefix   = netip.MustParsePrefix("240.0.0.0/4")
	nat64Prefix      = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalPrefix = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFourPrefix  = netip.MustParsePrefix("2002::/16")
)

// IsBlockedIP reports whether ip belongs to loopback, private, link-local,
// multicast, unspecified/0.0.0.0/8, CGNAT, reserved, NAT64, or 6to4 ranges.
func IsBlockedIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		return thisNetPrefix.Contains(addr) || cgnatPrefix.Contains(addr) ||
			ietfProtoPrefix.Contains(addr) || benchPrefix.Contains(addr) || reservedPrefix.Contains(addr)
	}
	if nat64Prefix.Contains(addr) || nat64LocalPrefix.Contains(addr) {
		raw := addr.As16()
		embedded := netip.AddrFrom4([4]byte(raw[12:16]))
		return IsBlockedIP(embedded.AsSlice())
	}
	if sixToFourPrefix.Contains(addr) {
		raw := addr.As16()
		embedded := netip.AddrFrom4([4]byte(raw[2:6]))
		return IsBlockedIP(embedded.AsSlice())
	}
	return false
}

// NewSafeTransport constructs an *http.Transport that resolves DNS per dial and
// rejects private, loopback, link-local, and transition IPs unless allowPrivate
// (or allowLoopback for literal loopback IPs) is enabled.
func NewSafeTransport(allowPrivate, allowLoopback bool, policy *EgressPolicy) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if policy != nil {
				if err := policy.CheckHost(host); err != nil {
					return nil, err
				}
			}
			if allowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %q", host)
			}
			for _, ipAddr := range ips {
				if allowLoopback && ipAddr.IP.IsLoopback() && (strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil) {
					continue
				}
				if IsBlockedIP(ipAddr.IP) {
					return nil, fmt.Errorf("blocked connection to non-public IP %s for host %q", ipAddr.IP, host)
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       60 * time.Second,
	}
}
