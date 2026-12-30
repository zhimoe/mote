package tui

import (
	"strings"

	"github.com/zhimoe/mote/internal/protocol"
)

// applySession replaces the visible transcript with a persisted session branch.
func (m *model) applySession(sess protocol.Session, msgs []protocol.Message) {
	m.initDraft = nil
	m.sessionID = sess.ID
	m.entries = nil
	m.selection = nil
	m.expandedTurns = nil
	m.lineTargets = nil
	m.toolEntries = map[string]int{}
	m.thoughtEntry = -1
	m.usage = protocol.Usage{}
	m.contextTokens = 0
	m.streamBuf.Reset()
	m.thinkBuf.Reset()
	m.phase = ""
	m.phaseDetail = ""
	m.restorePlanMode(sess)
	m.resetDraftImages()
	m.clipboardReading = false
	m.disabledTools = make(map[string]bool, len(sess.Settings.DisabledTools))
	for _, name := range sess.Settings.DisabledTools {
		m.disabledTools[name] = true
	}
	m.autoClosed = false
	m.menuCacheKey = ""
	m.input.SetValue("")
	m.input.Placeholder = "Ask anything · /login · /help · !shell · Ctrl+J newline"

	lastThinking := -1
	for _, msg := range msgs {
		switch msg.Role {
		case protocol.RoleUser:
			if msg.Kind == "background_notice" {
				text := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(msg.Content), "<background-notification>"), "</background-notification>"))
				if text != "" {
					m.entries = append(m.entries, entry{kind: entryNotice, text: oneLine(text), messageID: msg.ID})
				}
				continue
			}
			if msg.Kind == "steer" {
				content := strings.TrimPrefix(msg.Content, "[User Steer] ")
				m.entries = append(m.entries, entry{kind: entryUser, text: content, messageID: msg.ID})
				continue
			}
			content := msg.Content
			if len(msg.Images) > 0 && !imageChipRe.MatchString(content) {
				badges := formatImageBadges(len(msg.Images))
				if strings.TrimSpace(content) == "" {
					content = badges
				} else {
					content += " " + badges
				}
			}
			m.entries = append(m.entries, entry{kind: entryUser, text: content, messageID: msg.ID})
		case protocol.RoleAssistant:
			if msg.Kind == "compaction" {
				m.entries = append(m.entries, entry{kind: entryNotice, text: "Compaction: " + oneLine(msg.Content), messageID: msg.ID})
			}
			if strings.TrimSpace(msg.Thinking) != "" {
				lastThinking = len(m.entries)
				m.entries = append(m.entries, entry{kind: entryThinking, text: msg.Thinking, messageID: msg.ID})
			} else {
				lastThinking = -1
			}
			if strings.TrimSpace(msg.Content) != "" {
				m.entries = append(m.entries, entry{kind: entryAssistant, text: msg.Content, messageID: msg.ID})
			}
			batchID := ""
			if len(msg.ToolCalls) > 1 {
				batchID = msg.ID
			}
			for _, call := range msg.ToolCalls {
				if lastThinking >= 0 && lastThinking < len(m.entries) && m.entries[lastThinking].kind == entryThinking {
					m.entries[lastThinking].activity.addTool(call.Name)
					m.entries[lastThinking].invalidate()
				}
				var patchFiles []string
				if strings.EqualFold(strings.TrimSpace(call.Name), "apply_patch") {
					if patch, ok := call.Arguments["patch"].(string); ok {
						patchFiles = patchTargets(patch)
					}
				}
				m.entries = append(m.entries, entry{
					kind:       entryTool,
					title:      call.Name,
					detail:     summarizeToolArgs(call.Name, call.Arguments),
					batchID:    batchID,
					patchFiles: patchFiles,
					messageID:  msg.ID,
				})
				if call.ID != "" {
					m.toolEntries[call.ID] = len(m.entries) - 1
				}
			}
		case protocol.RoleTool:
			res := msg.ToolRes
			if res == nil {
				continue
			}
			if idx, ok := m.toolEntries[res.ToolCallID]; ok {
				e := &m.entries[idx]
				e.text = sanitizeOutput(res.Content)
				e.isError = res.IsError
				e.durationMS = res.DurationMS
				e.meta = formatDurationMS(int(res.DurationMS))
				if e.detail == "" {
					e.detail = summarizeToolResult(res.Content)
				}
				if res.IsError && lastThinking >= 0 && lastThinking < len(m.entries) && m.entries[lastThinking].kind == entryThinking {
					m.entries[lastThinking].activity.addFailure()
					m.entries[lastThinking].invalidate()
				}
				delete(m.toolEntries, res.ToolCallID)
			} else {
				m.entries = append(m.entries, entry{
					kind:       entryTool,
					title:      cmpOr(res.Name, "tool"),
					text:       sanitizeOutput(res.Content),
					isError:    res.IsError,
					durationMS: res.DurationMS,
					meta:       formatDurationMS(int(res.DurationMS)),
					messageID:  msg.ID,
				})
			}
		}
	}
	m.thoughtEntry = -1
	if u, _, err := m.rt.SessionUsage(m.ctx, sess.ID); err == nil {
		m.usage = u
	}
	m.trimEntries()
	m.syncQueued()
	m.refreshBanner()
	m.refreshViewport(true)
}

func cmpOr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
