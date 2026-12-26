//go:build loadtest

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestLoadRigSSEProjectionExhausted(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	s := &server{store: repo, realtime: newTestRealtimeHub(t)}
	event := domain.RealtimeEvent{Type: "project.updated", ID: "private-event", AggregateID: "private-project"}
	for _, tc := range []struct {
		name, workspaceID string
		viewer            domain.User
		body, trace       string
	}{
		{"workspace changed", "private-workspace", f.data.Viewer, "",
			`reason=denied retry=false projection_step=session projection_reason=denied projection_attempt=1 projection_replay=true`},
		{"access denied", f.data.Workspace.ID, domain.User{}, fmt.Sprintf("retry: %d\n\n", busyDeadlineRetryAfter.Milliseconds()),
			`reason=projection_stale retry=true projection_step=access projection_reason=denied projection_attempt=8 projection_replay=true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := scaleRequest(f.data.Workspace.URLKey, tc.viewer)
			ctx := context.WithValue(r.Context(), eventDeliverySuppressKey{}, true)
			ctx = context.WithValue(ctx, realtimeSessionKey{}, &realtimeSession{workspaceID: tc.workspaceID})
			rec := httptest.NewRecorder()
			var logs bytes.Buffer
			w := &realtimeBudgetWriter{ResponseWriter: rec, exit: sseExitTrace{logger: slog.New(slog.NewTextHandler(&logs, nil))}}
			if handled, ok := s.writeSharedEventFrame(w, r.WithContext(ctx), event); !handled || ok || rec.Body.String() != tc.body {
				t.Fatalf("expected stream to stop without a cursor, handled=%t ok=%t body=%q", handled, ok, rec.Body.String())
			}
			w.exit.report()
			want := "stage=shared kind=project.updated " + tc.trace
			if got := logs.String(); strings.Contains(got, "private") || strings.Count(got, "\n") != 1 || !strings.Contains(got, want) {
				t.Fatalf("unexpected projection exit: %s", got)
			}
		})
	}
}

func TestLoadRigSSEProjectionScope(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &realtimeBudgetWriter{ResponseWriter: rec}
	if sseProjectionTrace(rec) != nil || sseProjectionTrace(w) != nil {
		t.Fatal("unexpected trace without opt-in")
	}
	var logs bytes.Buffer
	w.exit.logger = slog.New(slog.NewTextHandler(&logs, nil))
	trace := sseProjectionTrace(w)
	if trace == nil {
		t.Fatal("missing trace")
	}
	trace.beginProjection(1, true)
	trace.projectionStep("access")
	trace.projectionFailed(store.ErrAuthForbidden)
	trace.beginProjection(2, false)
	trace.projectionStep("private-step")
	trace.projectionFailed(errors.New("private-error"))
	noteSSEExit(w, "shared", "issue.updated", errRealtimeProjectionStale, false)
	trace.beginProjection(3, true)
	trace.projectionStep("source")
	trace.projectionFailed(store.ErrEventSourceBudget)
	noteSSEExit(w, "batch", "", nil, false)
	if sseProjectionTrace(w) != nil {
		t.Fatal("tracing after terminal failure")
	}
	trace.report()
	trace.report()
	want := `stage=shared kind=issue.updated reason=projection_stale retry=false projection_step=other projection_reason=other projection_attempt=2 projection_replay=false`
	if got := logs.String(); strings.Contains(got, "private") || strings.Count(got, "\n") != 1 || !strings.Contains(got, want) {
		t.Fatalf("expected a single anonymous exit with the last attempt: %s", got)
	}
}

func TestLoadRigSSEProjectionReset(t *testing.T) {
	for _, stage := range []string{"shared", "flush", "context"} {
		var logs bytes.Buffer
		w := &realtimeBudgetWriter{ResponseWriter: httptest.NewRecorder(), exit: sseExitTrace{logger: slog.New(slog.NewTextHandler(&logs, nil))}}
		trace := sseProjectionTrace(w)
		trace.beginProjection(1, true)
		trace.projectionStep("policy")
		trace.projectionFailed(errRealtimeProjectionStale)
		if stage == "shared" {
			// A subsequent frame fails before the first attempt.
			sseProjectionTrace(w)
		}
		noteSSEExit(w, stage, "", context.Canceled, false)
		trace.report()
		if got := logs.String(); !strings.Contains(got, "stage="+stage+" kind=none reason=canceled retry=false") || strings.Contains(got, "projection_") {
			t.Fatalf("stale projection attached to %s: %s", stage, got)
		}
	}
}
