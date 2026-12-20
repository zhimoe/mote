package cloud

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ObjectInfo describes an immutable stored object.
type ObjectInfo struct {
	Key         string `json:"key"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256,omitempty"`
	ContentType string `json:"content_type,omitempty"`
}

// ObjectStore abstracts object storage. Production uses Tencent COS native XML API.
type ObjectStore interface {
	Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) (ObjectInfo, error)
	Open(ctx context.Context, key string) (io.ReadCloser, int64, error)
	Delete(ctx context.Context, key string) error
}

// COSClient talks to Tencent COS through its native XML API and q-sign-algorithm=sha1 signatures.
// It supports permanent and temporary (x-cos-security-token) credentials and an explicit endpoint
// override so the local mock COS service can exercise the exact same signing path.
type COSClient struct {
	bucket    string
	region    string
	host      string
	scheme    string
	secretID  string
	secretKey string
	token     string
	client    *http.Client
}

// NewCOSClient builds a COS client from configuration.
func NewCOSClient(cfg COSConfig) (*COSClient, error) {
	if cfg.SecretID == "" || cfg.SecretKey == "" || cfg.Bucket == "" {
		return nil, errors.New("cos secret id, secret key and bucket are required")
	}
	scheme := "https"
	if !cfg.UseSSL {
		scheme = "http"
	}
	host := cfg.Endpoint
	if host == "" {
		region := cfg.Region
		if region == "" {
			region = "ap-guangzhou"
		}
		host = fmt.Sprintf("%s.cos.%s.myqcloud.com", cfg.Bucket, region)
	}
	return &COSClient{
		bucket: cfg.Bucket, region: cfg.Region, host: host, scheme: scheme,
		secretID: cfg.SecretID, secretKey: cfg.SecretKey, token: cfg.SessionToken,
		client: &http.Client{
			Timeout: 0,
			Transport: &http.Transport{
				MaxIdleConns:        32,
				MaxIdleConnsPerHost: 16,
				IdleConnTimeout:     60 * time.Second,
			},
		},
	}, nil
}

// cosEncode implements RFC 3986 percent-encoding required by COS canonical requests.
func cosEncode(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
	return b.String()
}

func (c *COSClient) objectPath(key string) string {
	key = strings.TrimPrefix(key, "/")
	segments := strings.Split(key, "/")
	for i := range segments {
		segments[i] = cosEncode(segments[i])
	}
	return "/" + strings.Join(segments, "/")
}

func (c *COSClient) authorization(method, uriPath string, now time.Time, ttl time.Duration) string {
	keyTime := fmt.Sprintf("%d;%d", now.Unix(), now.Add(ttl).Unix())
	signKey := hex.EncodeToString(hmacSHA1([]byte(c.secretKey), keyTime))
	headerList := "host"
	httpHeaders := "host=" + cosEncode(c.host)
	httpString := method + "\n" + uriPath + "\n" + "\n" + httpHeaders + "\n"
	stringToSign := "sha1\n" + keyTime + "\n" + hex.EncodeToString(sha1Sum([]byte(httpString))) + "\n"
	signature := hex.EncodeToString(hmacSHA1([]byte(signKey), stringToSign))
	return fmt.Sprintf("q-sign-algorithm=sha1&q-ak=%s&q-sign-time=%s&q-key-time=%s&q-header-list=%s&q-url-param-list=%s&q-signature=%s",
		c.secretID, keyTime, keyTime, headerList, "", signature)
}

func hmacSHA1(key []byte, data string) []byte {
	mac := hmac.New(sha1.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sha1Sum(data []byte) []byte {
	sum := sha1.Sum(data)
	return sum[:]
}

func (c *COSClient) newRequest(ctx context.Context, method, key string, body io.Reader, size int64) (*http.Request, string, error) {
	path := c.objectPath(key)
	rawURL := c.scheme + "://" + c.host + path
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, "", err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	req.Header.Set("Authorization", c.authorization(method, path, time.Now(), 10*time.Minute))
	if c.token != "" {
		req.Header.Set("x-cos-security-token", c.token)
	}
	return req, path, nil
}

type cosError struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func cosRequestError(op string, resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	var parsed cosError
	_ = xml.Unmarshal(data, &parsed)
	if parsed.Code != "" {
		return fmt.Errorf("cos %s failed: HTTP %d %s: %s", op, resp.StatusCode, parsed.Code, parsed.Message)
	}
	msg := strings.TrimSpace(string(data))
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return fmt.Errorf("cos %s failed: HTTP %d: %s", op, resp.StatusCode, msg)
}

// Put uploads exactly size bytes and returns their SHA-256 digest.
func (c *COSClient) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) (ObjectInfo, error) {
	if key == "" || size < 0 {
		return ObjectInfo{}, errors.New("invalid object key or size")
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	hash := sha256.New()
	counter := &countingReader{r: io.LimitReader(body, size+1), hash: hash}
	req, _, err := c.newRequest(ctx, http.MethodPut, key, counter, size)
	if err != nil {
		return ObjectInfo{}, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.client.Do(req)
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("cos put failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ObjectInfo{}, cosRequestError("put", resp)
	}
	if counter.n != size {
		return ObjectInfo{}, fmt.Errorf("cos put size mismatch: wrote %d, expected %d", counter.n, size)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return ObjectInfo{Key: key, Size: size, SHA256: hex.EncodeToString(hash.Sum(nil)), ContentType: contentType}, nil
}

type countingReader struct {
	r    io.Reader
	n    int64
	hash io.Writer
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n += int64(n)
		_, _ = c.hash.Write(p[:n])
	}
	return n, err
}

// Open streams an object. The returned size is taken from Content-Length when available.
func (c *COSClient) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if key == "" {
		return nil, 0, errors.New("object key is required")
	}
	req, _, err := c.newRequest(ctx, http.MethodGet, key, nil, -1)
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("cos get failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, 0, cosRequestError("get", resp)
	}
	return resp.Body, resp.ContentLength, nil
}

// Delete removes an object. Missing objects are treated as success.
func (c *COSClient) Delete(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	req, _, err := c.newRequest(ctx, http.MethodDelete, key, nil, -1)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("cos delete failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("cos delete failed: HTTP %d", resp.StatusCode)
}

// MemoryObjectStore is an in-memory ObjectStore used by unit tests.
type MemoryObjectStore struct {
	objects map[string][]byte
}

// NewMemoryObjectStore creates an empty in-memory object store.
func NewMemoryObjectStore() *MemoryObjectStore {
	return &MemoryObjectStore{objects: make(map[string][]byte)}
}

// Put stores a copy of body.
func (m *MemoryObjectStore) Put(_ context.Context, key string, body io.Reader, size int64, contentType string) (ObjectInfo, error) {
	data, err := io.ReadAll(io.LimitReader(body, size+1))
	if err != nil {
		return ObjectInfo{}, err
	}
	if int64(len(data)) != size {
		return ObjectInfo{}, fmt.Errorf("object size mismatch: got %d want %d", len(data), size)
	}
	sum := sha256.Sum256(data)
	m.objects[key] = data
	return ObjectInfo{Key: key, Size: size, SHA256: hex.EncodeToString(sum[:]), ContentType: contentType}, nil
}

// Open returns a reader over the stored bytes.
func (m *MemoryObjectStore) Open(_ context.Context, key string) (io.ReadCloser, int64, error) {
	data, ok := m.objects[key]
	if !ok {
		return nil, 0, errors.New("object not found")
	}
	return io.NopCloser(strings.NewReader(string(data))), int64(len(data)), nil
}

// Delete removes an object.
func (m *MemoryObjectStore) Delete(_ context.Context, key string) error {
	delete(m.objects, key)
	return nil
}
