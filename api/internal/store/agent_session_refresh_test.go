package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestAgentSessionRefreshOutsideLocks(t *testing.T) {
	for _, mode := range []string{"current", "delta", "no-base", "coordinator-race", "exhausted", "cancel", "callback-stale", "callback-retry", "timestamps"} {
		t.Run(mode, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ws, viewer := f.data.Workspace.URLKey, f.data.Viewer
			at := time.Date(2026, 11, 10, 6, 0, 0, 0, time.UTC)
			session := domain.AgentSession{ID: "refresh-session", SlugID: "refresh", UserID: viewer.ID, CreatedAt: at, UpdatedAt: at}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "session refresh fixture"), ws, "test.seed", "", nil, func(data *domain.Bootstrap) error {
				data.AgentSessions = []domain.AgentSession{session}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			advance := func() {
				t.Helper()
				session.UpdatedAt = session.UpdatedAt.Add(time.Minute)
				tx, err := f.db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				journalScalePut(t, tx, ws, "agentSessions", session.ID, session)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "delta", "no-base", "cancel", "timestamps":
				advance()
			}
			if mode == "no-base" || mode == "cancel" || mode == "current" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			locks, scans, callbacks := 0, 0, 0
			coordinated := false
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
				locks++
				if key != ws {
					t.Fatal("workspace changed")
				}
				if mode == "exhausted" || mode == "coordinator-race" && locks == 1 {
					advance()
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			}))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if coordinated || !view.writeMu.TryLock() {
					t.Error("session directory scanned under a write lock")
				} else {
					view.writeMu.Unlock()
				}
				if mode == "cancel" {
					cancel()
				}
			})
			output := &ResourceRead{store: view}
			defer output.Close()
			ctx = output.metadataOutputContext(ContextWithActor(ctx, viewer))
			var inputs *MetadataTimestampInputs
			if mode == "timestamps" {
				ctx, inputs = view.WithMetadataTimestampInputs(ctx)
			}
			const event = "agent.session_read"
			scope := AgentSessionLifecycleScope{ID: session.ID, OwnerID: &viewer.ID, FirstSession: true, HeaderOnly: true, PersistActor: true}
			err := view.MutateAgentSessionLifecycle(ctx, ws, event, session.ID, scope, func(data *domain.Bootstrap) error {
				callbacks++
				if !coordinated || len(data.AgentSessions) != 1 || !data.AgentSessions[0].UpdatedAt.Equal(session.UpdatedAt) {
					t.Fatal("stale or uncoordinated session callback")
				}
				if mode == "callback-stale" {
					return errMutationCopyStale
				}
				if inputs != nil {
					for range metadataTimestampInputLimit {
						if _, err := inputs.ParseRFC3339("2026-11-13T01:02:03+05:45"); err != nil {
							return err
						}
					}
				}
				if callbacks == 1 && (mode == "callback-retry" || mode == "timestamps") {
					return ErrConcurrentWrite
				}
				mark := session.UpdatedAt.Add(time.Hour)
				data.AgentSessions[0].LastReadAt = &mark
				return nil
			})
			output.Close()
			if inputs != nil {
				if _, err := inputs.ParseRFC3339("2026-11-13T01:02:03Z"); !errors.Is(err, ErrMetadataRecordQuery) {
					t.Fatal("parser still bound", err)
				}
			}
			wantCallbacks, wantLocks, wantEvents := 1, 1, 1
			var wantErr error
			switch mode {
			case "cancel":
				wantCallbacks, wantLocks, wantEvents, wantErr = 0, 0, 0, context.Canceled
			case "exhausted":
				wantCallbacks, wantLocks, wantEvents, wantErr = 0, fullMutationAttempts, 0, ErrConcurrentWrite
			case "coordinator-race":
				wantLocks = 2
			case "callback-stale":
				wantEvents, wantErr = 0, errMutationCopyStale
			case "callback-retry", "timestamps":
				wantCallbacks, wantLocks = 2, 2
			}
			if !errors.Is(err, wantErr) || callbacks != wantCallbacks || locks != wantLocks {
				t.Fatalf("callbacks=%d locks=%d err=%v", callbacks, locks, err)
			}
			if mode == "current" && scans != 0 || session.UpdatedAt.After(at) && scans == 0 {
				t.Fatalf("scans=%d", scans)
			}
			var events int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type=?", f.data.Workspace.ID, event).Scan(&events); err != nil || events != wantEvents {
				t.Fatalf("events=%d err=%v", events, err)
			}
			if view.metadataResidency.work.used != 0 {
				t.Error("session output work retained")
			}
		})
	}
}
