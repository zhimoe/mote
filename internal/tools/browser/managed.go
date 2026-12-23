package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/zhimoe/mote/internal/config"
)

type runner func(context.Context, string, []string) (string, error)

// The owner is shared by processes. Only the owner starts Chrome. A task holds
// a shared lease until its pinned session has detached, including during handoff.
type profile struct {
	dir, owner string
	gate, use  *flock.Flock
}

func lockProfile(ctx context.Context, dir string) (*profile, error) {
	dir = canonicalizePath(dir)
	home, _ := os.UserHomeDir()
	if !filepath.IsAbs(dir) || filepath.Dir(dir) == dir || dir == canonicalizePath(home) || isRestrictedSecretPath(dir, home) {
		return nil, errors.New("unsafe browser profile directory")
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return nil, err
	}
	name := PersistentProfileSessionName(dir)
	base := filepath.Join(filepath.Dir(dir), "."+name)
	p := &profile{dir, name, flock.New(base + ".lock"), flock.New(base + ".use")}
	if ok, err := p.gate.TryLockContext(ctx, 50*time.Millisecond); !ok || err != nil {
		return nil, fmt.Errorf("lock browser profile: %w", err)
	}
	return p, nil
}

var endpointPath = regexp.MustCompile(`^/devtools/browser/[a-zA-Z0-9-]+$`)

func localEndpoint(dir string) (string, error) {
	path := filepath.Join(dir, "DevToolsActivePort")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("managed Chrome did not expose a CDP endpoint: %w", err)
	}
	lines := strings.Fields(string(raw))
	if len(lines) == 2 && endpointPath.MatchString(lines[1]) {
		if port, err := strconv.ParseUint(lines[0], 10, 16); err == nil && port > 0 {
			return fmt.Sprintf("ws://127.0.0.1:%d%s", port, lines[1]), nil
		}
	}
	return "", errors.New("invalid managed Chrome endpoint")
}

func (p *profile) start(ctx context.Context, cfg config.WebToolsConfig, nested bool, run runner, loginURL string) error {
	if err := os.MkdirAll(p.dir, 0700); err != nil {
		return err
	}
	if files, err := os.ReadDir(p.dir); err == nil && len(files) == 0 {
		if err := os.WriteFile(filepath.Join(p.dir, ".mote-owner"), []byte(p.owner), 0600); err != nil {
			return err
		}
	}
	args, err := BuildBaseArgs(p.owner, cfg, nil, p.dir, nested)
	if err != nil {
		return err
	}
	// Listing tabs starts the owner without navigating an existing page.
	if loginURL == "" {
		args = append(args, "tab", "list")
	} else {
		args = append(args, "tab", "new", loginURL)
	}
	_, err = run(ctx, "start managed Chrome", args)
	return err
}

func acquire(ctx context.Context, dir string, cfg config.WebToolsConfig, nested bool, run runner) (*profile, string, error) {
	p, err := lockProfile(ctx, dir)
	if err != nil {
		return nil, "", err
	}
	defer p.gate.Unlock()
	idle, err := p.use.TryLock()
	if err != nil {
		return nil, "", err
	}
	if idle {
		if err = p.start(ctx, cfg, nested, run, ""); err != nil {
			return nil, "", errors.Join(err, p.use.Unlock())
		}
		if err = p.use.Unlock(); err != nil {
			return nil, "", err
		}
	}
	endpoint, err := localEndpoint(p.dir)
	if err != nil {
		return nil, "", err
	}
	if ok, err := p.use.TryRLock(); err != nil {
		return nil, "", fmt.Errorf("cannot lease browser profile: %w", err)
	} else if !ok {
		return nil, "", errors.New("cannot lease browser profile: busy")
	}
	return p, endpoint, nil
}

func (p *profile) release(ctx context.Context, headed bool, run runner) error {
	if err := p.use.Unlock(); err != nil {
		return err
	}
	if headed {
		return nil
	}
	// A headless browser can exit after the last client. Never kill a peer.
	if ok, err := p.gate.TryLockContext(ctx, 50*time.Millisecond); !ok || err != nil {
		return err
	}
	defer p.gate.Unlock()
	if idle, err := p.use.TryLock(); !idle || err != nil {
		return err
	}
	defer p.use.Unlock()
	_, err := run(ctx, "shutdown", BuildCloseArgs(p.owner, ""))
	return err
}

type session struct {
	mu        sync.Mutex
	id, label string
	base      []string
	recording bool
	rejected  bool
	uploads   []string
	close     func(context.Context) (bool, error)
}

func newSession(ctx context.Context, sid, label, name, dir string, cfg config.WebToolsConfig, domains []string, nested bool, run runner) (*session, error) {
	var lease *profile
	var err error
	if dir != "" && cfg.BrowserCDP == "" && !cfg.BrowserAutoConnect {
		if len(domains) > 0 || cfg.BrowserProvider != "" && cfg.BrowserProvider != "local" {
			return nil, errors.New("managed Chrome requires a local provider without allowed_domains; disable browser_persist_profile for isolated launches")
		}
		lease, cfg.BrowserCDP, err = acquire(ctx, dir, cfg, nested, run)
		if err != nil {
			return nil, err
		}
		cfg.BrowserProvider = ""
	}
	base, err := BuildBaseArgs(name, cfg, domains, dir, nested)
	if err != nil {
		return nil, err
	}
	pinned := slices.Contains(base, "--pin-tab")
	task := &session{id: sid, label: label, base: base}
	task.close = func(ctx context.Context) (bool, error) {
		var tabErr error
		if pinned && !task.rejected {
			_, tabErr = run(ctx, "release tab", append(slices.Clone(base), "tab", "close"))
		}
		_, err := run(ctx, "close", BuildCloseArgs(name, cfg.BrowserProvider))
		if err != nil {
			return false, errors.Join(tabErr, err)
		}
		if lease != nil {
			err = lease.release(ctx, cfg.BrowserHeaded, run)
		}
		return true, errors.Join(tabErr, err)
	}
	return task, nil
}
