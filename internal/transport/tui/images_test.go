package tui

import (
	"net/url"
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

func TestClipboardImageDraftAttachmentBarAndClear(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	m.input.SetValue("请分析这张截图")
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
	// Input buffer stays pure user text (no synthetic inline chip tokens).
	if got := m.input.Value(); got != "请分析这张截图" {
		t.Fatalf("input value = %q, want pure text %q", got, "请分析这张截图")
	}
	lines := assertFrameWidth(t, m)
	plain := strings.Join(lines, "\n")
	if !strings.Contains(plain, "1 image attached") || !strings.Contains(plain, "[Image #1]") || !strings.Contains(plain, "clipboard.png") {
		t.Fatalf("attachment bar missing details:\n%s", plain)
	}
	m.cmdPaste("clear")
	if len(m.draftImages) != 0 {
		t.Fatal("draft images not cleared")
	}
	if got := m.input.Value(); got != "请分析这张截图" {
		t.Fatalf("clear mutated user text: %q", got)
	}
}

func TestPasteLocalImagePathAttachesToBarAndEmptyBackspacePops(t *testing.T) {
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
	if got := m.input.Value(); got != "你可以识别图片么" {
		t.Fatalf("input value = %q, want pure user text %q", got, "你可以识别图片么")
	}

	// Backspace when input is non-empty edits text normally and keeps attachment intact.
	m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	if len(m.draftImages) != 1 {
		t.Fatalf("backspace on non-empty input unexpectedly removed draft image")
	}

	// Backspace on empty input pops the last attached image cleanly.
	m.input.SetValue("")
	m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	if len(m.draftImages) != 0 {
		t.Fatalf("expected backspace on empty input to pop draft image, got %d", len(m.draftImages))
	}
}

func TestPasteMultibyteUTF8AndMultilineFastReject(t *testing.T) {
	samples := []string{
		"你好世界",
		"测试一下中文粘贴功能",
		"😀🎉🚀✨",
		`路径\中文\测试`,
		`"带引号\中文测试"`,
		"第一行\n/tmp/not-scanned.png",
		strings.Repeat("a", maxImagePasteInspectBytes+10) + ".png",
	}
	for _, sample := range samples {
		if mightContainImagePath(sample) {
			t.Fatalf("expected fast-reject for %q", sample[:min(len(sample), 40)])
		}
		m, _ := newTestModel(t, "fixture-key")
		m.Update(tea.PasteMsg{Content: sample})
		if len(m.draftImages) != 0 {
			t.Fatalf("sample %q unexpectedly attached image", sample[:min(len(sample), 40)])
		}
		if m.input.Value() != sample {
			t.Fatalf("paste corrupted text: got %q, want %q", m.input.Value(), sample)
		}
	}
}

func TestPasteFileURLWithChineseFilenameAttaches(t *testing.T) {
	m, _ := newTestModel(t, "fixture-key")
	imgPath := filepath.Join(t.TempDir(), "截图 测试.png")
	if err := os.WriteFile(imgPath, testPNGBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	fileURI := (&url.URL{Scheme: "file", Path: imgPath}).String()
	m.Update(tea.PasteMsg{Content: fileURI})
	if len(m.draftImages) != 1 {
		t.Fatalf("expected file:// URI with CJK filename to attach, got %d", len(m.draftImages))
	}
	if m.draftImages[0].Path != "截图 测试.png" {
		t.Fatalf("attached filename = %q", m.draftImages[0].Path)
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
	if !strings.Contains(m.toast, "Image paste:") {
		t.Fatalf("toast = %q", m.toast)
	}
}

type errClipboardTest struct{}

func (errClipboardTest) Error() string { return "no image on clipboard" }
