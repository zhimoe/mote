package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/tools"
)

func TestWorkspaceSkillTrustAndResources(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", configDir)
	workspace := t.TempDir()
	skillDir := filepath.Join(workspace, ".mote", "skills", "review-office-report")
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(configDir, "skills", "review-office-report", "SKILL.md"), "Review a local report.")
	write(filepath.Join(skillDir, "SKILL.md"), "Review the project report.")
	write(filepath.Join(skillDir, "references", "checklist.md"), "Confirm figures against the original source.")
	write(filepath.Join(skillDir, "oversized.md"), strings.Repeat("x", maxSkillTextBytes+1))
	write(filepath.Join(skillDir, "binary.dat"), "\x00test")
	outside := filepath.Join(workspace, "settings.txt")
	write(outside, "not part of the skill")

	untrusted := Discover(workspace, nil, false)
	if s, ok := untrusted.Get("review-office-report"); !ok || s.Source != "user" || s.Body != "Review a local report." {
		t.Fatalf("untrusted workspace replaced user skill: %+v", s)
	}
	trusted := Discover(workspace, nil, true)
	if s, ok := trusted.Get("review-office-report"); !ok || s.Source != "workspace" || s.Body != "Review the project report." {
		t.Fatalf("expected trusted workspace skill: %+v", s)
	}
	reg := tools.NewRegistry()
	trusted.RegisterTool(reg)
	tool, ok := reg.Get("read_skill_resource")
	if !ok {
		t.Fatal("read_skill_resource not registered")
	}
	if tool.Tainted() {
		t.Fatal("trusted skill resources must not taint the turn")
	}
	read := func(path string) (string, error) {
		return tool.Execute(t.Context(), map[string]any{"name": "review-office-report", "path": path})
	}
	if got, err := read("references/checklist.md"); err != nil || got != "Confirm figures against the original source." {
		t.Fatalf("read reference: %q, %v", got, err)
	}
	for _, path := range []string{"../settings.txt", outside, "references", "oversized.md", "binary.dat"} {
		if got, err := read(path); err == nil || got != "" {
			t.Errorf("expected rejected resource %q, got %q, %v", path, got, err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(skillDir, "linked.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got, err := read("linked.txt"); err == nil || got != "" {
		t.Fatalf("resource escaped skill via symlink: %q, %v", got, err)
	}
}

func TestPromptSummaryIncludesPolicyCatalogAndBudget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	configDir := filepath.Join(home, "config")
	t.Setenv("MOTE_CONFIG_DIR", configDir)
	workspace := t.TempDir()
	write := func(dir, content string) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(configDir, "skills", "alpha"), "---\nname: alpha\ndescription: Uses <tags> & \"quotes\"\n---\nBody.\n")
	write(filepath.Join(workspace, ".mote", "skills", "beta"), "---\nname: beta\ndescription: Beta work\n---\nBody.\n")
	// Keep the catalog under budget but check escaping and usage policy.
	m := Discover(workspace, nil, true)
	summary := m.PromptSummary()
	for _, want := range []string{
		"## Skills", "load_skill", "read_skill_resource", "User instructions take precedence",
		"<available_skills>", "<name>alpha</name>", "Uses &lt;tags&gt; &amp; &quot;quotes&quot;",
		"<name>beta</name>", "</available_skills>",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("PromptSummary missing %q:\n%s", want, summary)
		}
	}

	// Add many skills to verify deterministic budget truncation.
	for i := 0; i < 80; i++ {
		name := "bulk-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		write(filepath.Join(configDir, "skills", name), "---\nname: "+name+"\ndescription: "+strings.Repeat("long description ", 30)+"\n---\nBody.\n")
	}
	m = Discover(workspace, nil, true)
	summary = m.PromptSummary()
	if len(summary) > maxSkillCatalogBytes+512 {
		t.Fatalf("PromptSummary exceeded budget: %d bytes", len(summary))
	}
	if !strings.Contains(summary, "additional skill(s) omitted") {
		t.Fatalf("expected budget omission marker:\n%s", summary[:400])
	}
}

func TestDisabledSkillsExcludedFromCatalogAndLoader(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	configDir := filepath.Join(home, "config")
	t.Setenv("MOTE_CONFIG_DIR", configDir)
	write := func(name, desc string) string {
		dir := filepath.Join(configDir, "skills", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "SKILL.md")
		if err := os.WriteFile(path, []byte("---\nname: "+name+"\ndescription: "+desc+"\n---\nBody of "+name), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	keepPath := write("keep-skill", "Always enabled")
	offPath := write("off-skill", "Should stay on disk but excluded")

	m := DiscoverWithDisabled(t.TempDir(), nil, false, []string{"off-skill"})
	if len(m.List()) != 1 || m.List()[0].Name != "keep-skill" {
		t.Fatalf("expected only keep-skill, got %+v", m.List())
	}
	summary := m.PromptSummary()
	if strings.Contains(summary, "off-skill") || !strings.Contains(summary, "keep-skill") {
		t.Fatalf("unexpected PromptSummary:\n%s", summary)
	}
	reg := tools.NewRegistry()
	m.RegisterTool(reg)
	loader, _ := reg.Get("load_skill")
	if _, err := loader.Execute(t.Context(), map[string]any{"name": "off-skill"}); err == nil {
		t.Fatal("disabled skill must not load via load_skill")
	}
	// Disk files remain intact.
	if _, err := os.Stat(keepPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(offPath); err != nil {
		t.Fatalf("disabled skill file must not be deleted: %v", err)
	}
}
