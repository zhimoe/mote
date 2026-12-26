package httpapi

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/store"
)

func TestDurableScheduleAndGoal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MOTE_CONFIG_DIR", home)
	t.Setenv("MOTE_DATA_DIR", home)
	ws := t.TempDir()
	ctx := t.Context()
	for i := range 2 {
		func() {
			rt, err := runtime.New(ctx, runtime.Options{Workspace: ws, DisableMCP: true, CustomProvider: echoProvider{}})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			if _, err := rt.EnsureSession(ctx, "s", "test", "", ""); err != nil {
				t.Fatal(err)
			}
			server := NewServer(rt, "token", false)
			defer server.Shutdown(ctx)
			h := server.Handler()
			request := func(method, path, body string, status int) string {
				req := httptest.NewRequest(method, "/api/v1/sessions/s/"+path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer token")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != status {
					t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
				}
				return rec.Body.String()
			}
			if i == 0 {
				request("POST", "schedules", `{"prompt":"scheduled","at":"2099-01-01T00:00:00Z"}`, 201)
				request("POST", "goal", `{"goal":"respond"}`, 202)
				deadline := time.Now().Add(5 * time.Second)
				for !strings.Contains(request("GET", "goal", "", 200), "completed") {
					if time.Now().After(deadline) {
						t.Fatal("goal timeout")
					}
					time.Sleep(time.Millisecond * 10)
				}
			} else {
				if !strings.Contains(request("GET", "goal", "", 200), "completed") {
					t.Fatal("lost goal")
				}
				if !strings.Contains(request("GET", "schedules", "", 200), "scheduled") {
					t.Fatal("lost schedule")
				}
				db := rt.Store.(*store.SQLiteStore)
				for range 2 {
					server.dispatchDue(db, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))
				}
				if got := request("GET", "schedules", "", 200); got != "[]" {
					t.Fatal(got)
				}
			}
		}()
	}
}
