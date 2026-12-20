// Command mote-cloud-mock-cos implements the small subset of the Tencent COS
// native XML API used by the platform (PUT/GET/HEAD/DELETE object) and verifies
// real q-sign-algorithm=sha1 signatures. It lets local demos run the exact COS
// client path without cloud credentials.
package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type metaInfo struct {
	ContentType string    `json:"content_type"`
	Size        int64     `json:"size"`
	SHA256      string    `json:"sha256"`
	ModTime     time.Time `json:"mod_time"`
}

type server struct {
	root      string
	secretID  string
	secretKey string
}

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

func parsePairs(s string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(s, "&") {
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		out[k] = v
	}
	return out
}

func (s *server) validKey(key string) bool {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "\\") || strings.HasPrefix(key, ".meta") {
		return false
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func (s *server) verify(r *http.Request) error {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return fmt.Errorf("missing Authorization header")
	}
	p := parsePairs(auth)
	if p["q-sign-algorithm"] != "sha1" || p["q-ak"] != s.secretID {
		return fmt.Errorf("unsupported signature algorithm or unknown SecretId")
	}
	keyTime := p["q-key-time"]
	signTime := p["q-sign-time"]
	startStr, endStr, ok := strings.Cut(signTime, ";")
	if !ok {
		return fmt.Errorf("malformed q-sign-time")
	}
	start, err1 := strconv.ParseInt(startStr, 10, 64)
	end, err2 := strconv.ParseInt(endStr, 10, 64)
	now := time.Now().Unix()
	if err1 != nil || err2 != nil || now < start-60 || now > end+60 {
		return fmt.Errorf("signature expired")
	}
	ktStart, ktEnd, ok := strings.Cut(keyTime, ";")
	if !ok || ktStart != startStr || ktEnd != endStr {
		return fmt.Errorf("mismatched key-time")
	}
	mac := hmac.New(sha1.New, []byte(s.secretKey))
	mac.Write([]byte(keyTime))
	signKey := hex.EncodeToString(mac.Sum(nil))

	headerList := strings.Split(p["q-header-list"], ";")
	headers := make([]string, 0, len(headerList))
	for _, h := range headerList {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		var val string
		switch h {
		case "host":
			val = r.Host
		default:
			val = r.Header.Get(h)
		}
		headers = append(headers, h+"="+cosEncode(val))
	}
	// The backend sends a single sorted header; keep canonical order.
	if len(headers) > 1 {
		for i := 1; i < len(headers); i++ {
			for j := i; j > 0 && headers[j] < headers[j-1]; j-- {
				headers[j], headers[j-1] = headers[j-1], headers[j]
			}
		}
	}
	httpHeaders := strings.Join(headers, "&")

	// Supported signed query parameters are limited to lowercase keys.
	var paramKeys []string
	for k := range p {
		if !strings.HasPrefix(k, "q-") {
			paramKeys = append(paramKeys, k)
		}
	}
	for i := 1; i < len(paramKeys); i++ {
		for j := i; j > 0 && paramKeys[j] < paramKeys[j-1]; j-- {
			paramKeys[j], paramKeys[j-1] = paramKeys[j-1], paramKeys[j]
		}
	}
	params := make([]string, 0, len(paramKeys))
	for _, k := range paramKeys {
		params = append(params, cosEncode(strings.ToLower(k))+"="+cosEncode(r.URL.Query().Get(k)))
	}
	httpParameters := strings.Join(params, "&")
	uriPath := r.URL.EscapedPath()
	httpString := r.Method + "\n" + uriPath + "\n" + httpParameters + "\n" + httpHeaders + "\n"
	sha := sha1.Sum([]byte(httpString))
	stringToSign := "sha1\n" + keyTime + "\n" + hex.EncodeToString(sha[:]) + "\n"
	mac2 := hmac.New(sha1.New, []byte(signKey))
	mac2.Write([]byte(stringToSign))
	expected := hex.EncodeToString(mac2.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(p["q-signature"])) {
		return fmt.Errorf("signature mismatch")
	}
	return nil
}

func (s *server) metaPath(key string) string {
	return filepath.Join(s.root, ".meta", base64.RawURLEncoding.EncodeToString([]byte(key))+".json")
}

func (s *server) objectPath(key string) string {
	return filepath.Join(s.root, "objects", filepath.FromSlash(key))
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, msg)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	if !s.validKey(key) {
		writeErr(w, http.StatusBadRequest, "InvalidObjectName", "invalid object key")
		return
	}
	if err := s.verify(r); err != nil {
		writeErr(w, http.StatusForbidden, "AccessDenied", err.Error())
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.put(w, r, key)
	case http.MethodGet, http.MethodHead:
		s.get(w, r, key)
	case http.MethodDelete:
		s.delete(w, key)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "method not allowed")
	}
}

func (s *server) put(w http.ResponseWriter, r *http.Request, key string) {
	dest := s.objectPath(key)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".put-*")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	tmpName := tmp.Name()
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(r.Body, 256<<20+1))
	if copyErr == nil && n > 256<<20 {
		copyErr = fmt.Errorf("object too large")
	}
	if copyErr == nil {
		copyErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmpName)
		writeErr(w, http.StatusBadRequest, "InvalidRequest", "could not read body")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != n {
		_ = os.Remove(tmpName)
		writeErr(w, http.StatusBadRequest, "IncompleteBody", "content-length mismatch")
		return
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(tmpName)
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	meta := metaInfo{ContentType: ct, Size: n, SHA256: hex.EncodeToString(hash.Sum(nil)), ModTime: time.Now().UTC()}
	if err := os.MkdirAll(filepath.Dir(s.metaPath(key)), 0o700); err != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	data, _ := json.Marshal(meta)
	if err := os.WriteFile(s.metaPath(key), data, 0o600); err != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	w.Header().Set("ETag", `"`+meta.SHA256+`"`)
	w.Header().Set("x-cos-request-id", fmt.Sprintf("mock-%d", time.Now().UnixNano()))
	w.WriteHeader(http.StatusOK)
}

func (s *server) get(w http.ResponseWriter, r *http.Request, key string) {
	data, err := os.ReadFile(s.metaPath(key))
	if err != nil {
		writeErr(w, http.StatusNotFound, "NoSuchKey", "object not found")
		return
	}
	var meta metaInfo
	if json.Unmarshal(data, &meta) != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", "corrupt metadata")
		return
	}
	f, err := os.Open(s.objectPath(key))
	if err != nil {
		writeErr(w, http.StatusNotFound, "NoSuchKey", "object not found")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("ETag", `"`+meta.SHA256+`"`)
	w.Header().Set("x-cos-request-id", fmt.Sprintf("mock-%d", time.Now().UnixNano()))
	http.ServeContent(w, r, filepath.Base(key), meta.ModTime, f)
}

func (s *server) delete(w http.ResponseWriter, key string) {
	_ = os.Remove(s.objectPath(key))
	_ = os.Remove(s.metaPath(key))
	w.WriteHeader(http.StatusNoContent)
}

func main() {
	addr := os.Getenv("MOCK_COS_LISTEN")
	if addr == "" {
		addr = ":9000"
	}
	root := os.Getenv("MOCK_COS_DATA")
	if root == "" {
		root = "./data/cos"
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(abs, "objects"), 0o700); err != nil {
		log.Fatal(err)
	}
	s := &server{
		root:      abs,
		secretID:  envOr("MOCK_COS_SECRET_ID", "test-ak"),
		secretKey: envOr("MOCK_COS_SECRET_KEY", "test-sk"),
	}
	log.Printf("mote-cloud-mock-cos listening on %s data=%s", addr, abs)
	if err := http.ListenAndServe(addr, s); err != nil {
		log.Fatal(err)
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
