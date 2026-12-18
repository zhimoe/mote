package runtime

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/diff"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/workspace"
)

const (
	instructionFile = "AGENTS.md"
	startGuide      = "<!-- mote:init -->"
	endGuide        = "<!-- /mote:init -->"
)

// InstructionDraft binds the reviewed bytes to one workspace and session.
type InstructionDraft struct {
	owner   *Runtime
	sid     string
	change  workspace.Change
	Preview string
}

// DraftInstructions inspects known project markers without running repository code.
func (r *Runtime) DraftInstructions(sid string) (*InstructionDraft, error) {
	root, err := os.OpenRoot(r.Config.Workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	read := func(name string, limit int) (workspace.Image, error) {
		if d, reason := r.Policy.Evaluate(sid, "read_file", protocol.RiskRead, map[string]any{"path": name}); d != security.DecisionAllow {
			return workspace.Image{}, fmt.Errorf("cannot read %s: %s", name, reason)
		}
		return workspace.ReadLimited(root, name, limit)
	}
	before, err := read(instructionFile, 32<<10)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(before.Data) || strings.IndexByte(string(before.Data), 0) >= 0 {
		return nil, errors.New("AGENTS.md must be UTF-8 text")
	}
	file := func(name string) bool { info, err := root.Lstat(name); return err == nil && info.Mode().IsRegular() }
	var lines []string
	for _, name := range []string{"MOTE.md", "AGENTS.override.md", "CLAUDE.md", "CONTRIBUTING.md", "README.md"} {
		if file(name) {
			lines = append(lines, "- Read `"+name+"` before editing.")
		}
	}
	if file("scripts/check-fast.sh") {
		lines = append(lines, "- Review `scripts/check-fast.sh` before running it for quick validation. Run relevant tests for changed behavior.")
	} else {
		if file("go.mod") {
			lines = append(lines, "- Format changed Go files with `gofmt`. Build with `go build ./...` and test with `go test ./...`.")
		}
		if file("Cargo.toml") {
			lines = append(lines, "- Run `cargo build` and `cargo test` for Rust changes.")
		}
		if file("pyproject.toml") || file("requirements.txt") {
			lines = append(lines, "- Use the project's Python environment. Check the test runner configuration before running tests.")
		}
		if file("package.json") {
			img, err := read("package.json", 1<<20)
			if err != nil {
				return nil, err
			}
			var pkg struct {
				Scripts map[string]string `json:"scripts"`
			}
			if err := json.Unmarshal(img.Data, &pkg); err != nil {
				return nil, fmt.Errorf("package.json: %w", err)
			}
			manager := "npm"
			switch {
			case file("pnpm-lock.yaml"):
				manager = "pnpm"
			case file("yarn.lock"):
				manager = "yarn"
			case file("bun.lock") || file("bun.lockb"):
				manager = "bun"
			}
			for _, task := range []string{"build", "lint", "test"} {
				if strings.TrimSpace(pkg.Scripts[task]) != "" {
					lines = append(lines, "- Run `"+manager+" run "+task+"` for the "+task+" script.")
				}
			}
		}
		if file("Makefile") {
			lines = append(lines, "- Check `Makefile` for project-specific targets.")
		}
	}
	lines = append(lines, "- Keep changes scoped to the task. Run relevant checks and report any checks skipped.")
	block := startGuide + "\n## Working in this repository\n\n" + strings.Join(lines, "\n") + "\n" + endGuide
	old := string(before.Data)
	next := old
	if strings.Contains(old, startGuide) || strings.Contains(old, endGuide) {
		prefix, tail, _ := strings.Cut(old, startGuide)
		_, suffix, ok := strings.Cut(tail, endGuide)
		if !ok || strings.Count(old, startGuide) != 1 || strings.Count(old, endGuide) != 1 {
			return nil, errors.New("ambiguous mote:init markers in AGENTS.md")
		}
		next = prefix + block + suffix
	} else {
		if old != "" {
			next += "\n\n"
		}
		next += block + "\n"
	}
	if len(next) > 32<<10 {
		return nil, errors.New("draft exceeds the 32 KiB project instruction limit")
	}
	after := workspace.Image{Exists: true, Mode: before.Mode, Data: []byte(next)}
	if !before.Exists {
		after.Mode = 0644
	}
	return &InstructionDraft{owner: r, sid: sid, change: workspace.Change{Path: instructionFile, Before: before, After: after}, Preview: diff.Unified(instructionFile, old, next)}, nil
}

func (r *Runtime) ApplyInstructions(ctx context.Context, sid string, d *InstructionDraft) error {
	if d == nil || d.owner != r || d.sid != sid || d.Preview == "" {
		return errors.New("run /init to preview AGENTS.md first")
	}
	args := map[string]any{"path": instructionFile, "content": string(d.change.After.Data)}
	if decision, reason := r.Policy.Evaluate(sid, "write_file", protocol.RiskWrite, args); decision == security.DecisionDeny {
		return errors.New(reason)
	}
	if err := r.Engine.ApplyInstructionDraft(ctx, sid, d.change); err != nil {
		return err
	}
	if r.Trusted {
		r.refreshSystemPrompt()
	}
	return nil
}
