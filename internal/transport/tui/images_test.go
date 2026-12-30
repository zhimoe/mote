package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/zhimoe/mote/internal/protocol"
)

var testPNGBytes = []byte{
	0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
	0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
}

func TestClipboardImageDraftAndClear(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	before := len(m.entries)
	if _, cmd := m.Update(clipboardImageMsg{img: protocol.ImageAttachment{
		MIMEType: "image/png",
		Data:     "iVBORw0KGgo=",
		Path:     "clipboard.png",
	}}); cmd == nil {
		t.Fatal("expected a toast tick command")
	}
	if len(m.entries) != before {
		t.Fatalf("image attachment entered the transcript: %+v", m.entries[before:])
	}
	if !strings.Contains(m.toast, "Attached image") {
		t.Fatalf("attachment toast = %q", m.toast)
	}
	if len(m.draftImages) != 1 {
		t.Fatalf("draft images = %d", len(m.draftImages))
	}
	if !strings.Contains(m.input.Value(), "[Image #1]") {
		t.Fatalf("expected inline [Image #1] chip in input, got %q", m.input.Value())
	}
	lines := assertFrameWidth(t, m)
	plain := strings.Join(lines, "\n")
	if !strings.Contains(plain, "1 image attached") || !strings.Contains(plain, "[Image #1]") {
		t.Fatalf("image row missing: %s", plain)
	}
	m.cmdPaste("clear")
	if len(m.draftImages) != 0 {
		t.Fatal("draft images not cleared")
	}
	if strings.Contains(m.input.Value(), "[Image #1]") {
		t.Fatalf("expected chip cleared from input, got %q", m.input.Value())
	}
}

func TestPasteLocalImagePathInsertsChipAndAtomicBackspace(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	imgPath := filepath.Join(t.TempDir(), "rex-clipboard-test.png")
	if err := os.WriteFile(imgPath, testPNGBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	m.input.SetValue("你可以识别图片么")
	m.Update(tea.PasteMsg{Content: imgPath})

	if len(m.draftImages) != 1 {
		t.Fatalf("draftImages = %d, want 1", len(m.draftImages))
	}
	if m.draftImages[0].MIMEType != "image/png" || m.draftImages[0].Path != "rex-clipboard-test.png" {
		t.Fatalf("unexpected attachment metadata: %+v", m.draftImages[0])
	}
	if got := m.input.Value(); got != "你可以识别图片么 [Image #1] " {
		t.Fatalf("input value = %q, want %q", got, "你可以识别图片么 [Image #1] ")
	}
	if strings.Contains(m.input.Value(), "rex-clipboard-test.png") {
		t.Fatalf("raw temp path leaked into input: %q", m.input.Value())
	}

	// Single Backspace removes the entire [Image #1] chip and its draft attachment.
	m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	if len(m.draftImages) != 0 {
		t.Fatalf("expected atomic chip backspace to remove draft image, got %d", len(m.draftImages))
	}
	if got := m.input.Value(); got != "你可以识别图片么 " {
		t.Fatalf("input after atomic backspace = %q, want %q", got, "你可以识别图片么 ")
	}
}

func TestPasteAbsolutePathDoesNotTriggerUnknownSlashCommand(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	nonExistentPath := "/var/folders/42/tmp/rex-clipboard-missing.png"
	if isSlashCommandInput(nonExistentPath) {
		t.Fatalf("absolute path %q must not be parsed as slash command", nonExistentPath)
	}
	if !isSlashCommandInput("/help") || !isSlashCommandInput("/paste clear") {
		t.Fatal("valid slash commands must still be recognized")
	}

	m.input.SetValue(nonExistentPath)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	transcript := xansi.Strip(m.vp.GetContent())
	if strings.Contains(transcript, "Unknown command") {
		t.Fatalf("absolute path triggered Unknown command:\n%s", transcript)
	}
}

func TestRenderUserMessageHighlightsImageChip(t *testing.T) {
	lines := renderUserMessage("看看这张图 [Image #1] 里面写了什么", 80)
	plain := xansi.Strip(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "❯ 看看这张图 [Image #1] 里面写了什么") {
		t.Fatalf("rendered user message missing chip: %q", plain)
	}
}

func TestClipboardImageErrorIsToast(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	before := len(m.entries)
	m.Update(clipboardImageMsg{err: errClipboardTest{}})
	if len(m.entries) != before {
		t.Fatalf("image error entered the transcript: %+v", m.entries[before:])
	}
	if !strings.Contains(m.toast, "Image paste") {
		t.Fatalf("image error toast = %q", m.toast)
	}
}

type errClipboardTest struct{}

func (errClipboardTest) Error() string { return "no image" }
