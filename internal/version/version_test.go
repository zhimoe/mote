package version

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestVersionParityAcrossRepo(t *testing.T) {
	root := filepath.Join("..", "..")

	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	wantBadge := "[Mote " + Version + "](https://github.com/zhimoe/mote/releases/tag/v" + Version + ")"
	if !strings.Contains(string(readme), wantBadge) {
		t.Fatalf("README.md release header out of sync with Version=%q (expected %q)", Version, wantBadge)
	}

	pyproject, err := os.ReadFile(filepath.Join(root, "sdk", "python", "pyproject.toml"))
	if err != nil {
		t.Fatalf("read pyproject.toml: %v", err)
	}
	if !regexp.MustCompile(`(?m)^version = "` + regexp.QuoteMeta(Version) + `"$`).Match(pyproject) {
		t.Fatalf("sdk/python/pyproject.toml version does not match %q", Version)
	}

	pyInit, err := os.ReadFile(filepath.Join(root, "sdk", "python", "mote_sdk", "__init__.py"))
	if err != nil {
		t.Fatalf("read mote_sdk/__init__.py: %v", err)
	}
	if !regexp.MustCompile(`(?m)^__version__ = "` + regexp.QuoteMeta(Version) + `"$`).Match(pyInit) {
		t.Fatalf("sdk/python/mote_sdk/__init__.py __version__ does not match %q", Version)
	}

	tsIndex, err := os.ReadFile(filepath.Join(root, "sdk", "typescript", "src", "index.ts"))
	if err != nil {
		t.Fatalf("read sdk/typescript/src/index.ts: %v", err)
	}
	if !regexp.MustCompile(`(?m)^export const VERSION = "` + regexp.QuoteMeta(Version) + `";$`).Match(tsIndex) {
		t.Fatalf("sdk/typescript/src/index.ts VERSION does not match %q", Version)
	}

	tsPkgRaw, err := os.ReadFile(filepath.Join(root, "sdk", "typescript", "package.json"))
	if err != nil {
		t.Fatalf("read sdk/typescript/package.json: %v", err)
	}
	var tsPkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(tsPkgRaw, &tsPkg); err != nil {
		t.Fatalf("parse sdk/typescript/package.json: %v", err)
	}
	if tsPkg.Version != Version {
		t.Fatalf("sdk/typescript/package.json version = %q, want %q", tsPkg.Version, Version)
	}
}
