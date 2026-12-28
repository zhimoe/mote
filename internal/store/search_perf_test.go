package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
)

func seedLargeSearchSession(tb testing.TB, count, bodyBytes int) *SQLiteStore {
	tb.Helper()
	ws := tb.TempDir()
	st, err := NewWorkspaceSQLite(filepath.Join(tb.TempDir(), "large.db"), ws)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	now := time.Now().UTC()
	if err := st.CreateSession(ctx, protocol.Session{ID: "large", Workspace: ws, CreatedAt: now, UpdatedAt: now}); err != nil {
		tb.Fatal(err)
	}
	unit := "filler transcript text for search performance; "
	filler := strings.Repeat(unit, bodyBytes/len(unit)+1)[:bodyBytes]
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		tb.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO messages (id, parent_id, session_id, role, content, thinking, images_json, tool_calls_json, tool_result_json, kind, metadata_json, search_text, created_at)
		 VALUES (?, ?, 'large', ?, ?, '', '', '', ?, '', '', ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		tb.Fatal(err)
	}
	defer stmt.Close()
	parent := ""
	var lastTS string
	lowerFiller := strings.ToLower(filler)
	for i := range count {
		id := fmt.Sprintf("m%05d", i)
		role := string(protocol.RoleAssistant)
		content := filler
		trJSON := ""
		searchText := lowerFiller
		if i%4 == 0 {
			role = string(protocol.RoleTool)
			content = ""
			trJSON = fmt.Sprintf(`{"tool_call_id":"c%d","name":"read_file","content":%q}`, i, filler)
		}
		if i == count/2 {
			content += " zzuniqueneedle zzshorttoken"
			searchText += " zzuniqueneedle zzshorttoken"
		}
		lastTS = now.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339Nano)
		if _, err := stmt.ExecContext(ctx, id, parent, role, content, trJSON, searchText, lastTS); err != nil {
			_ = tx.Rollback()
			tb.Fatalf("append %d: %v", i, err)
		}
		parent = id
	}
	if parent != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET head_event_id = ?, updated_at = ? WHERE id = 'large'`, parent, lastTS); err != nil {
			_ = tx.Rollback()
			tb.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return st
}

func TestSearchBranchLargeSession(t *testing.T) {
	if testing.Short() {
		t.Skip("large session seed skipped in short mode")
	}
	st := seedLargeSearchSession(t, 600, 512)
	ctx := context.Background()
	start := time.Now()
	got, err := st.SearchBranch(ctx, "large", "", "zzuniqueneedle", 50)
	elapsed := time.Since(start)
	if err != nil || len(got) != 1 || got[0].ID != "m00300" {
		t.Fatalf("rare term hits = %+v, %v", got, err)
	}
	got, err = st.SearchBranch(ctx, "large", "", "zz", 50)
	if err != nil || len(got) != 1 || got[0].ID != "m00300" {
		t.Fatalf("short term hits = %+v, %v", got, err)
	}
	got, err = st.SearchBranch(ctx, "large", "", "filler transcript", 10)
	if err != nil || len(got) != 10 || got[0].ID != "m00599" || got[9].ID != "m00590" {
		t.Fatalf("common term hits = %s, err=%v", firstHitIDs(got), err)
	}
	t.Logf("600-message branch search: rare term %s", elapsed)
}

func firstHitIDs(msgs []protocol.Message) string {
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	return strings.Join(ids, ",")
}

func BenchmarkSearchBranchLargeSession(b *testing.B) {
	st := seedLargeSearchSession(b, 2000, 2048)
	ctx := context.Background()
	b.ResetTimer()
	for b.Loop() {
		hits, err := st.SearchBranch(ctx, "large", "", "zzuniqueneedle", 50)
		if err != nil || len(hits) != 1 {
			b.Fatalf("hits = %d, err=%v", len(hits), err)
		}
	}
}

func BenchmarkSearchBranchLargeSessionShortQuery(b *testing.B) {
	st := seedLargeSearchSession(b, 2000, 2048)
	ctx := context.Background()
	b.ResetTimer()
	for b.Loop() {
		hits, err := st.SearchBranch(ctx, "large", "", "zz", 50)
		if err != nil || len(hits) != 1 {
			b.Fatalf("hits = %d, err=%v", len(hits), err)
		}
	}
}
