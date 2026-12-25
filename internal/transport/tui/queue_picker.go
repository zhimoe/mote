package tui

import (
	"cmp"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/protocol"
)

type queueItemRef struct {
	item protocol.QueuedPrompt
}

func queuePreview(item protocol.QueuedPrompt) string {
	text := truncateCells(oneLine(item.Text), 64)
	if text == "" && len(item.Images) > 0 {
		text = fmt.Sprintf("[%d image(s)]", len(item.Images))
	}
	return text
}

func queueItemMeta(item protocol.QueuedPrompt) string {
	parts := []string{item.ID}
	if !item.CreatedAt.IsZero() {
		parts = append(parts, item.CreatedAt.Local().Format("15:04:05"))
	}
	return strings.Join(parts, " · ")
}

func (m *model) openQueuePicker() {
	m.syncQueued()
	state, err := m.rt.QueueState(m.ctx, m.sessionID)
	if err != nil {
		m.appendError("Queue: " + err.Error())
		return
	}
	items := make([]pickerItem, 0, len(state.Steering)+len(state.FollowUp)+1)
	for _, item := range state.Steering {
		items = append(items, pickerItem{
			label: "[steer] " + queuePreview(item),
			meta:  queueItemMeta(item),
			value: queueItemRef{item: item},
		})
	}
	for _, item := range state.FollowUp {
		items = append(items, pickerItem{
			label: "[followup] " + queuePreview(item),
			meta:  queueItemMeta(item),
			value: queueItemRef{item: item},
		})
	}
	items = append(items, pickerItem{label: "Clear all queued items", desc: fmt.Sprintf("revision %d", state.Revision)})
	title := fmt.Sprintf("Queue · %d pending · revision %d", len(state.Steering)+len(state.FollowUp), state.Revision)
	m.openPicker(title, items, func(selected pickerItem) tea.Cmd {
		ref, ok := selected.value.(queueItemRef)
		if !ok {
			return m.confirmClearQueue()
		}
		m.openQueueItemActions(ref.item)
		return nil
	})
}

func (m *model) openQueueItemActions(item protocol.QueuedPrompt) {
	actions := []pickerItem{
		{label: "Edit", desc: queuePreview(item)},
		{label: "Remove", desc: "withdraw this queued item"},
	}
	m.openPicker(fmt.Sprintf("%s %s", item.Kind, item.ID[:min(8, len(item.ID))]), actions, func(selected pickerItem) tea.Cmd {
		switch selected.label {
		case "Edit":
			m.startQueueEdit(item)
		case "Remove":
			removed, err := m.rt.RemoveQueued(m.ctx, m.sessionID, item.ID)
			if err != nil {
				m.appendError("Remove queued: " + err.Error())
				return nil
			}
			m.syncQueued()
			if removed {
				m.nextCmd = m.showToast("Removed queued item", false)
			}
			m.openQueuePicker()
			return nil
		}
		return nil
	})
}

func (m *model) confirmClearQueue() tea.Cmd {
	items := []pickerItem{
		{label: "Cancel"},
		{label: "Clear all", desc: "remove all steering and follow-up items"},
	}
	m.openPicker("Clear all queued items?", items, func(selected pickerItem) tea.Cmd {
		if selected.label != "Clear all" {
			return nil
		}
		if err := m.rt.ClearQueue(m.ctx, m.sessionID); err != nil {
			m.appendError("Clear queue: " + err.Error())
			return nil
		}
		m.syncQueued()
		return m.showToast("Queue cleared", false)
	})
	return nil
}

func (m *model) startQueueEdit(item protocol.QueuedPrompt) {
	m.editingQueueID = item.ID
	m.editingQueueKind = item.Kind
	m.input.SetValue(item.Text)
	m.draftImages = append([]protocol.ImageAttachment(nil), item.Images...)
	m.historyIdx = len(m.history)
	m.input.Placeholder = "Editing queued " + cmp.Or(item.Kind, "item") + " · Enter save · Esc cancel"
	m.updateAutocomplete()
	m.layout()
}

func (m *model) cancelQueueEdit() {
	m.editingQueueID = ""
	m.editingQueueKind = ""
	m.input.SetValue("")
	m.draftImages = nil
	m.input.Placeholder = defaultInputPlaceholder
	m.historyIdx = len(m.history)
	m.updateAutocomplete()
	m.layout()
}

func (m *model) saveQueueEdit() tea.Cmd {
	id := m.editingQueueID
	text := strings.TrimSpace(m.input.Value())
	images := append([]protocol.ImageAttachment(nil), m.draftImages...)
	patch := runtime.QueuePatch{Text: &text}
	if m.editingQueueKind != "steer" {
		patch.Images = &images
	}
	if _, err := m.rt.UpdateQueued(m.ctx, m.sessionID, id, patch, 0); err != nil {
		return m.showToast("Edit queue failed: "+err.Error(), true)
	}
	m.editingQueueID = ""
	m.editingQueueKind = ""
	m.input.SetValue("")
	m.draftImages = nil
	m.input.Placeholder = defaultInputPlaceholder
	m.historyIdx = len(m.history)
	m.updateAutocomplete()
	m.layout()
	m.syncQueued()
	return m.showToast("Queued item updated", false)
}
