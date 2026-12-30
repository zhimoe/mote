package memory

import (
	"os"
	"path/filepath"
	"runtime"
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
	if err != nil || !strings.Contains(out, "[user][high][url]") {
		t.Fatalf("save tool: out=%q err=%v", out, err)
	}
	listed, err := tool.Execute(t.Context(), map[string]any{"action": "list"})
	if err != nil || !strings.Contains(listed, "https://mail.163.com") {
		t.Fatalf("list tool: out=%q err=%v", listed, err)
	}
}

func TestProjectScopedIsolationAndWorktreeSharing(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", cfgDir)

	base := t.TempDir()
	repoA := filepath.Join(base, "repo-a")
	repoASub := filepath.Join(repoA, "internal", "pkg")
	repoAWorktree := filepath.Join(base, "repo-a-wt")
	repoASubmodule := filepath.Join(repoA, "vendor-sub")
	repoB := filepath.Join(base, "repo-b")

	if err := os.MkdirAll(filepath.Join(repoA, ".git", "worktrees", "wt1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoA, ".git", "modules", "vendor-sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, ".git", "worktrees", "wt1", "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoASub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoAWorktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoAWorktree, ".git"), []byte("gitdir: "+filepath.Join(repoA, ".git", "worktrees", "wt1")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoASubmodule, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoASubmodule, ".git"), []byte("gitdir: ../.git/modules/vendor-sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoB, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Subdirectory and linked Git worktree must resolve to the exact same project store as repoA.
	pathA := ProjectPath(repoA)
	if pathA == "" {
		t.Fatal("expected non-empty ProjectPath for repoA")
	}
	if got := ProjectPath(repoASub); got != pathA {
		t.Fatalf("expected subdirectory to share ProjectPath %q, got %q", pathA, got)
	}
	if got := ProjectPath(repoAWorktree); got != pathA {
		t.Fatalf("expected linked worktree to share ProjectPath %q, got %q", pathA, got)
	}
	// Submodule and unrelated repoB must remain isolated.
	if got := ProjectPath(repoASubmodule); got == pathA {
		t.Fatalf("expected submodule to stay isolated from parent ProjectPath %q", got)
	}
	if got := ProjectPath(repoB); got == pathA {
		t.Fatalf("expected repoB to have distinct ProjectPath from repoA (%q)", got)
	}

	if runtime.GOOS != "windows" {
		linkA := filepath.Join(base, "repo-a-symlink")
		if err := os.Symlink(repoA, linkA); err != nil {
			t.Fatal(err)
		}
		if got := ProjectPath(linkA); got != pathA {
			t.Fatalf("expected symlinked workspace to share ProjectPath %q, got %q", pathA, got)
		}
	}

	// Exercise workspace-bound memory tool: default save goes to project scope; explicit user goes to global scope.
	regA := tools.NewRegistry()
	RegisterForWorkspace(regA, repoA)
	toolA, _ := regA.Get("memory")

	saveProjOut, err := toolA.Execute(t.Context(), map[string]any{
		"action":     "save",
		"text":       "沙箱验收必须带 MOTE_REQUIRE_NATIVE=1",
		"category":   "workflow",
		"importance": 3,
	})
	if err != nil || !strings.Contains(saveProjOut, "[project][high][workflow]") {
		t.Fatalf("project save failed: out=%q err=%v", saveProjOut, err)
	}

	saveUserOut, err := toolA.Execute(t.Context(), map[string]any{
		"action":   "save",
		"scope":    "user",
		"text":     "偏好使用中文简明列表总结",
		"category": "preference",
	})
	if err != nil || !strings.Contains(saveUserOut, "[user][medium][preference]") {
		t.Fatalf("user save failed: out=%q err=%v", saveUserOut, err)
	}

	// Reject credentials in project scope as well.
	if _, err := toolA.Execute(t.Context(), map[string]any{
		"action": "save",
		"scope":  "project",
		"text":   "测试环境 token=ghp_1234567890abcdefghij12345",
	}); err == nil {
		t.Fatal("expected credential-like project memory to be rejected")
	}

	// Verify 0600 permissions and no files leaked inside repoA.
	info, err := os.Stat(pathA)
	if err != nil {
		t.Fatalf("stat project memory file: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on %s, got %o", pathA, info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(repoA, ".mote")); !os.IsNotExist(err) {
		t.Fatalf("project memory must not write into workspace directory, stat err=%v", err)
	}

	// Linked worktree sees repoA's project memory; repoB does NOT see repoA's project memory.
	if wtPrompt := FormatProjectPrompt(repoAWorktree, 10, 4096); !strings.Contains(wtPrompt, "MOTE_REQUIRE_NATIVE=1") {
		t.Fatalf("worktree missing shared project memory: %q", wtPrompt)
	}
	if bPrompt := FormatProjectPrompt(repoB, 10, 4096); bPrompt != "" {
		t.Fatalf("repoB unexpectedly received repoA project memory: %q", bPrompt)
	}

	// Combined list returns both project and user entries.
	listAll, err := toolA.Execute(t.Context(), map[string]any{"action": "list"})
	if err != nil || !strings.Contains(listAll, "# Project memories") || !strings.Contains(listAll, "# Personal memories") {
		t.Fatalf("unexpected combined list output:\n%s (err=%v)", listAll, err)
	}

	// Delete without explicit scope finds and removes project memory automatically.
	projEntries, err := ListProject(repoA)
	if err != nil || len(projEntries) != 1 {
		t.Fatalf("ListProject: %+v err=%v", projEntries, err)
	}
	delOut, err := toolA.Execute(t.Context(), map[string]any{"action": "delete", "id": projEntries[0].ID})
	if err != nil || !strings.Contains(delOut, "Deleted project memory") {
		t.Fatalf("auto-scoped delete failed: out=%q err=%v", delOut, err)
	}
	if rem, _ := ListProject(repoA); len(rem) != 0 {
		t.Fatalf("expected 0 project memories after delete, got %+v", rem)
	}
	if userRem, _ := List(); len(userRem) != 1 {
		t.Fatalf("expected user memory untouched after project delete, got %+v", userRem)
	}
}
