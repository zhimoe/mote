package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/tools"
	"golang.org/x/net/html"
)

// ValidateURLWithPolicy applies the configured egress host rules and the
// private-network boundary before a request is sent.
func ValidateURLWithPolicy(rawURL string, allowPrivate bool, policy *security.EgressPolicy) (*url.URL, error) {
	u, err := policy.CheckURL(rawURL)
	if err != nil {
		return nil, err
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if !allowPrivate {
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
			return nil, fmt.Errorf("blocked private host %q", u.Hostname())
		}
		if ip := net.ParseIP(host); ip != nil {
			if isBlockedIP(ip) {
				return nil, fmt.Errorf("blocked private/loopback IP %s", ip.String())
			}
		} else if isNonCanonicalIPv4(host) {
			return nil, fmt.Errorf("blocked non-canonical IP host %q", u.Hostname())
		}
	}
	return u, nil
}

// ResolveAndValidateURL validates rawURL against policy and resolves DNS when
// allowPrivate is false so browser/external callers cannot bypass SSRF guards
// via DNS records pointing to private or metadata IP addresses.
func ResolveAndValidateURL(ctx context.Context, rawURL string, allowPrivate bool, policy *security.EgressPolicy) (*url.URL, error) {
	u, err := ValidateURLWithPolicy(rawURL, allowPrivate, policy)
	if err != nil || allowPrivate {
		return u, err
	}
	host := strings.TrimSuffix(strings.TrimSpace(u.Hostname()), ".")
	if net.ParseIP(host) != nil {
		return u, nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve host %q: %w", host, err)
	}
	for _, ipAddr := range ips {
		if isBlockedIP(ipAddr.IP) {
			return nil, fmt.Errorf("SSRF protection: host %q resolves to blocked IP %s", host, ipAddr.IP)
		}
	}
	return u, nil
}

func isNonCanonicalIPv4(host string) bool {
	if host == "" {
		return false
	}
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		if strings.HasPrefix(p, "0x") || strings.HasPrefix(p, "0X") {
			if len(p) <= 2 {
				return false
			}
			for _, r := range p[2:] {
				if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
					return false
				}
			}
			continue
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	ietfProtoPrefix = netip.MustParsePrefix("192.0.0.0/24")
	benchPrefix     = netip.MustParsePrefix("198.18.0.0/15")
	reservedPrefix  = netip.MustParsePrefix("240.0.0.0/4")
	nat64Prefix     = netip.MustParsePrefix("64:ff9b::/96")
)

func isBlockedIP(ip net.IP) bool {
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
		return cgnatPrefix.Contains(addr) || ietfProtoPrefix.Contains(addr) ||
			benchPrefix.Contains(addr) || reservedPrefix.Contains(addr)
	}
	if nat64Prefix.Contains(addr) {
		raw := addr.As16()
		embedded := netip.AddrFrom4([4]byte(raw[12:16]))
		return isBlockedIP(embedded.AsSlice())
	}
	return false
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
		cache := newFetchCache(60*time.Second, 16)

		reg.MustRegister(&tools.FuncTool{
			ToolName:      "web_fetch",
			PromptSnippet: "Fetch one or more HTTP(S) URLs with structured JSON selection and caching",
			PromptGuidelines: []string{
				"Use web_fetch to read known URLs; pass urls (array) ONLY for fallback mirrors of one query (returns the first matching response and cancels the rest). To fetch multiple independent URLs, issue parallel web_fetch tool calls in one turn.",
				"Use select (e.g. data[0:5], a,b, items[0:5].[a,b], or items[0:5].{alias:path}) to extract JSON fields cleanly without re-fetching.",
			},
			ToolDesc: "Fetch an HTTP/HTTPS URL (or race fallback mirror URLs for a single query via `urls`, returning the first matching 2xx response and cancelling the rest; to read multiple independent URLs, issue parallel web_fetch calls in one turn). Auto-detects Content-Type (JSON, HTML, XML, plain text) when response_type is omitted. Supports structured JSON extraction via select: dot paths ('data.title'), indices/slices ('items[0:5]'), comma-separated fields ('a,b'), bracket field lists ('items[0:5].[a,b]'), and aliased projections ('items[0:5].{name:title,link:url}'). Same-turn response caching enables follow-up extraction without re-fetching.",
			ToolParams: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url":           map[string]any{"type": "string", "description": "HTTP or HTTPS URL to fetch"},
					"urls":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional fallback mirror URLs for ONE query raced concurrently (returns the first matching 2xx response and cancels the rest; use parallel web_fetch calls for multiple independent URLs)"},
					"response_type": map[string]any{"type": "string", "enum": []string{"auto", "json", "text", "html"}, "description": "Expected response handling (default auto: detects JSON/HTML/XML/text from Content-Type)"},
					"select":        map[string]any{"type": "string", "description": "Optional JSON selector: dot paths ('data.title'), indices/slices ('items[0:5]'), comma-separated fields ('a,b'), bracket lists ('items[0:5].[a,b]'), or aliased object projections ('items[0:5].{alias:path}')"},
					"timeout_ms":    map[string]any{"type": "integer", "description": "Optional request timeout in milliseconds (1000-60000)"},
					"offset":        map[string]any{"type": "integer", "minimum": 0, "description": "Skip this many Unicode characters of extracted text before returning a page"},
					"find":          map[string]any{"type": "string", "description": "Case-insensitive text to locate in extracted content after offset"},
					"max_chars":     map[string]any{"type": "integer", "description": "Maximum characters to return (default 20000, max 200000)"},
				},
			},
			Risk:      protocol.RiskRead,
			Parallel:  true,
			IsTainted: true,
			IsEgress:  true,
			ExecuteFn: func(ctx context.Context, args map[string]any) (string, error) {
				candidates := collectFetchURLs(args)
				if len(candidates) == 0 {
					return "", fmt.Errorf("url or urls is required")
				}
				responseType, _ := args["response_type"].(string)
				responseType = cmp.Or(strings.ToLower(strings.TrimSpace(responseType)), "auto")
				selectExpr, _ := args["select"].(string)
				selectExpr = strings.TrimSpace(selectExpr)
				maxChars := 20000
				if f, ok := args["max_chars"].(float64); ok && f > 0 {
					maxChars = min(max(int(f), 500), 200000)
				}
				reqCtx := ctx
				var cancel context.CancelFunc
				if f, ok := args["timeout_ms"].(float64); ok && f > 0 {
					d := time.Duration(min(max(int(f), 1000), 60000)) * time.Millisecond
					reqCtx, cancel = context.WithTimeout(ctx, d)
					defer cancel()
				}
				res, err := fetchFirstValid(reqCtx, client, cache, candidates, maxBytes, allowPrivate, policy, responseType, selectExpr)
				if err != nil {
					return "", err
				}
				offset, _ := args["offset"].(float64)
				find, _ := args["find"].(string)
				if offset < 0 || offset > float64(maxBytes) {
					return "", errors.New("invalid text offset")
				}
				return formatFetchPage(res, responseType, selectExpr, maxChars, int(offset), find)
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
		// web_search only contacts the user-configured search provider rather than
		// arbitrary attacker-chosen URLs, so keep it tainted without triggering
		// taint_reapproval prompts on follow-up or parallel searches.
		IsEgress: false,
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
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("HTTP %d from %s [hint: source requires authentication or denied access; try another legitimate public source instead of retrying unchanged]", resp.StatusCode, resp.Request.URL.String())
	}
	if resp.StatusCode == http.StatusNotFound {
		reqURL := resp.Request.URL.String()
		if isGitHubReleasesAPI(reqURL) {
			return nil, fmt.Errorf("HTTP 404 from %s [hint: repository may tag releases without publishing GitHub Releases; check /tags or releases.atom]", reqURL)
		}
		return nil, fmt.Errorf("HTTP 404 from %s", reqURL)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return body, nil
}

type fetchedResource struct {
	URL         string
	Status      int
	ContentType string
	Body        []byte
	FetchedAt   time.Time
	CacheHit    bool
}

type fetchCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	maxSize int
	entries map[string]fetchedResource
}

func newFetchCache(ttl time.Duration, maxSize int) *fetchCache {
	return &fetchCache{
		ttl:     ttl,
		maxSize: maxSize,
		entries: make(map[string]fetchedResource),
	}
}

func (c *fetchCache) get(rawURL string) (fetchedResource, bool) {
	if c == nil {
		return fetchedResource{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[rawURL]
	if !ok {
		return fetchedResource{}, false
	}
	if time.Since(entry.FetchedAt) > c.ttl {
		delete(c.entries, rawURL)
		return fetchedResource{}, false
	}
	return entry, true
}

func (c *fetchCache) put(rawURL string, res fetchedResource) {
	if c == nil || len(res.Body) > 2<<20 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.maxSize {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range c.entries {
			if oldestKey == "" || v.FetchedAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.FetchedAt
			}
		}
		if oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[rawURL] = res
}

func collectFetchURLs(args map[string]any) []string {
	var urls []string
	if raw, ok := args["url"].(string); ok {
		if u := strings.TrimSpace(raw); u != "" {
			urls = append(urls, u)
		}
	}
	if rawList, ok := args["urls"].([]any); ok {
		for _, item := range rawList {
			if s, ok := item.(string); ok {
				if u := strings.TrimSpace(s); u != "" {
					urls = append(urls, u)
				}
			}
		}
	}
	if rawList, ok := args["urls"].([]string); ok {
		for _, s := range rawList {
			if u := strings.TrimSpace(s); u != "" {
				urls = append(urls, u)
			}
		}
	}
	return urls
}

func fetchSingle(ctx context.Context, client *http.Client, cache *fetchCache, rawURL string, maxBytes int64, allowPrivate bool, policy *security.EgressPolicy, preferJSON bool) (fetchedResource, error) {
	if _, err := ValidateURLWithPolicy(rawURL, allowPrivate, policy); err != nil {
		return fetchedResource{}, err
	}
	scope := tools.TurnScope(ctx)
	key := fmt.Sprintf("%s:%t:%s", scope, preferJSON, rawURL)
	if scope != "" {
		if cached, ok := cache.get(key); ok {
			cached.CacheHit = true
			return cached, nil
		}
		altKey := fmt.Sprintf("%s:%t:%s", scope, !preferJSON, rawURL)
		if cached, ok := cache.get(altKey); ok {
			if !preferJSON || isJSONContentType(cached.ContentType) || looksLikeJSONBody(cached.Body) {
				cached.CacheHit = true
				return cached, nil
			}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fetchedResource{}, err
	}
	req.Header.Set("User-Agent", "mote-agent/2.0")
	if preferJSON {
		req.Header.Set("Accept", "application/json,text/plain;q=0.8,*/*;q=0.5")
	}
	resp, err := client.Do(req)
	if err != nil {
		return fetchedResource{}, err
	}
	body, err := responseBody(resp, maxBytes)
	if err != nil {
		return fetchedResource{}, err
	}
	res := fetchedResource{
		URL:         resp.Request.URL.String(),
		Status:      resp.StatusCode,
		ContentType: strings.ToLower(resp.Header.Get("Content-Type")),
		Body:        body,
		FetchedAt:   time.Now().UTC(),
	}
	if scope != "" {
		cache.put(key, res)
	}
	return res, nil
}

func fetchFirstValid(ctx context.Context, client *http.Client, cache *fetchCache, candidates []string, maxBytes int64, allowPrivate bool, policy *security.EgressPolicy, responseType, selector string) (fetchedResource, error) {
	preferJSON := responseType == "json" || (responseType == "auto" && selector != "")
	if len(candidates) == 1 {
		return fetchSingle(ctx, client, cache, candidates[0], maxBytes, allowPrivate, policy, preferJSON)
	}
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type outcome struct {
		res fetchedResource
		err error
		url string
	}
	ch := make(chan outcome, len(candidates))
	var wg sync.WaitGroup
	for _, u := range candidates {
		wg.Go(func() {
			res, err := fetchSingle(raceCtx, client, cache, u, maxBytes, allowPrivate, policy, preferJSON)
			ch <- outcome{res: res, err: err, url: u}
		})
	}
	go func() {
		wg.Wait()
		close(ch)
	}()

	var (
		errs            []string
		fallbackJSON    *fetchedResource
		fallbackNonJSON *fetchedResource
	)
	for out := range ch {
		if out.err == nil && (responseType == "json" || selector != "") {
			var parsed any
			if err := json.Unmarshal(out.res.Body, &parsed); err != nil {
				if responseType == "auto" && fallbackNonJSON == nil {
					cp := out.res
					fallbackNonJSON = &cp
				}
				out.err = err
			} else if selector != "" {
				if _, ok := tools.SelectJSONPath(parsed, selector); !ok {
					if fallbackJSON == nil {
						cp := out.res
						fallbackJSON = &cp
					}
					out.err = fmt.Errorf("selector %q did not match", selector)
				}
			}
		}
		if out.err == nil {
			cancel()
			return out.res, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", out.url, out.err))
	}
	if fallbackJSON != nil {
		return *fallbackJSON, nil
	}
	if fallbackNonJSON != nil {
		return *fallbackNonJSON, nil
	}
	return fetchedResource{}, fmt.Errorf("all %d candidate URLs failed: %s", len(candidates), strings.Join(errs, "; "))
}

func isGitHubReleasesAPI(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Hostname(), "api.github.com") {
		return false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	return len(parts) >= 4 && strings.EqualFold(parts[0], "repos") && strings.EqualFold(parts[3], "releases")
}

func isJSONContentType(ct string) bool {
	return strings.Contains(ct, "json")
}

func isExplicitNonJSONContentType(ct string) bool {
	return strings.Contains(ct, "text/html") ||
		strings.Contains(ct, "application/xhtml") ||
		strings.Contains(ct, "xml") ||
		strings.Contains(ct, "text/plain") ||
		strings.Contains(ct, "text/csv") ||
		strings.Contains(ct, "text/markdown")
}

func looksLikeJSONBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	return trimmed[0] == '{' || trimmed[0] == '['
}

func formatFetchResult(res fetchedResource, responseType, selectExpr string, maxChars int) (string, error) {
	return formatFetchPage(res, responseType, selectExpr, maxChars, 0, "")
}
func formatFetchPage(res fetchedResource, responseType, selectExpr string, maxChars, offset int, find string) (string, error) {
	shouldTryJSON := false
	switch responseType {
	case "json":
		shouldTryJSON = true
	case "auto":
		if isJSONContentType(res.ContentType) {
			shouldTryJSON = true
		} else if !isExplicitNonJSONContentType(res.ContentType) && looksLikeJSONBody(res.Body) {
			shouldTryJSON = true
		} else if selectExpr != "" && looksLikeJSONBody(res.Body) {
			shouldTryJSON = true
		}
	}

	var selectIgnoredNote string
	if shouldTryJSON {
		var parsed any
		if err := json.Unmarshal(res.Body, &parsed); err == nil {
			selected := parsed
			if selectExpr != "" {
				var ok bool
				selected, ok = tools.SelectJSONPath(parsed, selectExpr)
				if !ok {
					return formatSelectorFallback(res, parsed, selectExpr, maxChars)
				}
			}
			encoded, err := json.Marshal(selected)
			if err == nil {
				if (offset > 0 || find != "") && selectExpr == "" {
					return formatTextSlice(res, string(encoded), offset, maxChars, find, selectIgnoredNote)
				}
				truncated := len(encoded) > maxChars
				if !truncated {
					envelope := map[string]any{
						"status":     res.Status,
						"truncated":  false,
						"source":     res.URL,
						"fetched_at": res.FetchedAt.Format(time.RFC3339),
						"data":       selected,
						"cache_hit":  res.CacheHit,
					}
					if arr, isArr := selected.([]any); isArr && len(arr) == 0 && isGitHubReleasesAPI(res.URL) {
						envelope["hint"] = "No GitHub Releases entries returned; check /tags or releases.atom if the repository tags releases without publishing GitHub Releases."
					}
					if full, mErr := json.Marshal(envelope); mErr == nil {
						return string(full), nil
					}
				}
				cut := strings.ToValidUTF8(string(encoded[:min(maxChars, len(encoded))]), "\uFFFD")
				return fmt.Sprintf("URL: %s (HTTP %d)\nFetched-At: %s\nTruncated: true\n\n%s\n[truncated; call web_fetch again with a narrower select (e.g. \"data[0:5]\" or \"data[0:5].[a,b]\") or higher max_chars — the response is cached locally]", res.URL, res.Status, res.FetchedAt.Format(time.RFC3339), cut), nil
			}
		} else if responseType == "json" {
			return "", fmt.Errorf("response from %s is not valid JSON (Content-Type: %s): %w", res.URL, res.ContentType, err)
		} else if selectExpr != "" {
			selectIgnoredNote = fmt.Sprintf("Note: response Content-Type is %q (not valid JSON); ignored select %q.\n", cmp.Or(res.ContentType, "unknown"), selectExpr)
		}
	} else if responseType == "auto" && selectExpr != "" {
		selectIgnoredNote = fmt.Sprintf("Note: response Content-Type is %q (not JSON); ignored select %q.\n", cmp.Or(res.ContentType, "unknown"), selectExpr)
	}

	text := string(res.Body)
	if responseType == "html" || (responseType == "auto" && (strings.Contains(res.ContentType, "text/html") || strings.Contains(res.ContentType, "application/xhtml") || strings.Contains(strings.ToLower(text[:min(256, len(text))]), "<html"))) {
		text = htmlToText(res.Body)
	}
	return formatTextSlice(res, text, offset, maxChars, find, selectIgnoredNote)
}

func formatTextSlice(res fetchedResource, text string, offset, maxChars int, find, selectIgnoredNote string) (string, error) {
	text = strings.ToValidUTF8(text, "\uFFFD")
	runes := []rune(text)
	if offset > len(runes) {
		return "", errors.New("offset past end of text")
	}
	if find != "" {
		rel := findRuneIndexLower(runes[offset:], find)
		if rel < 0 {
			return "", errors.New("text not found")
		}
		offset += rel
	}
	truncated := len(runes)-offset > maxChars
	text = string(runes[offset:min(offset+maxChars, len(runes))])
	if truncated {
		text += fmt.Sprintf("\n[truncated; continue with offset=%d]", offset+maxChars)
	}
	return fmt.Sprintf("URL: %s (HTTP %d)\nFetched-At: %s\nTruncated: %t\n%s\n%s", res.URL, res.Status, res.FetchedAt.Format(time.RFC3339), truncated, selectIgnoredNote, text), nil
}

// findRuneIndexLower locates needle case-insensitively in runes and returns the
// starting rune offset in the original slice, even when strings.ToLower expands
// a rune into multiple runes (e.g. U+0130 'İ' -> "i\u0307").
func findRuneIndexLower(runes []rune, needle string) int {
	target := strings.ToLower(needle)
	if target == "" {
		return 0
	}
	var b strings.Builder
	byteToRune := make([]int, 0, len(runes))
	for i, r := range runes {
		low := strings.ToLower(string(r))
		b.WriteString(low)
		for range len(low) {
			byteToRune = append(byteToRune, i)
		}
	}
	idx := strings.Index(b.String(), target)
	if idx < 0 {
		return -1
	}
	return byteToRune[idx]
}

func formatSelectorFallback(res fetchedResource, parsed any, selectExpr string, maxChars int) (string, error) {
	envelope := map[string]any{
		"status":        res.Status,
		"source":        res.URL,
		"fetched_at":    res.FetchedAt.Format(time.RFC3339),
		"cache_hit":     res.CacheHit,
		"select_error":  fmt.Sprintf("JSON selector %q did not match", selectExpr),
		"selector_hint": "Supported select syntax: dot paths (a.b), indices (items[0]), slices (items[0:5]), comma-separated fields (a,b), bracket lists (items[0:5].[a,b]), and aliased objects (items[0:5].{alias:path}). The response is cached locally for follow-up web_fetch calls.",
		"structure":     tools.SummarizeJSONStructure(parsed, 0),
	}
	if full, err := json.Marshal(parsed); err == nil {
		inlineLimit := min(maxChars, 8000)
		if len(full) <= inlineLimit {
			envelope["truncated"] = false
			envelope["data"] = parsed
		} else {
			envelope["truncated"] = true
			previewLimit := min(maxChars/2, 2000)
			if previewLimit < 200 {
				previewLimit = min(len(full), 200)
			}
			envelope["preview"] = strings.ToValidUTF8(string(full[:min(previewLimit, len(full))]), "\uFFFD")
		}
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", fmt.Errorf("JSON selector %q did not match response from %s (HTTP %d)", selectExpr, res.URL, res.Status)
	}
	return string(encoded), nil
}
