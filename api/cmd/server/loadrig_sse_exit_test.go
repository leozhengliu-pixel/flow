//go:build loadtest

package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestLoadRigSSEExitScope(t *testing.T) {
	t.Setenv("FLOW_LOADRIG_DIAGNOSE_REALTIME", "0")
	w := &realtimeBudgetWriter{ResponseWriter: httptest.NewRecorder()}
	if w.exit.start() {
		t.Fatal("tracing without opt-in")
	}
	t.Setenv("FLOW_LOADRIG_DIAGNOSE_REALTIME", "1")
	noteSSEExit(w, "write", "connected", nil, false)
	if w.exit.stage != "" || !w.exit.start() {
		t.Fatal("diagnostics must start only after handshake")
	}
	var logs bytes.Buffer
	w.exit.logger = slog.New(slog.NewTextHandler(&logs, nil))
	noteSSEExit(w, "private-stage", "private-kind", errors.New("private-error"), false)
	noteSSEExit(w, "context", "", context.Canceled, false)
	w.exit.report()
	w.exit.report()
	if got := logs.String(); strings.Contains(got, "private") || strings.Count(got, "\n") != 1 ||
		!strings.Contains(got, `msg="loadrig sse exit" stage=other kind=other reason=other retry=false`) {
		t.Fatal("expected one anonymous diagnostic for the first failure")
	}
}

func TestLoadRigSSEExitReason(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errRealtimeProjectionStale, "projection_stale"},
		{store.ErrEventAccessStale, "access_stale"},
		{store.ErrDatabaseUnavailable, "database"},
		{store.ErrEventSourceBudget, "source_budget"},
		{store.ErrMetadataWorkBudget, "metadata_budget"},
		{sql.ErrNoRows, "missing"},
		{store.ErrAuthForbidden, "denied"},
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "deadline"},
	} {
		if got := sseExitReason("shared", fmt.Errorf("private: %w", tc.err)); got != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
	}
}

func TestLoadRigSSEExitFrame(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &realtimeBudgetWriter{ResponseWriter: rec, budget: &realtimeBudget{}, exit: sseExitTrace{logger: slog.Default()}}
	frame := EventFrame{visible: true, kind: "project.updated", id: "private", validate: func(context.Context) error {
		return store.ErrEventAccessStale
	}}
	if frame.WriteSSE(w, "") || rec.Body.String() != fmt.Sprintf("retry: %d\n\n", busyDeadlineRetryAfter.Milliseconds()) ||
		w.exit.stage != "frame_validate" || w.exit.reason != "access_stale" || !w.exit.retry {
		t.Fatal("stale validation must keep a cursor-free retry")
	}
	rec.Body.Reset()
	w.exit = sseExitTrace{logger: slog.Default()}
	frame.validate = nil
	if frame.WriteSSE(w, "") || rec.Body.Len() != 0 || w.exit.reason != "transport_budget" || w.exit.retry {
		t.Fatal("budget failure must close without retry")
	}
}

func TestLoadRigSSEExitSessionNotification(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := &server{authDisabled: true, store: repo, realtime: newTestRealtimeHub(t)}
	ctx := context.WithValue(t.Context(), authUserContextKey{}, domain.User{ID: "viewer", Active: true})
	ctx = context.WithValue(ctx, realtimeSessionKey{}, &realtimeSession{workspaceID: "absent"})
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/realtime/events", nil)
	r.Header.Set("X-Workspace-Key", "absent")
	rec := httptest.NewRecorder()
	w := &realtimeBudgetWriter{ResponseWriter: rec, exit: sseExitTrace{logger: slog.Default()}}
	event := domain.RealtimeEvent{Type: "notification.created", ID: "private"}
	if s.writeProjectedRealtime(w, r, event) || rec.Body.Len() != 0 {
		t.Fatal("no event or retry expected for a missing workspace")
	}
	noteSSEExit(w, "batch", "", nil, false)
	// A personal event requires a live membership, including when the workspace is gone.
	if w.exit.stage != "session" || w.exit.kind != event.Type || w.exit.reason != "denied" || w.exit.retry {
		t.Fatalf("unexpected exit %s/%s/%s retry=%t", w.exit.stage, w.exit.kind, w.exit.reason, w.exit.retry)
	}
}
