package security

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/zhimoe/mote/internal/config"
)

// normalizeCommandForCheck lowercases a shell command, strips simple quote and
// backslash obfuscation, and collapses whitespace.
func normalizeCommandForCheck(cmd string) string {
	var b strings.Builder
	b.Grow(len(cmd))
	prevSpace := true
	for _, r := range cmd {
		switch r {
		case '"', '\'', '\\':
			continue
		case ' ', '\t', '\r', '\n':
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		default:
			b.WriteRune(r)
			prevSpace = false
		}
	}
	return strings.ToLower(strings.TrimSpace(b.String()))
}

func commandBase(tok string) string {
	t := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(tok)), "\\", "/")
	if _, last, ok := strings.CutLast(t, "/"); ok {
		t = last
	}
	return strings.TrimSuffix(t, ".exe")
}

func skipCommandWrappers(toks []string) int {
	i := 0
	for i < len(toks) {
		t := toks[i]
		base := commandBase(t)
		switch base {
		case "sudo":
			i++
			for i < len(toks) {
				if toks[i] == "--" {
					i++
					break
				}
				if strings.HasPrefix(toks[i], "-") {
					flag := toks[i]
					i++
					if slices.Contains([]string{"-u", "-g", "-C", "-h", "-p", "-U", "-r", "-t", "-D", "-R", "-T"}, flag) && i < len(toks) {
						i++
					}
				} else if strings.Contains(toks[i], "=") && !strings.HasPrefix(toks[i], "=") {
					i++
				} else {
					break
				}
			}
			continue
		case "env":
			envStart := i
			i++
			for i < len(toks) {
				if toks[i] == "--" {
					i++
					break
				}
				if strings.HasPrefix(toks[i], "-") {
					flag := toks[i]
					if flag == "-S" || flag == "--split-string" || strings.HasPrefix(flag, "-S") || strings.HasPrefix(flag, "--split-string=") {
						// Leave `env -S ...` for shellInlineCode so the split payload is classified as shell code.
						return envStart
					}
					i++
					if slices.Contains([]string{"-u", "-C", "--unset", "--chdir"}, flag) && i < len(toks) {
						i++
					}
				} else if strings.Contains(toks[i], "=") && !strings.HasPrefix(toks[i], "=") {
					i++
				} else {
					break
				}
			}
			continue
		case "exec":
			i++
			for i < len(toks) {
				if toks[i] == "--" {
					i++
					break
				}
				if strings.HasPrefix(toks[i], "-") {
					flag := toks[i]
					i++
					if flag == "-a" && i < len(toks) {
						i++
					}
				} else {
					break
				}
			}
			continue
		case "command", "builtin":
			j := i + 1
			lookupOnly := false
			for j < len(toks) {
				if toks[j] == "--" {
					j++
					break
				}
				if strings.HasPrefix(toks[j], "-") {
					if strings.ContainsAny(toks[j][1:], "vV") {
						lookupOnly = true
					}
					j++
				} else {
					break
				}
			}
			if lookupOnly {
				return i
			}
			i = j
			continue
		case "time":
			timeStart := i
			i++
			for i < len(toks) {
				if toks[i] == "--" {
					i++
					break
				}
				if strings.HasPrefix(toks[i], "-") {
					flag := toks[i]
					if flag == "-o" || flag == "--output" || strings.HasPrefix(flag, "--output=") {
						if i+1 < len(toks) && gitMetadataWordPattern.MatchString(toks[min(i+1, len(toks)-1)]) || gitMetadataWordPattern.MatchString(flag) {
							return timeStart
						}
					}
					i++
					if slices.Contains([]string{"-f", "-o", "--format", "--output"}, flag) && i < len(toks) {
						i++
					}
				} else {
					break
				}
			}
			continue
		case "nohup", "setsid":
			i++
			for i < len(toks) {
				if toks[i] == "--" {
					i++
					break
				}
				if strings.HasPrefix(toks[i], "-") {
					i++
				} else {
					break
				}
			}
			continue
		case "timeout":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				flag := toks[i]
				if flag == "--" {
					i++
					break
				}
				i++
				if slices.Contains([]string{"-s", "--signal", "-k", "--kill-after"}, flag) && i < len(toks) {
					i++
				}
			}
			// Skip the duration positional argument.
			if i < len(toks) {
				i++
			}
			continue
		case "nice":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				flag := toks[i]
				if flag == "--" {
					i++
					break
				}
				i++
				if slices.Contains([]string{"-n", "--adjustment"}, flag) && i < len(toks) {
					i++
				}
			}
			continue
		case "ionice":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				flag := toks[i]
				if flag == "--" {
					i++
					break
				}
				i++
				if slices.Contains([]string{"-c", "-n", "-p", "-P", "-u"}, flag) && i < len(toks) {
					i++
				}
			}
			continue
		case "stdbuf":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				flag := toks[i]
				if flag == "--" {
					i++
					break
				}
				i++
				if slices.Contains([]string{"-i", "-o", "-e"}, flag) && i < len(toks) {
					i++
				}
			}
			continue
		case "xargs":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				flag := toks[i]
				if flag == "--" {
					i++
					break
				}
				i++
				if slices.Contains([]string{"-n", "-P", "-I", "-J", "-L", "-s", "-d", "-E", "-a", "--max-args", "--max-procs", "--replace", "--max-lines", "--max-chars", "--delimiter", "--eof", "--arg-file"}, flag) && i < len(toks) {
					i++
				}
			}
			continue
		}
		if strings.Contains(t, "=") && !strings.HasPrefix(t, "=") {
			i++
			continue
		}
		break
	}
	return i
}

func splitCommandSegments(norm string) []string {
	return strings.FieldsFunc(norm, func(r rune) bool {
		return strings.ContainsRune(";&|()", r)
	})
}

func isDangerousRmTarget(raw string) bool {
	t := raw
	for strings.Contains(t, "//") {
		t = strings.ReplaceAll(t, "//", "/")
	}
	for len(t) > 1 && strings.HasSuffix(t, "/.") {
		t = t[:len(t)-2]
	}
	switch t {
	case "/", "/*", "~", "~/", "~/*", "$home", "$home/", "$home/*", "${home}", "${home}/", "${home}/*":
		return true
	}
	return false
}

func hasDestructiveRm(norm string) bool {
	for _, seg := range splitCommandSegments(norm) {
		toks := strings.Fields(seg)
		if len(toks) < 3 {
			continue
		}
		i := skipCommandWrappers(toks)
		if i >= len(toks) || (toks[i] != "rm" && !strings.HasSuffix(toks[i], "/rm")) {
			continue
		}
		var recursive, force, dangerousTarget bool
		for _, t := range toks[i+1:] {
			switch {
			case t == "--recursive":
				recursive = true
			case t == "--force":
				force = true
			case strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--"):
				if strings.ContainsRune(t, 'r') {
					recursive = true
				}
				if strings.ContainsRune(t, 'f') {
					force = true
				}
			default:
				if isDangerousRmTarget(t) {
					dangerousTarget = true
				}
			}
		}
		if recursive && force && dangerousTarget {
			return true
		}
	}
	return false
}

func hasDestructiveGit(norm string) (string, bool) {
	for _, seg := range splitCommandSegments(norm) {
		toks := strings.Fields(seg)
		i := skipCommandWrappers(toks)
		if i >= len(toks) || (toks[i] != "git" && !strings.HasSuffix(toks[i], "/git")) {
			continue
		}
		j := i + 1
		for j < len(toks) && strings.HasPrefix(toks[j], "-") {
			flag := toks[j]
			j++
			if slices.Contains([]string{"-c", "-C", "--git-dir", "--work-tree"}, flag) && j < len(toks) {
				j++
			}
		}
		if j >= len(toks) {
			continue
		}
		sub := toks[j]
		rest := toks[j+1:]
		switch sub {
		case "reset":
			if slices.Contains(rest, "--hard") {
				return "destructive `git reset --hard` discards uncommitted changes", true
			}
		case "clean":
			for _, r := range rest {
				if strings.HasPrefix(r, "-") && !strings.HasPrefix(r, "--") && strings.ContainsRune(r, 'f') && strings.ContainsRune(r, 'd') {
					return "destructive `git clean -fd` deletes untracked files", true
				}
			}
		case "push":
			if slices.Contains(rest, "--force") || slices.Contains(rest, "-f") {
				return "force-push rewrites remote repository history", true
			}
		case "checkout":
			if slices.Contains(rest, "--") && slices.Contains(rest, ".") {
				return "destructive `git checkout` discards working tree edits", true
			}
		}
	}
	return "", false
}

// classifyDestructiveCommand identifies destructive but non-catastrophic shell
// operations. Auto mode asks before running them; plan mode blocks them,
// and yolo skips the prompt unless an explicit rule or sensitive check matches.
func classifyDestructiveCommand(cmd string) (string, bool) {
	return classifyDestructiveCommandDepth(cmd, 0)
}

func classifyDestructiveCommandDepth(cmd string, depth int) (string, bool) {
	if depth > 4 || strings.TrimSpace(cmd) == "" {
		return "", false
	}
	norm := normalizeCommandForCheck(cmd)
	if hasDestructiveRm(norm) {
		return "recursive forced deletion of root or home directory", true
	}
	if why, dangerous := hasDestructiveGit(norm); dangerous {
		return why, true
	}
	for _, stmt := range splitShellStatements(lexShellCommand(cmd)) {
		i := skipCommandWrappers(stmt)
		if i >= len(stmt) {
			continue
		}
		if code, ok := shellInlineCode(stmt[i:]); ok {
			if why, dangerous := classifyDestructiveCommandDepth(code, depth+1); dangerous {
				return why, true
			}
		} else if commandBase(stmt[i]) == "eval" && i+1 < len(stmt) {
			if why, dangerous := classifyDestructiveCommandDepth(strings.Join(stmt[i+1:], " "), depth+1); dangerous {
				return why, true
			}
		}
	}
	return "", false
}

// gitMetadataWordPattern matches a `.git` path component or user Git config
// (`~/.gitconfig`, `~/.config/git`) embedded in a shell word.
var gitMetadataWordPattern = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_.-])(?:\.git|\.gitconfig|\.config/git)(?:/|$|[^A-Za-z0-9_.-])`)

// isGitMetadataPath reports whether a filesystem path points at or inside a
// `.git` metadata directory (or the `.git` pointer file used by worktrees).
func isGitMetadataPath(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	return gitMetadataWordPattern.MatchString(policyPath(path))
}

type shellToken struct {
	text string
	op   bool
}

// lexShellCommand is a small shell-aware tokenizer used for deterministic
// protected-path checks. It understands quoting, comments, escapes, and the
// redirection/control operators that matter for the policy boundary.
func lexShellCommand(cmd string) []shellToken {
	var out []shellToken
	var word strings.Builder
	hasWord := false
	flush := func() {
		if hasWord {
			out = append(out, shellToken{text: word.String()})
			word.Reset()
			hasWord = false
		}
	}
	runes := []rune(cmd)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch c {
		case ' ', '\t', '\r':
			flush()
		case '\n':
			flush()
			out = append(out, shellToken{text: "\n", op: true})
		case '#':
			if !hasWord {
				for i+1 < len(runes) && runes[i+1] != '\n' {
					i++
				}
				continue
			}
			word.WriteRune(c)
			hasWord = true
		case '\'':
			hasWord = true
			i++
			for i < len(runes) && runes[i] != '\'' {
				word.WriteRune(runes[i])
				i++
			}
		case '"':
			hasWord = true
			i++
			for i < len(runes) && runes[i] != '"' {
				if runes[i] == '\\' && i+1 < len(runes) {
					next := runes[i+1]
					if next == '"' || next == '\\' || next == '$' || next == '`' {
						word.WriteRune(next)
						i += 2
						continue
					}
					if next == '\n' {
						i += 2
						continue
					}
				}
				word.WriteRune(runes[i])
				i++
			}
		case '\\':
			if i+1 < len(runes) {
				if runes[i+1] == '\n' {
					i++
					continue
				}
				hasWord = true
				word.WriteRune(runes[i+1])
				i++
				continue
			}
			hasWord = true
			word.WriteRune(c)
		case ';', '&', '|', '(', ')':
			flush()
			if (c == '&' || c == '|') && i+1 < len(runes) && runes[i+1] == c {
				out = append(out, shellToken{text: string([]rune{c, c}), op: true})
				i++
				continue
			}
			out = append(out, shellToken{text: string(c), op: true})
		case '<', '>':
			flush()
			op := string(c)
			if i+1 < len(runes) && (runes[i+1] == c || (c == '>' && runes[i+1] == '|')) {
				op = string([]rune{c, runes[i+1]})
				i++
			}
			out = append(out, shellToken{text: op, op: true})
		default:
			word.WriteRune(c)
			hasWord = true
		}
	}
	flush()
	return out
}

func splitShellStatements(toks []shellToken) [][]string {
	var stmts [][]string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			stmts = append(stmts, cur)
			cur = nil
		}
	}
	for _, tok := range toks {
		if tok.op {
			switch tok.text {
			case ";", "&&", "||", "|", "&", "(", ")", "\n":
				flush()
			}
			continue
		}
		cur = append(cur, tok.text)
	}
	flush()
	return stmts
}

func shellSegmentReferencesGit(words []string) bool {
	for _, w := range words {
		if gitMetadataWordPattern.MatchString(w) {
			return true
		}
	}
	return false
}

func isStrictlyReadOnlyFindExecSubcommand(sub []string) bool {
	if len(sub) == 0 {
		return false
	}
	cmd := commandBase(sub[0])
	rest := sub[1:]
	switch cmd {
	case "rg":
		for _, a := range rest {
			low := strings.ToLower(a)
			if low == "--pre" || strings.HasPrefix(low, "--pre=") {
				return false
			}
		}
		return true
	case "file":
		for _, a := range rest {
			if a == "-C" || a == "--compile" {
				return false
			}
		}
		return true
	case "cat", "wc", "head", "tail", "grep", "egrep", "fgrep",
		"stat", "ls", "du", "sha256sum", "shasum", "md5", "md5sum", "cksum",
		"basename", "dirname", "readlink", "realpath",
		"echo", "printf", "nl", "tr", "cut", "diff", "cmp":
		return true
	default:
		return false
	}
}

func findInvocationMutates(args []string) bool {
	for i := 0; i < len(args); i++ {
		low := strings.ToLower(args[i])
		switch low {
		case "-delete", "-fprint", "-fprint0", "-fprintf", "-fls":
			return true
		case "-exec", "-execdir", "-ok", "-okdir":
			start := i + 1
			end := start
			for end < len(args) && args[end] != ";" && args[end] != "+" {
				end++
			}
			sub := args[start:end]
			subIdx := skipCommandWrappers(sub)
			if subIdx >= len(sub) || !isStrictlyReadOnlyFindExecSubcommand(sub[subIdx:]) {
				return true
			}
			i = end
		}
	}
	return false
}

func shellInlineCode(words []string) (string, bool) {
	if len(words) == 0 {
		return "", false
	}
	cmd := commandBase(words[0])
	args := words[1:]
	switch cmd {
	case "env":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				break
			}
			if a == "-S" || a == "--split-string" {
				if i+1 < len(args) {
					return strings.Join(args[i+1:], " "), true
				}
				return "", false
			}
			if rest, ok := strings.CutPrefix(a, "-S"); ok && rest != "" {
				return strings.Join(append([]string{rest}, args[i+1:]...), " "), true
			}
			if rest, ok := strings.CutPrefix(a, "--split-string="); ok {
				return strings.Join(append([]string{rest}, args[i+1:]...), " "), true
			}
			if slices.Contains([]string{"-u", "-C", "--unset", "--chdir"}, a) {
				i++
			}
		}
	case "sh", "bash", "zsh", "dash", "ksh", "fish", "ash":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "-o" || a == "+o" || a == "-O" || a == "+O" || a == "--rcfile" || a == "--init-file" {
				i++
				continue
			}
			if a == "--" || (!strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "+")) {
				break
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c') {
				if i+1 < len(args) {
					return strings.Join(args[i+1:], " "), true
				}
				return "", false
			}
		}
	case "pwsh", "powershell":
		for i := 0; i < len(args); i++ {
			a := strings.ToLower(args[i])
			if (a == "-command" || a == "-c" || a == "--command") && i+1 < len(args) {
				return strings.Join(args[i+1:], " "), true
			}
		}
	case "cmd":
		for i := 0; i < len(args); i++ {
			a := strings.ToLower(args[i])
			if (a == "/c" || a == "/k") && i+1 < len(args) {
				return strings.Join(args[i+1:], " "), true
			}
		}
	}
	return "", false
}

func interpreterWriteMarkers(segment string) bool {
	compact := strings.NewReplacer("'", "", `"`, "", " ", "", "\t", "").Replace(strings.ToLower(segment))
	for _, marker := range []string{
		"write", "append", "truncate", "unlink", "remove", "rename", "replace",
		"copyfile", "rmtree", "rmsync", "rmdir", "file_put_contents", "fwrite",
		"createwritestream", "shutil.", "mkdir",
	} {
		if strings.Contains(compact, marker) {
			return true
		}
	}
	if strings.Contains(compact, "open(") || strings.Contains(compact, "opensync(") || strings.Contains(compact, "fdopen(") {
		for _, mode := range []string{
			",w", ",a", ",r+", ",w+", ",a+",
			"mode=w", "mode=a", "mode=r+", "mode=w+", "mode=a+",
			".open(w)", ".open(a)", ".open(r+)", ".open(w+)", ".open(a+)",
		} {
			if strings.Contains(compact, mode) {
				return true
			}
		}
	}
	return false
}

func hasInPlaceFlag(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "--") {
			if strings.HasPrefix(strings.ToLower(a), "--in-place") {
				return true
			}
			continue
		}
		if !strings.HasPrefix(a, "-") || len(a) < 2 {
			continue
		}
		// Short flag cluster: -i, -pi, -i.bak, -ni, ...
		if strings.ContainsRune(a[1:], 'i') {
			return true
		}
	}
	return false
}

func gitGlobalOptionTakesValue(w string) bool {
	switch w {
	case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--config-env", "--super-prefix":
		return true
	}
	return false
}

func gitConfigInvocationWrites(rest []string) bool {
	readMode, writeMode := false, false
	var positional []string
	for i := 0; i < len(rest); i++ {
		raw := rest[i]
		t := strings.ToLower(raw)
		switch {
		case t == "--get" || t == "--get-all" || t == "--get-regexp" || t == "--get-urlmatch" ||
			t == "--get-color" || t == "--get-colorbool" || t == "--list" || t == "-l" ||
			t == "--show-origin" || t == "--show-scope" || t == "--name-only" || t == "--show-names":
			readMode = true
		case t == "--unset" || t == "--unset-all" || t == "--add" || t == "--replace-all" ||
			t == "--rename-section" || t == "--remove-section" || t == "--edit" || t == "-e":
			writeMode = true
		case t == "-f" || t == "--file" || t == "--blob" || t == "--type" || t == "--default" || t == "--comment" || t == "--value":
			i++
		case strings.HasPrefix(t, "--get=") || strings.HasPrefix(t, "--get-all=") ||
			strings.HasPrefix(t, "--get-regexp=") || strings.HasPrefix(t, "--get-urlmatch=") ||
			strings.HasPrefix(t, "--get-color=") || strings.HasPrefix(t, "--get-colorbool="):
			readMode = true
		case strings.HasPrefix(t, "--file=") || strings.HasPrefix(t, "--blob=") ||
			strings.HasPrefix(t, "--type=") || strings.HasPrefix(t, "--default=") ||
			strings.HasPrefix(t, "--comment=") || strings.HasPrefix(t, "--value="):
			// Flag with attached value; no positional key/value.
		case strings.HasPrefix(t, "-f") && len(t) > 2:
			// -f<file> attached value.
		case strings.HasPrefix(t, "--unset") || strings.HasPrefix(t, "--add=") || strings.HasPrefix(t, "--replace-all=") ||
			strings.HasPrefix(t, "--rename-section=") || strings.HasPrefix(t, "--remove-section="):
			writeMode = true
		case strings.HasPrefix(t, "-") && t != "-":
			// Boolean or formatting flag.
		default:
			positional = append(positional, raw)
		}
	}
	if writeMode {
		return true
	}
	if readMode {
		return false
	}
	return len(positional) >= 2
}

func isMutatingGitConfigCommand(words []string) bool {
	if len(words) == 0 || commandBase(words[0]) != "git" {
		return false
	}
	i := 1
	for i < len(words) {
		w := words[i]
		if !strings.HasPrefix(w, "-") {
			break
		}
		if gitGlobalOptionTakesValue(w) {
			i += 2
			continue
		}
		i++
	}
	if i >= len(words) || !strings.EqualFold(words[i], "config") {
		return false
	}
	return gitConfigInvocationWrites(words[i+1:])
}

func mutatingCommandTouchesGit(words []string, i int) (string, bool) {
	if !shellSegmentReferencesGit(words[i:]) {
		return "", false
	}
	cmd := commandBase(words[i])
	args := words[i+1:]
	segment := strings.Join(words[i:], " ")
	switch cmd {
	case "tee", "cp", "mv", "install", "ln", "link", "rm", "unlink", "touch", "truncate",
		"mkdir", "rmdir", "chmod", "chown", "chgrp", "dd", "patch", "rsync", "scp",
		"ed", "ex", "vi", "vim", "nvim", "nano", "emacs", "sponge":
		return "shell command modifies protected Git metadata", true
	case "sed":
		if hasInPlaceFlag(args) {
			return "shell command modifies protected Git metadata", true
		}
		return "", false
	case "perl", "ruby":
		if hasInPlaceFlag(args) || interpreterWriteMarkers(segment) {
			return "shell command modifies protected Git metadata", true
		}
		return "", false
	case "awk", "gawk", "mawk":
		for _, a := range args {
			l := strings.ToLower(a)
			if l == "-i" || strings.HasPrefix(l, "--in-place") || strings.Contains(l, "inplace") {
				return "shell command modifies protected Git metadata", true
			}
		}
		if interpreterWriteMarkers(segment) {
			return "shell command modifies protected Git metadata", true
		}
		return "", false
	case "find":
		if findInvocationMutates(args) {
			return "shell command modifies protected Git metadata", true
		}
		return "", false
	}
	if cmd == "python" || strings.HasPrefix(cmd, "python") || strings.HasPrefix(cmd, "pypy") ||
		cmd == "node" || cmd == "nodejs" || cmd == "deno" || cmd == "bun" ||
		cmd == "php" || cmd == "lua" || cmd == "luajit" {
		if interpreterWriteMarkers(segment) {
			return "shell command modifies protected Git metadata", true
		}
	}
	return "", false
}

func classifyProtectedGitCommandDepth(cmd string, depth int) (string, bool) {
	if depth > 4 || strings.TrimSpace(cmd) == "" {
		return "", false
	}
	toks := lexShellCommand(cmd)
	if len(toks) == 0 {
		return "", false
	}
	for i, tok := range toks {
		if !tok.op || (tok.text != ">" && tok.text != ">>" && tok.text != ">|") {
			continue
		}
		if i+1 < len(toks) && !toks[i+1].op && gitMetadataWordPattern.MatchString(toks[i+1].text) {
			return "shell redirection writes protected Git metadata", true
		}
	}
	for _, stmt := range splitShellStatements(toks) {
		i := skipCommandWrappers(stmt)
		if i >= len(stmt) {
			continue
		}
		if isMutatingGitConfigCommand(stmt[i:]) {
			return "command modifies protected Git configuration", true
		}
		if code, ok := shellInlineCode(stmt[i:]); ok {
			if why, matched := classifyProtectedGitCommandDepth(code, depth+1); matched {
				return why, true
			}
			continue
		}
		if commandBase(stmt[i]) == "eval" && i+1 < len(stmt) {
			joined := strings.Join(stmt[i+1:], " ")
			if why, matched := classifyProtectedGitCommandDepth(joined, depth+1); matched {
				return why, true
			}
			if gitMetadataWordPattern.MatchString(joined) {
				return "shell eval references protected Git metadata", true
			}
			continue
		}
		if why, matched := mutatingCommandTouchesGit(stmt, i); matched {
			return why, true
		}
	}
	return "", false
}

// classifyProtectedGitCommand detects shell writes to `.git` metadata
// (configuration, hooks, and other direct metadata files). Reads such as
// `cat .git/config`, `git status`, or `git config --list` remain allowed.
// This boundary holds in every permission mode, including yolo.
func classifyProtectedGitCommand(cmd string) (string, bool) {
	return classifyProtectedGitCommandDepth(cmd, 0)
}

var credentialCommandPatterns = []struct {
	pattern string
	reason  string
}{
	{"mcp-auth.json", "command accesses stored MCP OAuth tokens (`mcp-auth.json`)"},
	{"mcp-credentials", "command accesses stored MCP OAuth credentials (`mcp-credentials`)"},
	{"mcp-oauth", "command accesses stored MCP OAuth credentials (`mcp-oauth`)"},
	{"auth.json", "command accesses stored API credentials (`auth.json`)"},
	{"/.ssh/id_", "command accesses private SSH keys"},
	{"id_rsa", "command accesses private SSH key (`id_rsa`)"},
	{"id_ed25519", "command accesses private SSH key (`id_ed25519`)"},
	{".aws/credentials", "command accesses AWS credentials"},
	{".kube/config", "command accesses Kubernetes credentials"},
	{".netrc", "command accesses `.netrc` credentials"},
	{".config/mote/credentials.json", "command accesses stored Mote credentials"},
}

// classifyCredentialCommand detects shell commands that touch credential stores.
// These run as sensitive operations and still require approval in yolo mode.
func classifyCredentialCommand(cmd string) (string, bool) {
	norm := normalizeCommandForCheck(cmd)
	for _, entry := range credentialCommandPatterns {
		if strings.Contains(norm, entry.pattern) {
			return entry.reason, true
		}
	}
	return "", false
}

// sensitivePathReason classifies credential files, SSH keys, dotenv secrets,
// agent configuration stores, and Git metadata. Writes to these paths require
// approval in every mode, including yolo.
func sensitivePathReason(abs string) (string, bool) {
	base := strings.ToLower(filepath.Base(abs))
	slash := strings.ToLower(filepath.ToSlash(abs))
	if dir := config.ConfigDir(); dir != "" {
		if absDir, err := filepath.Abs(dir); err == nil {
			dir = resolveCanonicalPath("", absDir)
		}
		if isPathWithinDir(dir, abs) {
			if slices.Contains([]string{
				"auth.json", "mcp-auth.json", "trust.json", "settings.json",
				"mcp.json", "models.json", "credentials.json",
			}, base) ||
				isPathWithinDir(filepath.Join(dir, "mcp-credentials"), abs) ||
				isPathWithinDir(filepath.Join(dir, "mcp-oauth"), abs) {
				return "modifies protected agent credential or configuration store (" + base + ")", true
			}
		}
	}
	if dataDir := config.DefaultDataDir(); dataDir != "" {
		if absDir, err := filepath.Abs(dataDir); err == nil {
			dataDir = resolveCanonicalPath("", absDir)
		}
		if isPathWithinDir(filepath.Join(dataDir, "mcp-oauth"), abs) {
			return "modifies protected MCP OAuth credential store (" + base + ")", true
		}
	}
	if strings.Contains(slash, "/mcp-oauth/") {
		return "modifies protected MCP OAuth credential store (" + base + ")", true
	}
	if strings.Contains(slash, "/.ssh/") || slices.Contains([]string{"id_rsa", "id_ed25519", "authorized_keys"}, base) {
		return "touches SSH key or configuration (" + base + ")", true
	}
	if strings.Contains(slash, "/.aws/credentials") || strings.Contains(slash, "/.kube/config") ||
		strings.Contains(slash, "/.gnupg/") || base == ".netrc" {
		return "touches cloud or credential configuration (" + base + ")", true
	}
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		if !strings.HasSuffix(base, ".example") && !strings.HasSuffix(base, ".sample") && !strings.HasSuffix(base, ".template") {
			return "touches environment secret file (" + base + ")", true
		}
	}
	if base == ".gitconfig" || strings.Contains(slash, "/.config/git/") || strings.HasSuffix(slash, "/.config/git") ||
		slices.Contains(strings.Split(strings.TrimPrefix(slash, "/"), "/"), ".git") ||
		strings.Contains(slash, "/.git/hooks/") || strings.HasSuffix(slash, "/.git/config") {
		return "modifies protected Git metadata", true
	}
	return "", false
}

func isPathWithinDir(baseDir, candidate string) bool {
	if baseDir == "" || candidate == "" {
		return false
	}
	b := filepath.Clean(baseDir)
	c := filepath.Clean(candidate)
	if runtime.GOOS == "windows" {
		b = strings.ToLower(b)
		c = strings.ToLower(c)
	}
	rel, err := filepath.Rel(b, c)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func systemTempRoots() []string {
	var roots []string
	if tmp := os.TempDir(); tmp != "" {
		if info, err := os.Stat(tmp); err == nil && info.IsDir() {
			roots = append(roots, resolveCanonicalPath("", tmp))
		}
	}
	if runtime.GOOS != "windows" {
		for _, dir := range []string{"/tmp", "/var/tmp"} {
			if info, err := os.Stat(dir); err == nil && info.IsDir() {
				root := resolveCanonicalPath("", dir)
				if !slices.Contains(roots, root) {
					roots = append(roots, root)
				}
			}
		}
	}
	return roots
}

// IsSystemTempPath reports whether target resolves strictly inside a system
// temporary directory (such as /tmp, /var/tmp, or os.TempDir()).
func IsSystemTempPath(workspace, target string) bool {
	if strings.TrimSpace(target) == "" {
		return false
	}
	canon := resolveCanonicalPath(workspace, target)
	for _, root := range systemTempRoots() {
		if canon != root && isPathWithinDir(root, canon) {
			return true
		}
	}
	return false
}

func isNewSystemTempFile(workspace, target string) bool {
	canon := resolveCanonicalPath(workspace, target)
	if _, err := os.Lstat(canon); err == nil {
		return false
	}
	return IsSystemTempPath(workspace, target)
}

// IsSensitiveWorkspacePath reports whether a workspace-relative or absolute path
// resolves to a sensitive file (such as .env, SSH keys, credentials, or .git metadata).
func IsSensitiveWorkspacePath(workspace, target string) bool {
	if strings.TrimSpace(target) == "" {
		return false
	}
	canon := resolveCanonicalPath(workspace, target)
	_, sensitive := sensitivePathReason(canon)
	return sensitive
}

var taintEgressBinaries = []string{
	"curl", "wget", "http", "https", "aria2c", "axel", "fetch",
	"ssh", "scp", "sftp", "rsync", "ftp", "tftp", "telnet",
	"nc", "ncat", "netcat", "socat", "openssl",
	"dig", "nslookup", "host", "ping", "traceroute", "whois",
	"gh", "glab", "aws", "gcloud", "az", "kubectl", "helm", "terraform",
	"docker", "podman", "fly", "flyctl", "vercel", "netlify", "wrangler", "supabase",
	"invoke-webrequest", "iwr", "invoke-restmethod", "irm", "certutil", "bitsadmin",
	"sendmail", "mail", "mailx", "mutt",
}

var taintDotEnvPattern = regexp.MustCompile(`(?i)(?:^|[\s/="'` + "`" + `])\.env(?:\.[A-Za-z0-9_.-]+)?(?:$|[\s"'` + "`" + `])`)

// ClassifyShellTaintRisk checks whether a shell command running in a tainted turn
// accesses secret/environment stores or performs network egress. Local build/test/lint
// commands (such as `go test`, `pytest`, `npm test`, `git status`) return false so
// auto mode does not deadlock local verification after web_fetch or read-only MCP.
func ClassifyShellTaintRisk(cmd string, sandboxNoNetwork bool) (string, bool) {
	return classifyShellTaintRiskDepth(cmd, sandboxNoNetwork, 0)
}

func classifyShellTaintRiskDepth(cmd string, sandboxNoNetwork bool, depth int) (string, bool) {
	if depth > 4 || strings.TrimSpace(cmd) == "" {
		return "", false
	}
	if reason, ok := classifyCredentialCommand(cmd); ok {
		return reason, true
	}
	norm := normalizeCommandForCheck(cmd)
	for _, secretMarker := range []string{
		"/.ssh", "/.aws", "/.gnupg", "/.kube", ".netrc", ".npmrc", ".pypirc", "mcp-oauth",
		"/etc/shadow", "find-generic-password", "find-internet-password",
	} {
		if strings.Contains(norm, secretMarker) {
			return "command references secret or credential path (" + secretMarker + ")", true
		}
	}
	for match := range strings.FieldsSeq(norm) {
		base := filepath.Base(strings.Trim(match, "=:;'\"`()<>"))
		if base == ".env" || (strings.HasPrefix(base, ".env.") &&
			!strings.HasSuffix(base, ".example") &&
			!strings.HasSuffix(base, ".sample") &&
			!strings.HasSuffix(base, ".template")) {
			return "command references secret environment file (" + base + ")", true
		}
	}
	if taintDotEnvPattern.MatchString(cmd) {
		lower := strings.ToLower(cmd)
		if !strings.Contains(lower, ".env.example") && !strings.Contains(lower, ".env.sample") && !strings.Contains(lower, ".env.template") {
			return "command references secret environment file (.env)", true
		}
	}

	toks := lexShellCommand(cmd)
	for _, stmt := range splitShellStatements(toks) {
		if len(stmt) == 0 {
			continue
		}
		firstBase := commandBase(stmt[0])
		if firstBase == "printenv" || (firstBase == "env" && len(stmt) == 1) ||
			(firstBase == "export" && slices.Contains(stmt[1:], "-p")) ||
			(firstBase == "set" && len(stmt) == 1) {
			return "command dumps environment variables", true
		}
		i := skipCommandWrappers(stmt)
		if i >= len(stmt) {
			// Bare `env` or `env -0` with no subcommand dumps all environment variables.
			if slices.Contains([]string{"env", "printenv"}, firstBase) {
				return "command dumps environment variables", true
			}
			continue
		}
		if code, ok := shellInlineCode(stmt[i:]); ok {
			if why, risky := classifyShellTaintRiskDepth(code, sandboxNoNetwork, depth+1); risky {
				return why, true
			}
			continue
		}
		if commandBase(stmt[i]) == "eval" {
			return "command uses dynamic shell eval", true
		}
		if sandboxNoNetwork {
			continue
		}
		if why, risky := classifyStatementNetworkEgress(stmt[i:]); risky {
			return why, true
		}
	}
	if !sandboxNoNetwork {
		if strings.Contains(norm, "/dev/tcp/") || strings.Contains(norm, "/dev/udp/") {
			return "shell /dev/tcp or /dev/udp network redirection", true
		}
	}
	return "", false
}

func classifyStatementNetworkEgress(words []string) (string, bool) {
	if len(words) == 0 {
		return "", false
	}
	bin := commandBase(words[0])
	args := words[1:]
	if slices.Contains(taintEgressBinaries, bin) {
		return "network-egress command `" + bin + "`", true
	}
	switch bin {
	case "git":
		j := 0
		for j < len(args) && strings.HasPrefix(args[j], "-") {
			if gitGlobalOptionTakesValue(args[j]) {
				j += 2
				continue
			}
			j++
		}
		if j < len(args) {
			sub := strings.ToLower(args[j])
			if slices.Contains([]string{"push", "fetch", "pull", "clone", "remote", "submodule", "ls-remote", "send-email", "request-pull"}, sub) {
				return "network git subcommand `git " + sub + "`", true
			}
			if sub == "archive" {
				for _, a := range args[j+1:] {
					if strings.HasPrefix(strings.ToLower(a), "--remote") {
						return "network git subcommand `git archive --remote`", true
					}
				}
			}
		}
	case "npm", "pnpm", "yarn", "bun":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			sub := strings.ToLower(a)
			if slices.Contains([]string{"publish", "login", "adduser", "install", "i", "add", "dlx", "create"}, sub) {
				return "network package-manager command `" + bin + " " + sub + "`", true
			}
			break
		}
	case "npx":
		for _, a := range args {
			l := strings.ToLower(a)
			if l == "-y" || l == "--yes" || strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "git+") {
				return "remote package execution via `npx`", true
			}
		}
	case "pip", "pip3":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			sub := strings.ToLower(a)
			if slices.Contains([]string{"install", "download", "wheel"}, sub) {
				return "network pip command `" + bin + " " + sub + "`", true
			}
			break
		}
	case "uv":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			sub := strings.ToLower(a)
			if slices.Contains([]string{"pip", "add", "sync", "publish", "tool"}, sub) {
				return "network uv command `uv " + sub + "`", true
			}
			break
		}
	case "cargo":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			sub := strings.ToLower(a)
			if slices.Contains([]string{"publish", "login", "install"}, sub) {
				return "network cargo command `cargo " + sub + "`", true
			}
			break
		}
	case "go":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			sub := strings.ToLower(a)
			if sub == "get" {
				return "network Go command `go get`", true
			}
			if sub == "install" || sub == "run" {
				for _, target := range args[1:] {
					if strings.Contains(target, "@") {
						return "remote module execution `go " + sub + "`", true
					}
				}
			}
			break
		}
	}

	if bin == "python" || strings.HasPrefix(bin, "python") || strings.HasPrefix(bin, "pypy") ||
		bin == "node" || bin == "nodejs" || bin == "deno" || bin == "bun" ||
		bin == "ruby" || bin == "perl" || bin == "php" {
		joined := strings.ToLower(strings.Join(words, " "))
		compact := strings.NewReplacer("'", "", `"`, "", " ", "", "\t", "").Replace(joined)
		if strings.Contains(joined, "-m http") || strings.Contains(compact, "-mhttp") {
			return "HTTP server/module invocation via `" + bin + " -m http`", true
		}
		for _, marker := range []string{
			"urllib", "requests.", "importrequests", "httpx", "aiohttp", "socket",
			"http.client", "http.server", "ftplib", "smtplib", "xmlrpc", "websocket",
			"fetch(", "axios", "http.get", "https.get", "http.request", "https.request",
			"net.connect", "net.createconnection", "dgram", "lwp::", "net::http",
			"fsockopen", "curl_init", "http://", "https://",
		} {
			if strings.Contains(compact, marker) {
				return "inline network script via `" + bin + "`", true
			}
		}
	}
	return "", false
}
