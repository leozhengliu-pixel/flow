package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectScopedSummaryLateInstall(t *testing.T) {
	for _, mode := range []string{"reload", "newer", "cancel", "capacity"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			// Capacity is relevant only when the first write installs a policy.
			actor, token := rotationMember(t, f, mode != "capacity")
			view := coldIncrementalReloadedView(t, f, ws)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			write := WithProjectResourceSession(summaryEditContext(context.WithValue(ctx, pausedCommitKey{}, true), actor), token, allowProjectFixtureMethod)
			write, trace := startMutationTrace(write)
			var statements, underLock, commits, calls, published int
			write = WithSQLStatementObserver(write, func(_ string) {
				statements++
				if trace.holdsLock() {
					underLock++
				}
			})
			var winner *metadataLogicalSource
			r := view.metadataResidency
			initialLimit := r.policyLimit
			defer func() { r.policyLimit = initialLimit }()
			view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
				published++
				if (mode == "capacity" || mode == "reload") && view.InstalledProjectEvent(ws, event.ID) {
					t.Error("acknowledged a discarded local candidate")
				}
			})
			f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
				if tx.metadataCommitStamps[ws] == nil || tx.context().Value(pausedCommitKey{}) == nil {
					return
				}
				commits++
				if !view.writeMu.TryLock() {
					t.Error("business SQL committed under writeMu")
					return
				}
				view.writeMu.Unlock()
				switch mode {
				case "cancel":
					cancel()
					return
				case "reload":
					if err := view.ReloadWorkspace(t.Context(), ws); err != nil {
						t.Fatal(err)
					}
				case "newer":
					if err := editSummary(WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod), view, ws, "second", func(data *domain.Bootstrap) error {
						if data.Projects[0].Summary != "first" {
							t.Fatal("missing committed summary")
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				case "capacity":
					// Model other workspaces consuming the remaining policy capacity.
					r.mu.Lock()
					r.policyLimit = r.policyBytes - r.policy[ws]
					r.mu.Unlock()
				}
				var err error
				winner, err = view.retainMetadataLogicalSource(t.Context(), ws)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(winner.Release)
			}})
			defer f.db.commitHooks.Store(nil)
			err := editSummary(write, view, ws, "first", func(*domain.Bootstrap) error { calls++; return nil })
			if err != nil {
				t.Fatal(err)
			}
			r.policyLimit = initialLimit
			want, n := "first", 1
			if mode == "newer" {
				want, n = "second", 2
			}
			var events int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", f.data.Workspace.ID, summaryProjectID).Scan(&events); err != nil {
				t.Fatal(err)
			}
			t.Logf("statements=%d locked=%d callbacks=%d commits=%d events=%d published=%d", statements, underLock, calls, commits, events, published)
			if statements == 0 || underLock != 0 || commits != 1 || calls != 1 || events != n || published != n || documentPointStoredProject(t, f, summaryProjectID).Summary != want {
				t.Fatal("unexpected SQL or event counts")
			}
			installed, err := view.retainMetadataLogicalSource(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			defer installed.Release()
			if winner != nil && winner != installed {
				t.Fatal("late install replaced the winner")
			}
			state, err := view.WorkspacePeerState(t.Context(), ws)
			// Cancellation can prevent the post-commit certification read
			// on a network database. Preserve the commit, then catch up.
			wantCurrent := mode == "reload" || mode == "cancel" && view.dialect == "sqlite"
			if err != nil || state.Current != wantCurrent {
				t.Fatalf("incorrect freshness %+v err=%v", state, err)
			}
			if mode == "capacity" && !installed.behind.Load() {
				t.Error("declined installation did not record the missed commit")
			}
			if err := view.RefreshInstalledMetadataSource(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			state, err = view.WorkspacePeerState(t.Context(), ws)
			if err != nil || !state.Current {
				t.Fatalf("failed to recover %+v err=%v", state, err)
			}
			policy, ok := view.storedWorkspace(ws)
			if !ok || policy.Viewer.ID != f.data.Viewer.ID {
				t.Fatal("wrong viewer after recovery")
			}
		})
	}
}

// A busy install queue must not prevent the transaction from reaching its
// commit. The committed write still waits to install before delivery.
func TestProjectScopedSummaryHeldQueue(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	committed := make(chan struct{}, 1)
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[ws] != nil {
			committed <- struct{}{}
		}
	}})
	defer f.db.commitHooks.Store(nil)
	done := make(chan error, 1)
	view.writeMu.Lock()
	go func() { done <- editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, "while held", nil) }()
	select {
	case <-committed:
	case err := <-done:
		view.writeMu.Unlock()
		t.Fatalf("finished before commit: %v", err)
	case <-ctx.Done():
		view.writeMu.Unlock()
		<-done
		t.Fatal("the install queue blocked SQL")
	}
	view.writeMu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if documentPointStoredProject(t, f, summaryProjectID).Summary != "while held" {
		t.Fatal("missing committed edit")
	}
}
