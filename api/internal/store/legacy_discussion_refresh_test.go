package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestLegacyDiscussionRefreshOutsideLocks(t *testing.T) {
	for _, mode := range []string{"current", "delta", "no-base", "coordinator-race", "cancel", "callback-retry", "releases"} {
		t.Run(mode, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{
				{ID: "p21-project", Name: "Selected"},
				{ID: summaryProjectID, Name: "Other"},
			}, nil)
			ws := f.data.Workspace.URLKey
			scaleCompleteWorkspaceCatalog(t, f, ws)
			f.db.boundedCatalog.Store(true)
			t.Cleanup(func() { f.db.boundedCatalog.Store(false) })
			view := coldIncrementalReloadedView(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			advance := func() {
				t.Helper()
				if err := editSummary(summaryEditContext(t.Context(), f.data.Viewer), peer, ws, "peer edit", nil); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "no-base" || mode == "cancel" || mode == "current" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			if mode != "coordinator-race" && mode != "current" && mode != "callback-retry" {
				advance()
			}
			ctx, cancel := context.WithCancel(withMutationAggregateID(scaleResourceOutputContext(t), issue.ID))
			defer cancel()
			ctx, timestamps := view.WithMetadataTimestampInputs(ContextWithActor(ctx, f.data.Viewer))
			var coordinated bool
			var locks, scans, locked, callbacks int
			event := "comment.updated"
			if mode == "releases" {
				ctx = ContextWithIssueReleasesMutation(ctx, issue.ID, nil)
				event = "issue.releases_updated"
			} else {
				view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
					locks++
					if key != ws {
						t.Fatal("wrong coordinator key")
					}
					if mode == "coordinator-race" && locks == 1 {
						advance()
					}
					coordinated = true
					defer func() { coordinated = false }()
					return apply()
				}))
			}
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if coordinated || !view.writeMu.TryLock() {
					locked++
				} else {
					view.writeMu.Unlock()
				}
				if mode == "cancel" {
					cancel()
				}
			})
			const timestamp = "2026-12-20T09:00:00Z"
			err := view.mutateBoundedLegacyDiscussion(ctx, ws, event, nil, func(data *domain.Bootstrap) (string, error) {
				callbacks++
				if coordinated != (mode != "releases") || data.Viewer.ID != f.data.Viewer.ID || data.Workspace.ID != f.data.Workspace.ID {
					t.Fatal("unexpected coordination or identity")
				}
				if err := view.checkResidentMutationCopy(ctx, ws); err != nil {
					t.Fatal("stale callback", err)
				}
				if _, err := timestamps.ParseRFC3339(timestamp); err != nil {
					t.Fatal("timestamp lease not bound", err)
				}
				if mode == "callback-retry" && callbacks == 1 {
					return issue.ID, ErrConcurrentWrite
				}
				return issue.ID, ErrNoMutation
			})
			if _, parseErr := timestamps.ParseRFC3339(timestamp); !errors.Is(parseErr, ErrMetadataRecordQuery) {
				t.Fatal("timestamp binding outlived the attempt", parseErr)
			}
			if locked != 0 {
				t.Fatalf("%d of %d scans under a lock", locked, scans)
			}
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) || callbacks != 0 || locks != 0 {
					t.Fatalf("cancel: err=%v callbacks=%d locks=%d", err, callbacks, locks)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantLocks, wantCallbacks := 1, 1
			switch mode {
			case "coordinator-race":
				wantLocks = 2
			case "callback-retry":
				wantLocks, wantCallbacks = 2, 2
			case "releases":
				wantLocks = 0
			}
			if callbacks != wantCallbacks || locks != wantLocks || (scans == 0) != (mode == "current" || mode == "callback-retry") {
				t.Fatalf("callbacks=%d locks=%d scans=%d", callbacks, locks, scans)
			}
		})
	}
}
