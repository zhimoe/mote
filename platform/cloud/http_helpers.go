package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// APIError is a client-visible error with a stable HTTP status and code.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string { return e.Message }

func apiErr(status int, code, message string) *APIError {
	return &APIError{Status: status, Code: code, Message: message}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"code":"encode_error","error":"response encoding failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"code": code, "error": message})
}

func writeAPIError(w http.ResponseWriter, err error) {
	var apiE *APIError
	if errors.As(err, &apiE) {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "资源不存在")
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, "conflict", "资源已存在或状态冲突")
	case errors.Is(err, ErrLimit):
		writeError(w, http.StatusConflict, "limit_exceeded", "已达到数量上限")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "服务暂时不可用，请稍后重试")
	}
}

// decodeJSON reads a bounded JSON body. It writes the error response and returns false on failure.
func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "请求体不能为空")
		return false
	}
	defer r.Body.Close()
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "请求体过大")
		} else {
			writeError(w, http.StatusBadRequest, "invalid_request", "无法读取请求体")
		}
		return false
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_json", "请求体不能为空")
		return false
	}
	if err := json.Unmarshal(data, dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "请求 JSON 无效")
		return false
	}
	return true
}

func readBodyLimited(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, apiErr(http.StatusBadRequest, "invalid_request", "请求体不能为空")
	}
	defer r.Body.Close()
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, apiErr(http.StatusRequestEntityTooLarge, "body_too_large", "请求体过大")
		}
		return nil, apiErr(http.StatusBadRequest, "invalid_request", "无法读取请求体")
	}
	return data, nil
}

func validUploadName(name string) bool {
	name = strings.TrimSpace(name)
	if len(name) == 0 || len(name) > 180 || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return false
	}
	if strings.ContainsAny(name, `/\:*?"<>|`) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	return filepath.IsLocal(name)
}

var contentTypeOverrides = map[string]string{
	".md":       "text/markdown; charset=utf-8",
	".markdown": "text/markdown; charset=utf-8",
	".csv":      "text/csv; charset=utf-8",
	".tsv":      "text/tab-separated-values; charset=utf-8",
	".json":     "application/json; charset=utf-8",
	".txt":      "text/plain; charset=utf-8",
	".log":      "text/plain; charset=utf-8",
	".yaml":     "text/yaml; charset=utf-8",
	".yml":      "text/yaml; charset=utf-8",
	".py":       "text/x-python; charset=utf-8",
	".js":       "text/javascript; charset=utf-8",
	".ts":       "text/typescript; charset=utf-8",
	".tsx":      "text/typescript; charset=utf-8",
	".jsx":      "text/javascript; charset=utf-8",
	".html":     "text/html; charset=utf-8",
	".htm":      "text/html; charset=utf-8",
	".css":      "text/css; charset=utf-8",
	".sh":       "text/x-shellscript; charset=utf-8",
	".svg":      "image/svg+xml",
	".png":      "image/png",
	".jpg":      "image/jpeg",
	".jpeg":     "image/jpeg",
	".gif":      "image/gif",
	".webp":     "image/webp",
	".pdf":      "application/pdf",
	".docx":     "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx":     "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx":     "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".doc":      "application/msword",
	".xls":      "application/vnd.ms-excel",
	".ppt":      "application/vnd.ms-powerpoint",
	".zip":      "application/zip",
	".xml":      "application/xml; charset=utf-8",
}

func detectContentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ct, ok := contentTypeOverrides[ext]; ok {
		return ct
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func baseContentType(ct string) string {
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		return strings.TrimSpace(ct[:i])
	}
	return strings.TrimSpace(ct)
}

func isTextContentType(ct string) bool {
	base := baseContentType(strings.ToLower(ct))
	return strings.HasPrefix(base, "text/") || base == "application/json" || base == "application/xml" || base == "image/svg+xml" || strings.HasSuffix(base, "+json") || strings.HasSuffix(base, "+xml") || base == "application/yaml"
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func nowUTC() time.Time { return time.Now().UTC() }
