package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
	"golang.org/x/net/html"
)

// ValidateURL blocks non-HTTP(S) schemes and private/loopback/metadata IPs unless allowPrivate is true.
func ValidateURL(rawURL string, allowPrivate bool) (*url.URL, error) {
	return ValidateURLWithPolicy(rawURL, allowPrivate, nil)
}

// ValidateURLWithPolicy applies the configured egress host rules and the
// private-network boundary before a request is sent.
func ValidateURLWithPolicy(rawURL string, allowPrivate bool, policy *security.EgressPolicy) (*url.URL, error) {
	u, err := policy.CheckURL(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	if !allowPrivate {
		if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".local") {
			return nil, fmt.Errorf("blocked private host %q", host)
		}
		if ip := net.ParseIP(host); ip != nil && isBlockedIP(ip) {
			return nil, fmt.Errorf("blocked private/loopback IP %s", ip.String())
		}
	}
	return u, nil
}

func isBlockedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func newSafeHTTPClient(timeout time.Duration, allowPrivate bool, policy *security.EgressPolicy) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if err := policy.CheckHost(host); err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ipAddr := range ips {
				if !allowPrivate && isBlockedIP(ipAddr.IP) {
					return nil, fmt.Errorf("SSRF protection: blocked dial to private IP %s (%s)", ipAddr.IP, host)
				}
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if err == nil {
					return conn, nil
				}
			}
			return nil, fmt.Errorf("failed to connect to %s", addr)
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			_, err := ValidateURLWithPolicy(req.URL.String(), allowPrivate, policy)
			return err
		},
	}
}

// Register registers web_fetch and web_search tools.
func Register(reg *tools.Registry, cfg config.WebToolsConfig, allowPrivate bool) {
	policy, err := security.NewEgressPolicy(cfg.AllowedDomains, cfg.DeniedDomains)
	if err != nil {
		policy = security.DenyAllEgress()
	}
	if cfg.FetchEnabled {
		maxBytes := cfg.FetchMaxBytes
		if maxBytes <= 0 {
			maxBytes = 1 << 20
		}
		timeout := time.Duration(cmp.Or(cfg.FetchTimeoutSec, 30)) * time.Second
		client := newSafeHTTPClient(timeout, allowPrivate, policy)

		reg.MustRegister(&tools.FuncTool{
			ToolName:      "web_fetch",
			PromptSnippet: "Fetch a web page and extract readable text", PromptGuidelines: []string{"Use web_fetch to read a known URL; use web_search first to discover URLs."},
			ToolDesc: "Fetch an HTTP/HTTPS web page and extract clean readable text (SSRF protected).",
			ToolParams: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url": map[string]any{"type": "string", "description": "HTTP or HTTPS URL to fetch"},
				},
				"required": []string{"url"},
			},
			Risk:      protocol.RiskRead,
			Parallel:  true,
			IsTainted: true,
			IsEgress:  true,
			ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
				rawURL, _ := args["url"].(string)
				if _, err := ValidateURLWithPolicy(rawURL, allowPrivate, policy); err != nil {
					return "", err
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
				if err != nil {
					return "", err
				}
				req.Header.Set("User-Agent", "mote-agent/2.0")
				resp, err := client.Do(req)
				if err != nil {
					return "", err
				}
				body, err := responseBody(resp, maxBytes)
				if err != nil {
					return "", err
				}
				ct := strings.ToLower(resp.Header.Get("Content-Type"))
				text := string(body)
				if strings.Contains(ct, "text/html") || strings.Contains(strings.ToLower(text[:min(256, len(text))]), "<html") {
					text = htmlToText(body)
				}
				text = strings.ToValidUTF8(text, "\uFFFD")
				return fmt.Sprintf("URL: %s (HTTP %d)\n\n%s", resp.Request.URL.String(), resp.StatusCode, text), nil
			},
		})
	}

	provider := cmp.Or(cfg.SearchProvider, "duckduckgo")
	searchClient := newSafeHTTPClient(20*time.Second, allowPrivate, policy)
	reg.MustRegister(&tools.FuncTool{
		ToolName:      "web_search",
		PromptSnippet: "Search the web for matching results", PromptGuidelines: []string{"Use web_search when you need current information; cite the URLs you rely on."},
		ToolDesc: "Search the web using the configured search provider (DuckDuckGo, Tavily, Brave, or SearXNG).",
		ToolParams: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Search query"},
				"limit": map[string]any{"type": "integer", "description": "Max results (default 5)"},
			},
			"required": []string{"query"},
		},
		Risk:      protocol.RiskRead,
		Parallel:  true,
		IsTainted: true,
		IsEgress:  true,
		ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
			q, _ := args["query"].(string)
			if strings.TrimSpace(q) == "" {
				return "", fmt.Errorf("query is required")
			}
			limit := 5
			if f, ok := args["limit"].(float64); ok && f > 0 {
				limit = int(f)
			}
			switch strings.ToLower(provider) {
			case "tavily":
				return searchTavily(ctx, searchClient, os.Getenv(cmp.Or(cfg.SearchKeyEnv, "TAVILY_API_KEY")), q, limit)
			case "brave":
				return searchBrave(ctx, searchClient, os.Getenv(cmp.Or(cfg.SearchKeyEnv, "BRAVE_API_KEY")), q, limit)
			case "searxng":
				return searchSearXNG(ctx, searchClient, cfg.SearchURL, q, limit)
			default:
				return searchDuckDuckGo(ctx, searchClient, q, limit)
			}
		},
	})
}

func searchTavily(ctx context.Context, client *http.Client, apiKey, q string, limit int) (string, error) {
	if apiKey == "" {
		return "", fmt.Errorf("missing TAVILY_API_KEY")
	}
	payload, err := json.Marshal(map[string]any{"api_key": apiKey, "query": q, "max_results": limit})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	body, err := responseBody(resp, 512*1024)
	if err != nil {
		return "", err
	}
	var parsed struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode search response: %w", err)
	}
	var b strings.Builder
	for i, r := range parsed.Results {
		fmt.Fprintf(&b, "%d. %s\n   %s\n   %s\n\n", i+1, r.Title, r.URL, r.Content)
	}
	return b.String(), nil
}

func searchBrave(ctx context.Context, client *http.Client, apiKey, q string, limit int) (string, error) {
	if apiKey == "" {
		return "", fmt.Errorf("missing BRAVE_API_KEY")
	}
	u := "https://api.search.brave.com/res/v1/web/search?q=" + url.QueryEscape(q) + fmt.Sprintf("&count=%d", limit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Subscription-Token", apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	body, err := responseBody(resp, 512*1024)
	if err != nil {
		return "", err
	}
	var parsed struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode search response: %w", err)
	}
	var b strings.Builder
	for i, r := range parsed.Web.Results {
		fmt.Fprintf(&b, "%d. %s\n   %s\n   %s\n\n", i+1, r.Title, r.URL, r.Description)
	}
	return b.String(), nil
}

func searchSearXNG(ctx context.Context, client *http.Client, baseURL, q string, limit int) (string, error) {
	if baseURL == "" {
		return "", fmt.Errorf("searxng requires web.search_url")
	}
	u := strings.TrimRight(baseURL, "/") + "/search?format=json&q=" + url.QueryEscape(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	body, err := responseBody(resp, 512*1024)
	if err != nil {
		return "", err
	}
	var parsed struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode search response: %w", err)
	}
	var b strings.Builder
	for i, r := range parsed.Results {
		if i >= limit {
			break
		}
		fmt.Fprintf(&b, "%d. %s\n   %s\n   %s\n\n", i+1, r.Title, r.URL, r.Content)
	}
	return b.String(), nil
}

var ddgLinkRe = regexp.MustCompile(`<a[^>]+class="result__a"[^>]+href="([^"]+)"[^>]*>(.*?)</a>`)

func searchDuckDuckGo(ctx context.Context, client *http.Client, q string, limit int) (string, error) {
	u := "https://html.duckduckgo.com/html/?q=" + url.QueryEscape(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; mote/2.0)")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	body, err := responseBody(resp, 512*1024)
	if err != nil {
		return "", err
	}
	matches := ddgLinkRe.FindAllStringSubmatch(string(body), limit)
	if len(matches) == 0 {
		return htmlToText(body), nil
	}
	var b strings.Builder
	for i, m := range matches {
		title := htmlToText([]byte(m[2]))
		fmt.Fprintf(&b, "%d. %s\n   %s\n\n", i+1, strings.TrimSpace(title), m[1])
	}
	return b.String(), nil
}

func htmlToText(data []byte) string {
	doc, err := html.Parse(bytes.NewReader(data))
	if err != nil {
		return string(data)
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "script", "style", "noscript", "svg":
				return
			case "p", "div", "br", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6":
				b.WriteByte('\n')
			}
		}
		if n.Type == html.TextNode {
			if t := strings.TrimSpace(n.Data); t != "" {
				b.WriteString(t)
				b.WriteByte(' ')
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	lines := strings.Split(b.String(), "\n")
	var clean []string
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			clean = append(clean, t)
		}
	}
	return strings.Join(clean, "\n")
}

func responseBody(resp *http.Response, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	closeErr := resp.Body.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return body, nil
}
