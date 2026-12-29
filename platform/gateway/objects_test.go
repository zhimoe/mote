package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalObjectStoreAndTempSpool(t *testing.T) {
	dir := t.TempDir()
	obj, err := NewLocalObjectStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("tenant object bytes")
	info, err := obj.Put(context.Background(), "tenants/t1/workspaces/w1/obj-1", bytes.NewReader(data), 100)
	if err != nil || info.Size != int64(len(data)) || info.SHA256 != hashBytes(data) {
		t.Fatalf("put = %+v err=%v", info, err)
	}
	rc, openInfo, err := obj.Open(context.Background(), "tenants/t1/workspaces/w1/obj-1")
	if err != nil || openInfo.Size != int64(len(data)) {
		t.Fatalf("open = %+v err=%v", openInfo, err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, data) {
		t.Fatalf("open data = %q", got)
	}
	if _, err := obj.Put(context.Background(), "tenants/t1/too-big", strings.NewReader(strings.Repeat("x", 11)), 10); !errors.Is(err, ErrObjectTooLarge) {
		t.Fatalf("oversized put error = %v", err)
	}
	for _, bad := range []string{"", "../escape", "/abs", "a/../../b", "a\\b"} {
		if _, err := obj.Put(context.Background(), bad, strings.NewReader("x"), 10); err == nil {
			t.Errorf("accepted unsafe key %q", bad)
		}
		if _, _, err := obj.Open(context.Background(), bad); err == nil {
			t.Errorf("opened unsafe key %q", bad)
		}
	}
	// Replace semantics for retrying the same key after a prior partial attempt.
	if _, err := obj.Put(context.Background(), "tenants/t1/workspaces/w1/obj-1", strings.NewReader("v2"), 10); err != nil {
		t.Fatal(err)
	}
	rc, _, _ = obj.Open(context.Background(), "tenants/t1/workspaces/w1/obj-1")
	got, _ = io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "v2" {
		t.Fatalf("replaced data = %q", got)
	}
	if err := obj.Delete(context.Background(), "tenants/t1/workspaces/w1/obj-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := obj.Open(context.Background(), "tenants/t1/workspaces/w1/obj-1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("open after delete = %v", err)
	}
	if err := obj.Delete(context.Background(), "missing/key"); err != nil {
		t.Fatal(err)
	}

	spoolDir := t.TempDir()
	path, size, digest, err := WriteTempSpool(spoolDir, strings.NewReader("spooled"), 10)
	if err != nil || size != 7 || digest != hashBytes([]byte("spooled")) {
		t.Fatalf("spool = %q %d %q %v", path, size, digest, err)
	}
	if runtimeMode(t, dir) == 0o700 {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("spool file = %v err=%v", info, err)
		}
	}
	_ = os.Remove(path)
	if _, _, _, err := WriteTempSpool(spoolDir, strings.NewReader(strings.Repeat("x", 12)), 10); !errors.Is(err, ErrObjectTooLarge) {
		t.Fatalf("oversized spool error = %v", err)
	}

	if runtimeMode(t, dir) != 0o700 {
		t.Skip("directory permissions not enforced on this platform")
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && strings.HasPrefix(entry.Name(), "tenants") && info.Mode().Perm() != 0o700 {
			t.Fatalf("object dir mode = %v", info.Mode().Perm())
		}
	}
	_ = filepath.Separator
}

func runtimeMode(t *testing.T, dir string) os.FileMode {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestSignedURLsVerifyAndExpire(t *testing.T) {
	signer, err := NewSignedURLs([]byte("0123456789abcdef0123456789abcdef"), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	signer.now = func() time.Time { return now }
	f := FileRecord{ID: "file-1", WorkspaceID: "ws-1", SessionID: "s-1"}
	for _, op := range []string{"put", "get"} {
		token := signer.Sign(op, f)
		tok, err := signer.Verify(token, op)
		if err != nil || tok.FileID != f.ID || tok.WorkspaceID != f.WorkspaceID || tok.SessionID != f.SessionID {
			t.Fatalf("verify %s = %+v err=%v", op, tok, err)
		}
		if _, err := signer.Verify(token, "other-"+op); err == nil {
			t.Fatalf("wrong op accepted for %s", op)
		}
		if _, err := signer.Verify(token+"x", op); err == nil {
			t.Fatal("tampered token accepted")
		}
		other, _ := NewSignedURLs([]byte("another-secret-another-secret-00"), 5*time.Minute)
		if _, err := other.Verify(token, op); err == nil {
			t.Fatal("token accepted with a different secret")
		}
	}
	token := signer.Sign("get", f)
	now = now.Add(6 * time.Minute)
	if _, err := signer.Verify(token, "get"); err == nil {
		t.Fatal("expired token accepted")
	}
	generated, err := NewSignedURLs(nil, 0)
	if err != nil || generated.ttl != 10*time.Minute {
		t.Fatalf("default signer ttl=%v err=%v", generated.ttl, err)
	}
}
