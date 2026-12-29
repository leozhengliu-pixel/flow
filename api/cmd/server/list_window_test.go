package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestListPageAuditWindow(t *testing.T) {
	f := newPlatformFixture(t, nil)
	at := time.Now().UTC().Add(time.Hour)
	entries := make([]domain.AuditLogEntry, 1001)
	for i := range entries {
		entries[i] = domain.AuditLogEntry{ID: fmt.Sprintf("audit-window-%04d", len(entries)-i), ResourceType: "project", Action: "updated", CreatedAt: at}
	}
	if err := f.repository.AppendAuditEntries(t.Context(), f.data.Workspace.ID, entries...); err != nil {
		t.Fatal(err)
	}
	var scans atomic.Int32
	ctx := store.WithSQLStatementObserver(t.Context(), func(sql string) {
		if strings.Contains(sql, "FROM audit_events WHERE") && strings.Contains(sql, "LIMIT 50000") {
			scans.Add(1)
		}
	})
	get := func() *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/workspace/audit-log", nil)
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		return w
	}
	legacy := get()
	array := decodeRecorder[[]domain.AuditLogEntry](t, legacy, http.StatusOK)
	if len(array) != 1000 {
		t.Fatalf("settings rows=%d", len(array))
	}
	for i, got := range array {
		if want := entries[len(entries)-1-i].ID; got.ID != want {
			t.Errorf("settings row %d got %s, want %s in sequence order", i, got.ID, want)
			break
		}
	}
	if n := scans.Load(); n != 0 {
		t.Errorf("plain settings window made %d full audit scans", n)
	}
}

func TestListPageLoopEvents(t *testing.T) {
	srv, handler := newLoopTestServer(t, &fakeLoopProvider{})
	loop := requestJSON[domain.Loop](t, handler, http.MethodPost, "/api/loops", map[string]string{"name": "History", "instructions": "Read events.", "status": "published"}, http.StatusCreated)
	at := time.Now().UTC()
	run := domain.LoopRun{ID: "page-run", LoopID: loop.ID, Status: "completed", Trigger: "manual", StartedAt: at, FinishedAt: &at}
	if err := srv.store.CreateLoopRun(t.Context(), "test-workspace", run, store.LoopRunLease{}); err != nil {
		t.Fatal(err)
	}
	events := make([]store.LoopRunEvent, 101)
	for i := range events {
		events[i].Kind = "note"
	}
	if _, err := srv.store.UpdateLoopRun(t.Context(), "test-workspace", run.ID, events, func(*domain.LoopRun) error { return nil }); err != nil {
		t.Fatal(err)
	}
	path := "/api/loops/" + loop.ID + "/runs/" + run.ID + "/events"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	rows := decodeRecorder[[]store.LoopRunEvent](t, w, http.StatusOK)
	if len(rows) != 101 || rows[100].Seq != 101 {
		t.Fatalf("unexpected first page of %d events", len(rows))
	}
	last := requestJSON[[]store.LoopRunEvent](t, handler, http.MethodGet, path+"?after=100", nil, http.StatusOK)
	if len(last) != 1 || last[0].Seq != 101 {
		t.Fatal("expected the remaining event")
	}
}
