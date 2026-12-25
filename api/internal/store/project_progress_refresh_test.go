package store

import (
	"context"
	"encoding/json"
	"errors"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectProgressRefreshOutsideLock(t *testing.T) {
	for _, mode := range []string{"delta", "no-base", "cancel", "install-race"} {
		t.Run(mode, func(t *testing.T) {
			// The loaded projects have missing histories. Invalidate their
			// generation between startup admission and the first backfill.
			peer, view, ws := coldIncrementalFixture(t)
			stamp, head, _ := view.residentStamp(ws)
			if mode != "delta" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			change := func(name string) {
				t.Helper()
				raw := []byte(`{"id":"ci-key-1","name":"` + name + `","prefix":"flw_1","scopes":["read"],"teamIds":[]}`)
				if _, err := peer.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'", raw, ws); err != nil {
					t.Fatal(err)
				}
			}
			change("First")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var trace WorkspaceReloadTrace
			var scans, locked, prepared int
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if !view.writeMu.TryLock() {
					locked++
					return
				}
				view.writeMu.Unlock()
			})
			hook := func() {
				prepared++
				switch mode {
				case "cancel":
					cancel()
				case "install-race":
					change("Second")
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			err := view.backfillInstalledProjectProgress(WithWorkspaceReloadTrace(ctx, &trace), ws)
			residentReloadBeforeInstall.Store(nil)
			if scans == 0 || locked != 0 || prepared != 1 || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatalf("scans=%d locked=%d prepared=%d work=%d err=%v", scans, locked, prepared, view.MetadataWorkUsedForTesting(), err)
			}
			if mode == "cancel" || mode == "install-race" {
				if mode == "cancel" && !errors.Is(err, context.Canceled) ||
					mode == "install-race" && (!errors.Is(err, errResidentReloadRace) || !errors.Is(err, ErrConcurrentWrite)) {
					t.Fatalf("unexpected refresh result: %v", err)
				}
				if now, applied, _ := view.residentStamp(ws); now != stamp || applied != head {
					t.Fatal("failed preparation advanced the local generation")
				}
				return
			}
			if !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("expected a fresh pending check on the background retry, got %v", err)
			}
			if mode == "delta" && (trace.DeltaAttempts != 1 || trace.FullAttempts != 0) ||
				mode == "no-base" && trace.FullAttempts != 1 {
				t.Fatalf("unexpected recovery: %+v", trace)
			}
			coldIncrementalAssertExact(t, peer, view, ws, "after startup refresh")
		})
	}
}

// A server that predates the journal can write between the startup load and
// the backfill. Startup already holds the startup lock: the repair of that gap
// must not wait for it a second time.
func TestProjectProgressStartupRepairsJournalGap(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ws := f.data.Workspace.URLKey
	at := time.Now().UTC().Truncate(time.Second)
	// Without issues only a start date gives a project a history.
	start := at.AddDate(0, 0, -21).Format("2006-01-02")
	project := domain.Project{ID: "startup-gap", Name: "Startup gap", SlugID: "startup-gap-001122334455", StartDate: &start, CreatedAt: at, UpdatedAt: at}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.progress_startup", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, project)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if points := storedProgress(t, f.SQLiteStore, ws, project.ID); len(points) != 0 {
		t.Fatalf("the fixture already has a history: %+v", points)
	}
	written := false
	var peerErr error
	oldServerWrites := func() error {
		// One journaled change advances the revision, one row change does not
		// reach the journal.
		project := project
		project.Name = "Renamed"
		raw, err := json.Marshal(project)
		if err != nil {
			return err
		}
		if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='projects' AND record_key=?", raw, ws, project.ID); err != nil {
			return err
		}
		if _, err := f.db.DB.ExecContext(t.Context(), rewriteSQL(`UPDATE workspace_memberships SET role='member' WHERE workspace_id=? AND user_id=?`, f.dialect), f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
			return err
		}
		if f.RecordJournalCapture() == RecordJournalCaptureApplication {
			if _, err := f.ScheduleRecordJournalResync(t.Context(), ws); err != nil {
				return err
			}
		}
		if err := checkRecordJournalCoverage(t.Context(), f.db, ws); !errors.Is(err, ErrRecordJournalCoverage) {
			return errors.Join(errors.New("the old server left no journal gap"), err)
		}
		return nil
	}
	// The last stage before the backfill reads the applied migrations.
	ctx := WithSQLStatementObserver(t.Context(), func(string) {
		if !written && strings.Contains(string(debug.Stack()), ").runDataMigrations(") {
			written = true
			peerErr = oldServerWrites()
		}
	})
	config.MigrationLockTimeout = 5 * time.Second
	started, err := OpenDatabaseContext(ctx, config)
	if err != nil || peerErr != nil {
		t.Fatalf("startup: %v; old server: %v", err, peerErr)
	}
	defer started.Close()
	if !written || len(storedProgress(t, started, ws, project.ID)) == 0 {
		t.Fatalf("old server wrote: %t; the history is still missing", written)
	}
	if err := checkRecordJournalCoverage(t.Context(), started.db, ws); err != nil {
		t.Fatalf("startup left the journal gap: %v", err)
	}
}
