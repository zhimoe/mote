package cloud

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPasswordHashing(t *testing.T) {
	hash, err := hashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !verifyPassword("correct horse battery", hash) {
		t.Fatal("valid password rejected")
	}
	if verifyPassword("wrong password", hash) {
		t.Fatal("invalid password accepted")
	}
	if strings.Contains(hash, "correct horse") {
		t.Fatal("password leaked into hash")
	}
}

func TestAuthValidation(t *testing.T) {
	valid := []string{"ada@example.com", "a.b+tag@sub.example.org"}
	for _, email := range valid {
		if !validateEmail(email) {
			t.Errorf("valid email rejected: %q", email)
		}
	}
	invalid := []string{"", "ada", "ada@", "@example.com", "Ada <ada@example.com>", "a b@example.com"}
	for _, email := range invalid {
		if validateEmail(email) {
			t.Errorf("invalid email accepted: %q", email)
		}
	}
	if validatePassword("short") == nil {
		t.Fatal("short password accepted")
	}
	if validatePassword("12345678") != nil {
		t.Fatal("valid password rejected")
	}
}

func TestParseSkillUploadMarkdown(t *testing.T) {
	md := "---\nname: Weekly Report\ndescription: 整理周报\n---\n\n# Steps\n\nWrite a report.\n"
	p, err := parseSkillUpload("whatever.md", []byte(md))
	if err != nil {
		t.Fatal(err)
	}
	if p.Slug != "weekly-report" || p.Name != "Weekly Report" || p.Description != "整理周报" {
		t.Fatalf("unexpected parse result: %+v", p)
	}
	if _, ok := p.Files["SKILL.md"]; !ok || len(p.Files) != 1 {
		t.Fatalf("expected single SKILL.md file: %v", p.Files)
	}

	// No frontmatter: name falls back to filename-derived slug.
	p2, err := parseSkillUpload("Data Cleanup.md", []byte("# Clean\n\nRemove duplicates.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p2.Slug != "data-cleanup" || p2.Name != "data-cleanup" || p2.Description == "" {
		t.Fatalf("fallback parsing failed: %+v", p2)
	}
}

func TestParseSkillUploadZip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{
		"pkg/SKILL.md":          "---\nname: Zip Skill\ndescription: Zipped\n---\nBody",
		"pkg/scripts/helper.py": "print('hi')\n",
		"__MACOSX/._SKILL.md":   "junk",
	}
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p, err := parseSkillUpload("pkg.zip", buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if p.Slug != "zip-skill" || p.Name != "Zip Skill" {
		t.Fatalf("unexpected metadata: %+v", p)
	}
	if _, ok := p.Files["scripts/helper.py"]; !ok {
		t.Fatalf("nested support file missing after prefix strip: %v", keysOf(p.Files))
	}
	if len(p.Files) != 2 {
		t.Fatalf("expected 2 files, got %v", keysOf(p.Files))
	}
	// Normalized package roundtrips through zipSkillFiles and readZipFiles.
	zdata, err := zipSkillFiles(p.Files)
	if err != nil {
		t.Fatal(err)
	}
	back, err := readZipFiles(zdata)
	if err != nil || len(back) != 2 || !bytes.Equal(back["SKILL.md"], p.Files["SKILL.md"]) {
		t.Fatalf("zip roundtrip failed: %v %v", err, keysOf(back))
	}
}

func TestParseSkillUploadRejectsUnsafeArchives(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{"no-skill-md", map[string]string{"pkg/README.md": "hi"}},
		{"traversal", map[string]string{"../SKILL.md": "oops"}},
		{"mixed-roots", map[string]string{"a/SKILL.md": "root", "b/file.txt": "x"}},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for name, body := range tc.files {
			w, _ := zw.Create(name)
			_, _ = w.Write([]byte(body))
		}
		_ = zw.Close()
		if _, err := parseSkillUpload(tc.name+".zip", buf.Bytes()); err == nil {
			t.Errorf("%s: expected rejection", tc.name)
		}
	}
	if _, err := parseSkillUpload("bad.md", []byte{0xff, 0xfe, 0x00}); err == nil {
		t.Error("binary markdown accepted")
	}
	if _, err := parseSkillUpload("bad.exe", []byte("x")); err == nil {
		t.Error("unsupported extension accepted")
	}
	if _, err := parseSkillUpload("bad.zip", []byte("not a zip")); err == nil {
		t.Error("corrupt zip accepted")
	}
}

func keysOf(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestSlugifySkill(t *testing.T) {
	cases := map[string]string{
		"Hello World":   "hello-world",
		"Weekly_Report": "weekly-report",
		"  A!!B  ":      "a-b",
		"数据 报表":         "",
		"UPPER--CASE":   "upper-case",
		"123 start":     "123-start",
		"a very long skill name that exceeds the maximum length limit": "a-very-long-skill-name-that-exceeds-the-maximum",
	}
	for in, want := range cases {
		if got := slugifySkill(in); got != want {
			t.Errorf("slugifySkill(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMCPRequestValidation(t *testing.T) {
	req := mcpRequest{Name: "天气工具", Transport: "http", URL: "https://mcp.example.com/mcp"}
	if err := normalizeMCPRequest(&req); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(req.Slug, "mcp-") || !mcpSlugPattern.MatchString(req.Slug) {
		t.Fatalf("expected generated slug for non-ASCII name, got %q", req.Slug)
	}
	if req.TimeoutSec != 20 {
		t.Fatalf("default timeout = %d", req.TimeoutSec)
	}
	bad := []mcpRequest{
		{Name: "x", Transport: "http", URL: "ftp://example.com"},
		{Name: "x", Transport: "http", URL: "https://example.com/mcp#frag"},
		{Name: "x", Transport: "stdio", Command: ""},
		{Name: "", Transport: "http", URL: "https://example.com"},
		{Name: "x", Slug: "Bad Slug", Transport: "http", URL: "https://example.com"},
		{Name: "x", Transport: "websocket", URL: "https://example.com"},
	}
	for _, r := range bad {
		r := r
		if err := normalizeMCPRequest(&r); err == nil {
			t.Errorf("expected validation error for %+v", r)
		}
	}
}

func TestSecretHandling(t *testing.T) {
	if _, err := cleanSecretMap(map[string]string{"Host": "evil"}, true); err == nil {
		t.Error("forbidden Host header accepted")
	}
	if _, err := cleanSecretMap(map[string]string{"X-Test": "a\r\nb"}, true); err == nil {
		t.Error("header injection accepted")
	}
	if _, err := cleanSecretMap(map[string]string{"MOTE_SERVE_TOKEN": "x"}, false); err == nil {
		t.Error("reserved env accepted")
	}
	merged := mergeSecretMap(map[string]string{"Authorization": "Bearer old", "X-Drop": "1"}, map[string]string{"Authorization": "", "X-New": "2"})
	if merged["Authorization"] != "Bearer old" || merged["X-New"] != "2" {
		t.Fatalf("merge failed: %v", merged)
	}
	if _, ok := merged["X-Drop"]; ok {
		t.Fatal("removed key survived merge")
	}

	key := sha256.Sum256([]byte("test-key"))
	enc, err := encryptSecrets(key[:], MCPSecret{Headers: merged})
	if err != nil {
		t.Fatal(err)
	}
	dec, err := decryptSecrets(key[:], enc)
	if err != nil || dec.Headers["Authorization"] != "Bearer old" {
		t.Fatalf("decrypt failed: %v %+v", err, dec)
	}
	other := sha256.Sum256([]byte("other-key"))
	if _, err := decryptSecrets(other[:], enc); err == nil {
		t.Fatal("decrypted with wrong key")
	}
}

func TestTitleAndAttachmentHelpers(t *testing.T) {
	raw := "请分析数据" + attachmentMarker + "\n- sales.csv: `mote-upload-1/sales.csv`\n- notes.md: `mote-upload-1/notes.md`\nfiles"
	if got := stripAttachmentBlock(raw); got != "请分析数据" {
		t.Fatalf("strip = %q", got)
	}
	var names []string
	for _, line := range strings.Split(raw[strings.Index(raw, attachmentMarker)+len(attachmentMarker):], "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "- ") {
			if name, _, ok := strings.Cut(strings.TrimPrefix(line, "- "), ": `"); ok {
				names = append(names, name)
			}
		}
	}
	if len(names) != 2 || names[0] != "sales.csv" || names[1] != "notes.md" {
		t.Fatalf("attachments = %v", names)
	}
	if got := deriveTitle("## 帮我做一个很长很长的数据分析报告并且生成图表和总结内容吧，谢谢"); len([]rune(got)) > 27 {
		t.Fatalf("title too long: %q", got)
	}
	if got := deriveTitle("   \n\n"); got != "新对话" {
		t.Fatalf("empty title = %q", got)
	}
	if got := baseContentType("text/csv; charset=utf-8"); got != "text/csv" {
		t.Fatalf("base content type = %q", got)
	}
	if !validUploadName("报告 2026.csv") || validUploadName("../evil.csv") || validUploadName("a/b.csv") || validUploadName("") {
		t.Fatal("upload filename validation mismatch")
	}
}

func TestSandboxSpecJSONRoundTrip(t *testing.T) {
	spec := SandboxSpec{
		Key: "session-1", ConfigHash: "abc", Config: map[string]any{"default_provider": "cloud"},
		Skills: []SandboxSkill{{Slug: "demo", Files: map[string][]byte{"SKILL.md": []byte("hello")}}},
		Env:    map[string]string{"MOTE_CLOUD_LLM_KEY": "secret"},
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var back SandboxSpec
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if string(back.Skills[0].Files["SKILL.md"]) != "hello" || back.Env["MOTE_CLOUD_LLM_KEY"] != "secret" {
		t.Fatalf("roundtrip mismatch: %+v", back)
	}
}

func TestCOSClientRequests(t *testing.T) {
	var stored []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		for _, want := range []string{"q-sign-algorithm=sha1", "q-ak=test-ak", "q-header-list=host", "q-url-param-list="} {
			if !strings.Contains(auth, want) {
				t.Errorf("authorization missing %q: %s", want, auth)
			}
		}
		if r.Header.Get("x-cos-security-token") != "session-token" {
			t.Errorf("missing security token")
		}
		switch r.Method {
		case http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			if r.ContentLength != int64(len(data)) {
				t.Errorf("content length mismatch %d vs %d", r.ContentLength, len(data))
			}
			if r.Header.Get("Content-Type") != "text/csv" {
				t.Errorf("unexpected content type %q", r.Header.Get("Content-Type"))
			}
			stored = data
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			if r.URL.Path != "/users/u1/file.csv" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			w.Header().Set("Content-Length", "5")
			_, _ = w.Write(stored)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	client, err := NewCOSClient(COSConfig{
		SecretID: "test-ak", SecretKey: "test-sk", SessionToken: "session-token", Bucket: "bucket", Region: "ap-guangzhou",
		Endpoint: strings.TrimPrefix(server.URL, "http://"), UseSSL: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	info, err := client.Put(ctx, "users/u1/file.csv", strings.NewReader("a,b,c"), 5, "text/csv")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("a,b,c"))
	if info.SHA256 != hex.EncodeToString(sum[:]) || info.Size != 5 {
		t.Fatalf("unexpected info: %+v", info)
	}
	rc, size, err := client.Open(ctx, "users/u1/file.csv")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "a,b,c" || size != 5 {
		t.Fatalf("open returned %q size %d", data, size)
	}
	if err := client.Delete(ctx, "users/u1/file.csv"); err != nil {
		t.Fatal(err)
	}
}
