package tui

import (
	"fmt"
	"strings"

	"github.com/zhimoe/mote/internal/core/runtime"
)

func (m *model) cmdContext() {
	c, err := m.rt.EstimateContext(m.ctx, m.sessionID, m.allowedTools())
	if err != nil {
		m.appendError(err.Error())
		return
	}
	lines := contextLines(c)
	if suffix := cacheUsageSuffix(m.usage); suffix != "" {
		lines = append(lines, "Cache:"+suffix)
	}
	m.appendEntry(entry{kind: entryRaw, lines: lines})
}

func contextLines(c runtime.ContextEstimate) []string {
	total := c.Instructions + c.Definitions + c.Conversation + c.Results
	summary := fmt.Sprintf("~%d tokens · window unknown", total)
	if c.Window > 0 {
		summary = fmt.Sprintf("~%d / %d tokens (%.1f%%)", total, c.Window, float64(total)*100/float64(c.Window))
	}
	return []string{
		brandStyle.Render("Context · " + sanitizeOutput(c.Model)), summary, "",
		fmt.Sprintf("  Instructions    %8d", c.Instructions),
		fmt.Sprintf("  Tool definitions%8d", c.Definitions),
		fmt.Sprintf("  Conversation    %8d", c.Conversation),
		fmt.Sprintf("  Tool results    %8d", c.Results), "",
		"Estimated next input before your prompt. Window from profile.",
		"/compact to summarize history · /status for cumulative usage",
	}
}

func (m *model) cmdInit(arg string) {
	if arg == "cancel" {
		m.initDraft = nil
		m.appendNotice("Discarded instruction preview")
		return
	}
	if m.busy || m.asyncOp != "" || m.shellCancel != nil {
		m.appendError("Finish the current operation before /init")
		return
	}
	switch arg {
	case "":
		m.initDraft = nil
		if m.disabledTools["read_file"] {
			m.appendError("read_file is disabled")
			return
		}
		draft, err := m.rt.DraftInstructions(m.sessionID)
		if err != nil {
			m.appendError(err.Error())
			return
		}
		if draft.Preview == "" {
			m.appendNotice("AGENTS.md is up to date")
			return
		}
		m.initDraft = draft
		preview, _ := m.rt.Redactor.RedactString(draft.Preview)
		lines := strings.Split(sanitizeOutput(preview), "\n")
		lines = append(lines, "/init apply to write AGENTS.md · /init cancel to discard")
		m.appendEntry(entry{kind: entryRaw, lines: lines})
	case "apply":
		if m.disabledTools["write_file"] {
			m.appendError("write_file is disabled")
			return
		}
		draft := m.initDraft
		m.initDraft = nil
		if err := m.rt.ApplyInstructions(m.ctx, m.sessionID, draft); err != nil {
			m.appendError(err.Error())
			return
		}
		if m.rt.Trusted {
			m.appendNotice("Updated AGENTS.md and refreshed project instructions")
		} else {
			m.appendNotice("Updated AGENTS.md. Project instructions load only in trusted workspaces. See /trust status.")
		}
	default:
		m.appendError("Usage: /init [apply|cancel]")
	}
}
