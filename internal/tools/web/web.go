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
	"strconv"
	"strings"
	"sync"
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
		cache := newFetchCache(60*time.Second, 16)

		reg.MustRegister(&tools.FuncTool{
			ToolName:      "web_fetch",
			PromptSnippet: "Fetch one or more HTTP(S) URLs with structured JSON selection and caching",
			PromptGuidelines: []string{
				"Use web_fetch to read known URLs; pass urls (array) to race multiple candidate endpoints and return the first valid response, and use select (e.g. data[0:5]) to extract JSON fields without re-fetching.",
			},
			ToolDesc: "Fetch an HTTP/HTTPS URL (or race multiple candidate URLs concurrently, returning the first valid 2xx response and cancelling the rest). Supports structured JSON extraction via response_type and select (e.g. 'data[0:5]' or 'data[0:5].title'), short-lived response caching for follow-up extraction, and SSRF protection.",
			ToolParams: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url":           map[string]any{"type": "string", "description": "HTTP or HTTPS URL to fetch"},
					"urls":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of candidate URLs to fetch concurrently; returns the first successful (2xx) response and cancels the rest"},
					"response_type": map[string]any{"type": "string", "enum": []string{"auto", "json", "text", "html"}, "description": "Expected response handling (default auto)"},
					"select":        map[string]any{"type": "string", "description": "Optional JSON path/slice selector such as 'data[0:5]' or 'data[0:5].title'"},
					"timeout_ms":    map[string]any{"type": "integer", "description": "Optional request timeout in milliseconds (1000-60000)"},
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
				res, err := fetchFirstValid(reqCtx, client, cache, candidates, maxBytes, allowPrivate, policy, responseType == "json" || selectExpr != "")
				if err != nil {
					return "", err
				}
				return formatFetchResult(res, responseType, selectExpr, maxChars)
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
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("HTTP %d from %s [hint: source requires authentication or denied access; try another legitimate public source instead of retrying unchanged]", resp.StatusCode, resp.Request.URL.String())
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
	if cached, ok := cache.get(rawURL); ok {
		return cached, nil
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
	cache.put(rawURL, res)
	if res.URL != rawURL {
		cache.put(res.URL, res)
	}
	return res, nil
}

func fetchFirstValid(ctx context.Context, client *http.Client, cache *fetchCache, candidates []string, maxBytes int64, allowPrivate bool, policy *security.EgressPolicy, preferJSON bool) (fetchedResource, error) {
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

	var errs []string
	for out := range ch {
		if out.err == nil {
			cancel()
			return out.res, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", out.url, out.err))
	}
	return fetchedResource{}, fmt.Errorf("all %d candidate URLs failed: %s", len(candidates), strings.Join(errs, "; "))
}

func formatFetchResult(res fetchedResource, responseType, selectExpr string, maxChars int) (string, error) {
	looksJSON := responseType == "json" || selectExpr != "" || strings.Contains(res.ContentType, "json")
	if looksJSON && responseType != "html" && responseType != "text" {
		var parsed any
		if err := json.Unmarshal(res.Body, &parsed); err == nil {
			selected := parsed
			if selectExpr != "" {
				var ok bool
				selected, ok = selectJSONPath(parsed, selectExpr)
				if !ok {
					return "", fmt.Errorf("JSON selector %q did not match response from %s (HTTP %d)", selectExpr, res.URL, res.Status)
				}
			}
			encoded, err := json.Marshal(selected)
			if err == nil {
				truncated := len(encoded) > maxChars
				if !truncated {
					envelope := map[string]any{
						"status":     res.Status,
						"truncated":  false,
						"source":     res.URL,
						"fetched_at": res.FetchedAt.Format(time.RFC3339),
						"data":       selected,
					}
					if full, mErr := json.Marshal(envelope); mErr == nil {
						return string(full), nil
					}
				}
				cut := strings.ToValidUTF8(string(encoded[:min(maxChars, len(encoded))]), "\uFFFD")
				return fmt.Sprintf("URL: %s (HTTP %d)\nFetched-At: %s\nTruncated: true\n\n%s\n[truncated; call web_fetch again with a narrower select (e.g. \"data[0:5]\") or higher max_chars — the response is cached locally]", res.URL, res.Status, res.FetchedAt.Format(time.RFC3339), cut), nil
			}
		} else if responseType == "json" || selectExpr != "" {
			return "", fmt.Errorf("response from %s is not valid JSON (Content-Type: %s): %w", res.URL, res.ContentType, err)
		}
	}

	text := string(res.Body)
	if responseType == "html" || (responseType == "auto" && (strings.Contains(res.ContentType, "text/html") || strings.Contains(strings.ToLower(text[:min(256, len(text))]), "<html"))) {
		text = htmlToText(res.Body)
	}
	text = strings.ToValidUTF8(text, "\uFFFD")
	truncated := len(text) > maxChars
	if truncated {
		text = strings.ToValidUTF8(text[:maxChars], "\uFFFD") + "\n[truncated; increase max_chars if more content is needed]"
	}
	return fmt.Sprintf("URL: %s (HTTP %d)\nFetched-At: %s\nTruncated: %t\n\n%s", res.URL, res.Status, res.FetchedAt.Format(time.RFC3339), truncated, text), nil
}

// selectJSONPath evaluates dot paths, numeric indices, and slices such as
// `data[0:5]` or `data.items[0:5].title`.
func selectJSONPath(root any, expr string) (any, bool) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return root, true
	}
	cur := root
	for i := 0; i < len(expr); {
		if expr[i] == '.' {
			i++
			continue
		}
		if expr[i] == '[' {
			closeIdx := strings.IndexByte(expr[i+1:], ']')
			if closeIdx < 0 {
				return nil, false
			}
			inner := strings.TrimSpace(expr[i+1 : i+1+closeIdx])
			arr, ok := cur.([]any)
			if !ok {
				return nil, false
			}
			if left, right, hasColon := strings.Cut(inner, ":"); hasColon {
				startIdx := 0
				if s := strings.TrimSpace(left); s != "" {
					n, err := strconv.Atoi(s)
					if err != nil || n < 0 {
						return nil, false
					}
					startIdx = n
				}
				endIdx := len(arr)
				if s := strings.TrimSpace(right); s != "" {
					n, err := strconv.Atoi(s)
					if err != nil || n < 0 {
						return nil, false
					}
					endIdx = n
				}
				lo := min(startIdx, len(arr))
				hi := min(endIdx, len(arr))
				if lo >= hi {
					cur = []any{}
				} else {
					cur = arr[lo:hi]
				}
			} else {
				idx, err := strconv.Atoi(inner)
				if err != nil || idx < 0 || idx >= len(arr) {
					return nil, false
				}
				cur = arr[idx]
			}
			i += closeIdx + 2
			continue
		}
		end := i
		for end < len(expr) && expr[end] != '.' && expr[end] != '[' {
			end++
		}
		key := expr[i:end]
		if key == "" {
			return nil, false
		}
		switch typed := cur.(type) {
		case map[string]any:
			val, exists := typed[key]
			if !exists {
				return nil, false
			}
			cur = val
		case []any:
			projected := make([]any, 0, len(typed))
			for _, elem := range typed {
				if obj, ok := elem.(map[string]any); ok {
					if val, exists := obj[key]; exists {
						projected = append(projected, val)
					}
				}
			}
			cur = projected
		default:
			return nil, false
		}
		i = end
	}
	return cur, true
}
