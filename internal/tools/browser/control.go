package browser

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/security"
	webtool "github.com/zhimoe/mote/internal/tools/web"
)

type Status struct {
	Pages       []Page `json:"pages,omitempty"`
	JPEG        string `json:"jpeg,omitempty"`
	ProfileDir  string `json:"profileDir"`
	ResolvedBin string `json:"resolvedBin"`
}

// Control serves the desktop's global browser controls without starting a
// workspace runtime. No workspace config is consulted for profile deletion.
func Control(ctx context.Context, cfg config.Config, op, arg string) (Status, error) {
	web := cfg.Web
	persist := web.BrowserPersistProfile
	web.BrowserPersistProfile = true
	dir := ResolveProfileDir(web, cfg.DataDir)
	bin, available := Available(web.BrowserBinary)
	status := Status{ProfileDir: dir, ResolvedBin: bin}
	if op == "status" {
		return status, nil
	}
	if op == "preview" {
		if !persist || web.BrowserAutoConnect || web.BrowserCDP != "" || !filepath.IsAbs(dir) {
			return status, errors.New("仅可预览托管的工作台浏览器")
		}
		err := preview(ctx, dir, arg, &status)
		return status, err
	}
	if op != "login" && op != "stop" && op != "clear" {
		return status, errors.New("expected status, login, stop or clear")
	}
	if !available {
		return status, errors.New("agent-browser unavailable")
	}
	if op == "clear" && (arg == "" || arg != dir) {
		return status, errors.New("clear requires the exact configured profile path")
	}
	if !filepath.IsAbs(dir) {
		return status, errors.New("browser profile must be an absolute path")
	}
	p, err := lockProfile(ctx, dir)
	if err != nil {
		return status, err
	}
	defer p.gate.Unlock()
	run := driver(nil, bin, "", web.BrowserMaxSessions)
	if op == "login" {
		if !persist || web.BrowserAutoConnect || web.BrowserCDP != "" || len(web.AllowedDomains) > 0 || web.BrowserProvider != "" && web.BrowserProvider != "local" {
			return status, errors.New("提前登录需要启用独立持久化 Profile，关闭外部连接和域名白名单")
		}
		if arg == "" {
			arg = "about:blank"
		} else if u, err := url.Parse(arg); err != nil || u.User != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return status, errors.New("请输入有效的 http 或 https 网址")
		} else {
			egress, pErr := security.NewEgressPolicy(web.AllowedDomains, web.DeniedDomains)
			if pErr != nil {
				egress = security.DenyAllEgress()
			}
			if _, vErr := webtool.ResolveAndValidateURL(ctx, arg, cfg.Permissions.AllowPrivateNet, egress); vErr != nil {
				return status, vErr
			}
		}
		idle, err := p.use.TryLock()
		if err != nil {
			return status, err
		}
		if !idle {
			// Never pass launch flags that might restart a live task's Chrome.
			if !web.BrowserHeaded {
				return status, errors.New("请先结束无头浏览器任务，再打开登录窗口")
			}
			_, err = run(ctx, "login", []string{"--session", p.owner, "tab", "new", arg})
			return status, err
		}
		defer p.use.Unlock()
		web.BrowserHeaded = true
		return status, p.start(ctx, web, false, run, arg)
	}
	idle, err := p.use.TryLock()
	if err != nil {
		return status, err
	}
	if !idle {
		return status, errors.New("仍有浏览器任务在使用此登录态，请先关闭对应任务标签页")
	}
	defer p.use.Unlock()
	if _, err = run(ctx, "shutdown", BuildCloseArgs(p.owner, "")); err != nil {
		return status, err
	}
	for i := 0; ; i++ {
		busy := false
		for _, name := range []string{"SingletonLock", "SingletonCookie", "SingletonSocket", "lockfile"} {
			if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				busy = true
			}
		}
		if !busy {
			break
		}
		if i >= 30 {
			return status, errors.New("Chrome 仍占用此 Profile，已保留目录和锁文件")
		}
		select {
		case <-ctx.Done():
			return status, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if op == "stop" {
		return status, nil
	}
	// Only dedicated Chrome roots qualify. Refuse symlinks, unrelated custom
	// directories and ancestors of the user's data directory.
	home, _ := os.UserHomeDir()
	for _, path := range []string{home, cfg.DataDir, config.ConfigDir()} {
		abs := canonicalizePath(path)
		if abs == p.dir || strings.HasPrefix(abs, p.dir+string(filepath.Separator)) {
			return status, errors.New("unsafe profile removal target")
		}
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return status, errors.New("expected an existing dedicated browser directory")
	}
	if info, err := os.Lstat(filepath.Join(dir, "Local State")); err != nil || !info.Mode().IsRegular() {
		return status, errors.New("missing Chrome Local State; refusing to remove unrecognized directory")
	}
	if filepath.Base(p.dir) != "browser-profile" {
		marker, err := os.ReadFile(filepath.Join(p.dir, ".mote-owner"))
		if err != nil || string(marker) != p.owner {
			return status, errors.New("refusing to clear an unmanaged custom profile")
		}
	}
	if err := clearRestore(home, p.owner); err != nil {
		return status, err
	}
	return status, os.RemoveAll(dir)
}

func clearRestore(home, name string) error {
	if home == "" {
		return errors.New("cannot locate profile restore files")
	}
	sessions := filepath.Join(home, ".agent-browser", "sessions")
	entries, err := os.ReadDir(sessions)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		f := entry.Name()
		if strings.HasPrefix(f, name+"-") || strings.HasPrefix(f, name+".") || f == name {
			if err := os.RemoveAll(filepath.Join(sessions, f)); err != nil {
				return fmt.Errorf("remove restore state: %w", err)
			}
		}
	}
	return nil
}
