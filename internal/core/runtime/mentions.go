package runtime

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/workspace"
)

const (
	maxMentionFiles     = 20
	maxMentionFileBytes = 64 << 10
	maxMentionTotal     = 256 << 10
)

type mentionAttachment struct {
	path    string
	content string
}

// expandMentions reads workspace-relative @path mentions and prefixes the
// prompt with an untrusted-data attachment block. Policy-denied or ask-gated
// files are skipped rather than read.
func (r *Runtime) expandMentions(sessionID, prompt string) (string, map[string]any, []string) {
	mentions := workspace.ParseMentions(prompt)
	if len(mentions) == 0 {
		return prompt, nil, nil
	}
	root, err := os.OpenRoot(r.Config.Workspace)
	if err != nil {
		return prompt, nil, []string{"Could not attach @files: " + err.Error()}
	}
	defer func() { _ = root.Close() }()

	var attached []mentionAttachment
	var skipped []string
	total := 0
	for _, mention := range mentions {
		if len(attached) >= maxMentionFiles {
			skipped = append(skipped, mention.Path+" (too many files)")
			continue
		}
		path, data, reason := r.readMention(root, sessionID, mention.Path)
		if reason != "" {
			skipped = append(skipped, path+" ("+reason+")")
			continue
		}
		if total+len(data) > maxMentionTotal {
			remaining := maxMentionTotal - total
			if remaining <= 0 {
				skipped = append(skipped, path+" (total attachment limit)")
				continue
			}
			data = data[:validUTF8Cut(data[:remaining])]
			data = append(data, []byte("\n… (truncated: total attachment limit)")...)
		}
		total += len(data)
		attached = append(attached, mentionAttachment{path: path, content: string(data)})
	}

	if len(attached) == 0 && len(skipped) == 0 {
		return prompt, nil, nil
	}
	var b strings.Builder
	b.WriteString("<attached-files>\n")
	for _, item := range attached {
		fmt.Fprintf(&b, "<file path=\"%s\">\n", mentionAttr(item.path))
		b.WriteString(security.FrameUntrusted("file:"+item.path, item.content))
		b.WriteString("\n</file>\n")
	}
	for _, reason := range skipped {
		fmt.Fprintf(&b, "<file skipped=\"%s\"/>\n", mentionAttr(reason))
	}
	b.WriteString("</attached-files>\n\n")
	b.WriteString(prompt)

	paths := make([]string, 0, len(attached))
	for _, item := range attached {
		paths = append(paths, item.path)
	}
	meta := map[string]any{
		"original_prompt": prompt,
		"mentions":        paths,
	}
	notices := []string{}
	if len(attached) > 0 {
		notices = append(notices, fmt.Sprintf("Attached %d file(s): %s", len(attached), strings.Join(paths, ", ")))
	}
	if len(skipped) > 0 {
		notices = append(notices, fmt.Sprintf("Skipped %d @file attachment(s)", len(skipped)))
	}
	return b.String(), meta, notices
}

func (r *Runtime) readMention(root *os.Root, sessionID, mention string) (string, []byte, string) {
	for _, candidate := range workspace.MentionCandidates(mention) {
		rel, err := workspace.Relative(r.Config.Workspace, filepath.FromSlash(candidate))
		if err != nil {
			continue
		}
		decision, reason := r.Policy.Evaluate(sessionID, "read_file", protocol.RiskRead, map[string]any{"path": rel})
		if decision != security.DecisionAllow {
			return rel, nil, "blocked by policy: " + reason
		}
		img, err := workspace.Read(root, rel)
		if err != nil {
			return rel, nil, err.Error()
		}
		if !img.Exists {
			continue
		}
		data := img.Data
		if isBinary(data) {
			return rel, nil, "binary file"
		}
		if len(data) > maxMentionFileBytes {
			data = data[:validUTF8Cut(data[:maxMentionFileBytes])]
			data = append(data, []byte("\n… (truncated: 64 KiB file limit)")...)
		}
		text := string(data)
		if r.Redactor != nil {
			text, _ = r.Redactor.RedactString(text)
		}
		return rel, []byte(text), ""
	}
	return mention, nil, "not found in workspace"
}

func isBinary(data []byte) bool {
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	return !utf8.Valid(data)
}

func validUTF8Cut(data []byte) int {
	cut := len(data)
	for cut > 0 && len(data)-cut < utf8.UTFMax && !utf8.Valid(data[:cut]) {
		cut--
	}
	if !utf8.Valid(data[:cut]) {
		return 0
	}
	return cut
}

func mentionAttr(s string) string {
	return strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;").Replace(s)
}
