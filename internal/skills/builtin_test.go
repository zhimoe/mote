package skills

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhimoe/mote/internal/tools"
)

func TestBuiltinSkillsDiscoverAndResources(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MOTE_CONFIG_DIR", filepath.Join(home, "config"))
	workspace := t.TempDir()
	dataDir := t.TempDir()

	m := Discover(workspace, nil, false, dataDir)
	for _, name := range []string{"pdf", "docx", "xlsx", "pptx"} {
		skill, ok := m.Get(name)
		if !ok {
			t.Fatalf("built-in skill %q not discovered: %+v", name, m.List())
		}
		if skill.Source != "builtin" {
			t.Errorf("%s source = %q, want builtin", name, skill.Source)
		}
		if _, err := os.Stat(skill.Path); err != nil {
			t.Errorf("%s materialized path missing: %v", name, err)
		}
		script := filepath.Join(filepath.Dir(skill.Path), "scripts", map[string]string{
			"pdf": "extract_pdf.py", "docx": "read_docx.py", "xlsx": "read_xlsx.py", "pptx": "read_pptx.py",
		}[name])
		if _, err := os.Stat(script); err != nil {
			t.Errorf("%s script missing: %v", name, err)
		}
	}

	reg := tools.NewRegistry()
	m.RegisterTool(reg)
	load, ok := reg.Get("load_skill")
	if !ok {
		t.Fatal("load_skill not registered")
	}
	loaded, err := load.Execute(t.Context(), map[string]any{"name": "pdf"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(loaded, "Skill directory:") {
		t.Fatalf("load_skill output missing skill directory: %s", loaded)
	}
	if !strings.Contains(loaded, "pdfplumber") {
		t.Fatalf("pdf skill body missing libraries: %s", loaded)
	}
	resource, ok := reg.Get("read_skill_resource")
	if !ok {
		t.Fatal("read_skill_resource not registered")
	}
	script, err := resource.Execute(t.Context(), map[string]any{"name": "pdf", "path": "scripts/extract_pdf.py"})
	if err != nil || !strings.Contains(script, "Extract text and tables") {
		t.Fatalf("read builtin script = %q, %v", script, err)
	}
}

func TestBuiltinSkillsMaterializationIsReusable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MOTE_CONFIG_DIR", filepath.Join(home, "config"))
	dataDir := t.TempDir()
	first := Discover(t.TempDir(), nil, false, dataDir)
	second := Discover(t.TempDir(), nil, false, dataDir)
	before, err := os.Stat(filepath.Join(BuiltinSkillsDir(dataDir), "pdf", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(filepath.Join(BuiltinSkillsDir(dataDir), "pdf", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("builtin skills were rewritten unexpectedly")
	}
	firstPDF, ok := first.Get("pdf")
	if !ok {
		t.Fatal("pdf skill missing before")
	}
	secondPDF, ok := second.Get("pdf")
	if !ok || firstPDF.Name != secondPDF.Name {
		t.Fatal("builtin skills differed between discoveries")
	}
}

func TestBuiltinPythonScriptsCompileAndValidateArgs(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		py, err = exec.LookPath("python")
		if err != nil {
			t.Skip("python interpreter not installed")
		}
	}
	dataDir := t.TempDir()
	_ = Discover(t.TempDir(), nil, false, dataDir)
	var scripts []string
	for name, file := range map[string]string{
		"pdf": "extract_pdf.py", "docx": "read_docx.py", "xlsx": "read_xlsx.py", "pptx": "read_pptx.py",
	} {
		scripts = append(scripts, filepath.Join(BuiltinSkillsDir(dataDir), name, "scripts", file))
	}
	compileArgs := append([]string{"-m", "py_compile"}, scripts...)
	if out, err := exec.CommandContext(t.Context(), py, compileArgs...).CombinedOutput(); err != nil {
		t.Fatalf("py_compile failed: %v\n%s", err, string(out))
	}
	pdfScript := filepath.Join(BuiltinSkillsDir(dataDir), "pdf", "scripts", "extract_pdf.py")
	out, err := exec.CommandContext(t.Context(), py, pdfScript, "dummy.pdf", "--pages", "abc").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "invalid --pages") {
		t.Fatalf("expected clean invalid --pages error without traceback, got err=%v out=%s", err, string(out))
	}
}
