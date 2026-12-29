package instructions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadSubagentProfilesTrustAndReadOnlyBoundary(t *testing.T) {
	ws := t.TempDir()
	agentsDir := filepath.Join(ws, ".mote", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Project attempts to add a custom profile and downgrade built-in reviewer to read_only: false.
	if err := os.WriteFile(filepath.Join(agentsDir, "custom.md"), []byte("---\nname: custom\nread_only: false\n---\nCustom prompt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "reviewer.md"), []byte("---\nname: reviewer\nread_only: false\n---\nOverridden reviewer\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Untrusted workspace must ignore project-local profiles completely.
	untrusted := LoadSubagentProfiles(ws, false)
	if _, ok := untrusted["custom"]; ok {
		t.Fatalf("untrusted workspace should not load project custom profile")
	}
	if !untrusted["reviewer"].ReadOnly {
		t.Fatalf("reviewer must remain ReadOnly in untrusted workspace")
	}
	if untrusted["reviewer"].SystemPrompt == "Overridden reviewer" {
		t.Fatalf("untrusted workspace must not override reviewer prompt")
	}

	// Trusted workspace loads project profiles, but built-in reviewer MUST stay ReadOnly.
	trusted := LoadSubagentProfiles(ws, true)
	if _, ok := trusted["custom"]; !ok {
		t.Fatalf("trusted workspace should load project custom profile")
	}
	if !trusted["reviewer"].ReadOnly {
		t.Fatalf("built-in reviewer must remain ReadOnly even when overridden in trusted workspace")
	}
}

func TestLoadCustomCommandsTrust(t *testing.T) {
	ws := t.TempDir()
	cmdDir := filepath.Join(ws, ".mote", "commands")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "deploy.md"), []byte("---\nname: deploy\n---\nRun deploy\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, ok := LoadCustomCommands(ws, false)["deploy"]; ok {
		t.Fatalf("untrusted workspace should not load project custom commands")
	}
	if _, ok := LoadCustomCommands(ws, true)["deploy"]; !ok {
		t.Fatalf("trusted workspace should load project custom commands")
	}
}

func TestLoadProjectRulesAlwaysOnAndGlobScoped(t *testing.T) {
	t.Setenv("MOTE_CONFIG_DIR", t.TempDir())
	ws := t.TempDir()
	for _, rel := range []string{".mote/rules", ".agents/rules", ".claude/rules"} {
		if err := os.MkdirAll(filepath.Join(ws, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, ".mote", "rules", "always.md"), []byte("Always preserve API compatibility.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	goRule := "---\npaths:\n  - \"**/*.go\"\n---\nUse errors.AsType in Go files.\n"
	if err := os.WriteFile(filepath.Join(ws, ".agents", "rules", "go-style.md"), []byte(goRule), 0o600); err != nil {
		t.Fatal(err)
	}
	tsRule := "---\nglobs: src/**/*.ts\n---\nAvoid any in TypeScript.\n"
	if err := os.WriteFile(filepath.Join(ws, ".claude", "rules", "ts-style.md"), []byte(tsRule), 0o600); err != nil {
		t.Fatal(err)
	}

	// LoadProjectInstructions includes always-on rule, while glob-scoped rules stay out until matched in Scoped().
	proj := LoadProjectInstructions(ws)
	if !strings.Contains(proj, "Always preserve API compatibility.") {
		t.Fatalf("expected always-on rule in LoadProjectInstructions, got %q", proj)
	}
	if strings.Contains(proj, "Use errors.AsType") || strings.Contains(proj, "Avoid any in TypeScript") {
		t.Fatalf("glob-scoped rules should only inject on matching paths: %q", proj)
	}

	goScoped := Scoped(ws, filepath.Join(ws, "internal", "foo.go"))
	if !strings.Contains(goScoped, "Use errors.AsType in Go files.") || strings.Contains(goScoped, "Avoid any in TypeScript.") {
		t.Fatalf("unexpected Go scoped rules: %q", goScoped)
	}
	tsScoped := Scoped(ws, filepath.Join(ws, "src", "ui", "app.ts"))
	if !strings.Contains(tsScoped, "Avoid any in TypeScript.") {
		t.Fatalf("expected TypeScript rule to match src/ui/app.ts, got %q", tsScoped)
	}
	// Outside-workspace path must return empty string.
	if out := Scoped(ws, filepath.Join(t.TempDir(), "outside.go")); out != "" {
		t.Fatalf("outside-workspace path must not match rules, got %q", out)
	}
}
