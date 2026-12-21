package memory

import (
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/tools"
)

func TestStoreSaveDedupSortAndDelete(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())

	// URL auto-categorizes as "url" and defaults to high importance.
	m1, err := Save(Entry{Text: "公司邮箱地址：https://mail.corp.example/inbox"})
	if err != nil {
		t.Fatalf("Save m1: %v", err)
	}
	if m1.Category != "url" || m1.Importance != ImportanceHigh || !m1.Enabled {
		t.Fatalf("unexpected m1: %+v", m1)
	}

	// Saving another memory mentioning the same URL deduplicates in place.
	m1Updated, err := Save(Entry{Text: "常用工作邮箱：https://mail.corp.example/inbox"})
	if err != nil {
		t.Fatalf("Save m1Updated: %v", err)
	}
	if m1Updated.ID != m1.ID {
		t.Fatalf("expected URL dedup to reuse ID %q, got %q", m1.ID, m1Updated.ID)
	}

	// Lower importance entry sorts after high importance entry.
	m2, err := Save(Entry{Text: "平时喜欢简洁列表输出", Category: "preference", Importance: ImportanceLow})
	if err != nil {
		t.Fatalf("Save m2: %v", err)
	}

	list, err := List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 memories, got %d", len(list))
	}
	if list[0].ID != m1.ID || list[1].ID != m2.ID {
		t.Fatalf("expected high importance first, got %+v", list)
	}

	prompt := FormatPrompt(10, 2048)
	if !strings.Contains(prompt, "[high][url] 常用工作邮箱：https://mail.corp.example/inbox") {
		t.Fatalf("FormatPrompt missing high-importance URL: %q", prompt)
	}
	if strings.Index(prompt, m1.ID) > strings.Index(prompt, m2.ID) {
		t.Fatalf("expected m1 before m2 in FormatPrompt: %q", prompt)
	}

	// Secrets are rejected.
	if _, err := Save(Entry{Text: "邮箱密码：hunter2"}); err == nil {
		t.Fatalf("expected secret text to be rejected")
	}
	if _, err := Save(Entry{Text: "OpenAI key sk-1234567890abcdef123456"}); err == nil {
		t.Fatalf("expected API key to be rejected")
	}

	if err := Delete(m2.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	list, _ = List()
	if len(list) != 1 || list[0].ID != m1.ID {
		t.Fatalf("unexpected list after delete: %+v", list)
	}
}

func TestMemoryTool(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	reg := tools.NewRegistry()
	Register(reg)
	tool, ok := reg.Get("memory")
	if !ok {
		t.Fatal("memory tool not registered")
	}
	out, err := tool.Execute(t.Context(), map[string]any{
		"action":     "save",
		"text":       "个人常用邮箱：https://mail.163.com",
		"importance": float64(3),
	})
	if err != nil || !strings.Contains(out, "[high][url]") {
		t.Fatalf("save tool: out=%q err=%v", out, err)
	}
	listed, err := tool.Execute(t.Context(), map[string]any{"action": "list"})
	if err != nil || !strings.Contains(listed, "https://mail.163.com") {
		t.Fatalf("list tool: out=%q err=%v", listed, err)
	}
}
