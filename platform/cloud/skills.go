package cloud

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	maxSkillUploadBytes = 8 << 20
	maxSkillTotalBytes  = 16 << 20
	maxSkillFiles       = 200
	maxSkillMDBytes     = 128 << 10
)

type skillFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

type parsedSkill struct {
	Slug        string
	Name        string
	Description string
	Files       map[string][]byte
	SkillMD     string
	Body        string
}

func parseFrontmatter(text string) (skillFrontmatter, string) {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return skillFrontmatter{}, strings.TrimSpace(normalized)
	}
	rest := normalized[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return skillFrontmatter{}, strings.TrimSpace(normalized)
	}
	header := rest[:end]
	body := rest[end+4:]
	body = strings.TrimPrefix(body, "\n")
	var fm skillFrontmatter
	if err := yaml.Unmarshal([]byte(header), &fm); err != nil {
		return skillFrontmatter{}, strings.TrimSpace(normalized)
	}
	fm.Name = strings.TrimSpace(fm.Name)
	fm.Description = strings.TrimSpace(fm.Description)
	return fm, strings.TrimSpace(body)
}

func slugifySkill(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			// Non-ASCII letters are not safe in MCP/tool identifiers; drop them.
			continue
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 48 {
		out = strings.Trim(out[:48], "-")
	}
	return out
}

func firstParagraph(body string) string {
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return truncateRunes(strings.TrimLeft(line, "-* "), 200)
	}
	return ""
}

func cleanZipPath(name string) (string, bool) {
	name = strings.ReplaceAll(name, "\\", "/")
	for strings.HasPrefix(name, "./") {
		name = strings.TrimPrefix(name, "./")
	}
	if name == "" || strings.HasPrefix(name, "/") {
		return "", false
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsRune(clean, 0) {
		return "", false
	}
	return clean, true
}

func skipZipEntry(name string) bool {
	base := path.Base(name)
	return strings.HasPrefix(name, "__MACOSX/") || base == ".DS_Store" || strings.HasPrefix(base, "._")
}

func parseSkillUpload(filename string, data []byte) (parsedSkill, error) {
	lower := strings.ToLower(strings.TrimSpace(filename))
	var files map[string][]byte
	switch {
	case strings.HasSuffix(lower, ".md"):
		if len(data) > maxSkillMDBytes {
			return parsedSkill{}, errors.New("SKILL.md 超过 128 KiB 限制")
		}
		if !utf8.Valid(data) {
			return parsedSkill{}, errors.New("SKILL.md 必须是 UTF-8 文本")
		}
		files = map[string][]byte{"SKILL.md": data}
	case strings.HasSuffix(lower, ".zip"):
		var err error
		files, err = readZipFiles(data)
		if err != nil {
			return parsedSkill{}, err
		}
	default:
		return parsedSkill{}, errors.New("仅支持上传 .zip 技能包或 SKILL.md / .md 文件")
	}

	// Normalize to a package root that directly contains SKILL.md.
	hasRoot := false
	for p := range files {
		if p == "SKILL.md" {
			hasRoot = true
			break
		}
	}
	if !hasRoot {
		top := ""
		ok := true
		for p := range files {
			first, _, found := strings.Cut(p, "/")
			if !found {
				ok = false
				break
			}
			if top == "" {
				top = first
			} else if top != first {
				ok = false
				break
			}
		}
		if !ok || top == "" {
			return parsedSkill{}, errors.New("zip 必须包含 SKILL.md（位于根目录或单一顶层目录内）")
		}
		if _, exists := files[top+"/SKILL.md"]; !exists {
			return parsedSkill{}, errors.New("zip 顶层目录中缺少 SKILL.md")
		}
		stripped := make(map[string][]byte, len(files))
		for p, b := range files {
			rel := strings.TrimPrefix(p, top+"/")
			stripped[rel] = b
		}
		files = stripped
	}
	md, ok := files["SKILL.md"]
	if !ok {
		return parsedSkill{}, errors.New("技能包缺少 SKILL.md")
	}
	if len(md) > maxSkillMDBytes {
		return parsedSkill{}, errors.New("SKILL.md 超过 128 KiB 限制")
	}
	if !utf8.Valid(md) {
		return parsedSkill{}, errors.New("SKILL.md 必须是 UTF-8 文本")
	}
	fm, body := parseFrontmatter(string(md))
	baseName := strings.TrimSuffix(path.Base(strings.ReplaceAll(filename, "\\", "/")), path.Ext(filename))
	if baseName == "" || strings.EqualFold(baseName, "skill") || strings.EqualFold(filename, "SKILL.md") {
		baseName = ""
	}
	slugSource := fm.Name
	if slugSource == "" {
		slugSource = baseName
	}
	slug := slugifySkill(slugSource)
	if slug == "" {
		slug = "skill-" + randomHex(3)
	}
	name := fm.Name
	if name == "" {
		name = slug
	}
	if len([]rune(name)) > 80 {
		name = string([]rune(name)[:80])
	}
	desc := fm.Description
	if desc == "" {
		desc = firstParagraph(body)
	}
	desc = truncateRunes(desc, 500)
	return parsedSkill{Slug: slug, Name: name, Description: desc, Files: files, SkillMD: string(md), Body: body}, nil
}

func readZipFiles(data []byte) (map[string][]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("无效的 zip 文件")
	}
	files := make(map[string][]byte)
	var total int64
	for _, f := range zr.File {
		rawName := f.Name
		if skipZipEntry(rawName) {
			continue
		}
		if strings.HasSuffix(rawName, "/") {
			continue
		}
		clean, ok := cleanZipPath(rawName)
		if !ok {
			return nil, fmt.Errorf("技能包包含非法路径: %q", rawName)
		}
		if skipZipEntry(clean) {
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("技能包不允许包含符号链接")
		}
		if len(files) >= maxSkillFiles {
			return nil, fmt.Errorf("技能包最多包含 %d 个文件", maxSkillFiles)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, errors.New("无法读取技能包内容")
		}
		limited := io.LimitReader(rc, maxSkillTotalBytes+1)
		content, readErr := io.ReadAll(limited)
		_ = rc.Close()
		if readErr != nil {
			return nil, errors.New("无法读取技能包内容")
		}
		total += int64(len(content))
		if int64(len(content)) > maxSkillTotalBytes || total > maxSkillTotalBytes {
			return nil, errors.New("技能包解压后不能超过 16 MiB")
		}
		if _, exists := files[clean]; exists {
			return nil, fmt.Errorf("技能包包含重复路径: %q", clean)
		}
		files[clean] = content
	}
	if len(files) == 0 {
		return nil, errors.New("技能包为空")
	}
	return files, nil
}

func zipSkillFiles(files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	modified := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, name := range names {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: modified}
		hdr.SetMode(0o600)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(files[name]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *Server) readSkillPackage(ctx context.Context, objectKey string) (map[string][]byte, error) {
	rc, size, err := s.objects.Open(ctx, objectKey)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	if size > maxSkillTotalBytes+2<<20 {
		return nil, errors.New("skill package is too large")
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxSkillTotalBytes+(4<<20)))
	if err != nil {
		return nil, err
	}
	files, err := readZipFiles(data)
	if err != nil {
		return nil, err
	}
	return files, nil
}

func skillObjectKey(userID, skillID string) string {
	return fmt.Sprintf("users/%s/skills/%s.zip", userID, skillID)
}

func (s *Server) skillView(ctx context.Context, sk Skill, detail bool) SkillView {
	v := SkillView{
		ID: sk.ID, Slug: sk.Slug, Name: sk.Name, Description: sk.Description, Enabled: sk.Enabled,
		Version: sk.Version, FileCount: sk.FileCount, SizeBytes: sk.SizeBytes, CreatedAt: sk.CreatedAt, UpdatedAt: sk.UpdatedAt,
	}
	if detail {
		if files, err := s.readSkillPackage(ctx, sk.ObjectKey); err == nil {
			v.SKILLMD = string(files["SKILL.md"])
			paths := make([]string, 0, len(files))
			for p := range files {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			for _, p := range paths {
				v.Files = append(v.Files, SkillFileView{Path: p, Size: int64(len(files[p]))})
			}
		}
	}
	return v
}

func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	skills, err := s.store.ListSkills(r.Context(), user.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	views := make([]SkillView, 0, len(skills))
	for _, sk := range skills {
		views = append(views, s.skillView(r.Context(), sk, false))
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": views, "builtin": builtinSkillCatalog})
}

func (s *Server) handleGetSkill(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sk, err := s.store.GetSkill(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.skillView(r.Context(), sk, true))
}

func (s *Server) handleUploadSkill(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	r.Body = http.MaxBytesReader(w, r.Body, maxSkillUploadBytes+(1<<20))
	if err := r.ParseMultipartForm(12 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_upload", "请上传不超过 8 MiB 的 .zip 或 .md 技能文件")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing_file", "缺少技能文件（表单字段 file）")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSkillUploadBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_upload", "无法读取上传文件")
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "empty_file", "上传文件为空")
		return
	}
	if len(data) > maxSkillUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", "技能文件不能超过 8 MiB")
		return
	}
	parsed, err := parseSkillUpload(header.Filename, data)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_skill", err.Error())
		return
	}
	zipData, err := zipSkillFiles(parsed.Files)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "无法打包技能")
		return
	}

	// Reuse the existing row id and object key when replacing a slug.
	existingList, err := s.store.ListSkills(r.Context(), user.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var existing *Skill
	for i := range existingList {
		if existingList[i].Slug == parsed.Slug {
			existing = &existingList[i]
			break
		}
	}
	skillID := newID()
	enabled := true
	if existing != nil {
		skillID = existing.ID
		enabled = existing.Enabled
	}
	key := skillObjectKey(user.ID, skillID)
	info, err := s.objects.Put(r.Context(), key, bytes.NewReader(zipData), int64(len(zipData)), "application/zip")
	if err != nil {
		s.logger.Error("store skill package", "error", err)
		writeError(w, http.StatusBadGateway, "storage_error", "对象存储暂时不可用")
		return
	}
	candidate := Skill{
		ID: skillID, UserID: user.ID, Slug: parsed.Slug, Name: parsed.Name, Description: parsed.Description,
		Enabled: enabled, FileCount: len(parsed.Files), SizeBytes: info.Size, ObjectKey: key,
	}
	stored, err := s.store.UpsertSkill(r.Context(), candidate)
	if errors.Is(err, ErrConflict) {
		// Lost an upload race; retry once against the newly committed row.
		writeError(w, http.StatusConflict, "skill_conflict", "同名技能正在更新，请重试")
		return
	}
	if err != nil {
		_ = s.objects.Delete(context.WithoutCancel(r.Context()), key)
		writeAPIError(w, err)
		return
	}
	if existing != nil && existing.ObjectKey != "" && existing.ObjectKey != stored.ObjectKey {
		_ = s.objects.Delete(context.WithoutCancel(r.Context()), existing.ObjectKey)
	}
	view := s.skillView(r.Context(), stored, true)
	view.SKILLMD = parsed.SkillMD
	view.Files = view.Files[:0]
	paths := make([]string, 0, len(parsed.Files))
	for p := range parsed.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		view.Files = append(view.Files, SkillFileView{Path: p, Size: int64(len(parsed.Files[p]))})
	}
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) handleUpdateSkill(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeJSON(w, r, 16<<10, &body) {
		return
	}
	if body.Enabled == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "enabled 字段必填")
		return
	}
	if err := s.store.SetSkillEnabled(r.Context(), user.ID, r.PathValue("id"), *body.Enabled, s.now()); err != nil {
		writeAPIError(w, err)
		return
	}
	sk, err := s.store.GetSkill(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.skillView(r.Context(), sk, false))
}

func (s *Server) handleDeleteSkill(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	sk, err := s.store.DeleteSkill(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := s.objects.Delete(context.WithoutCancel(r.Context()), sk.ObjectKey); err != nil {
		s.logger.Warn("delete skill object", "skill_id", sk.ID, "error", err)
	}
	w.WriteHeader(http.StatusNoContent)
}
