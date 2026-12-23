package store

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestPointProjectArchiveRechecksInputs(t *testing.T) {
	for _, change := range []string{"disable", "refresh", "other", "policy", "firstRename"} {
		t.Run(change, func(t *testing.T) {
			f, view, workspace, snapshot, now := archiveProjectFixture(t, 2)
			team := snapshot.Projects[0].TeamIDs[0]
			id := snapshot.Projects[0].ID
			// Persist the normalized scope before exercising a name-only edit.
			// Keep the original first-rename interleaving as a separate case.
			if change == "other" || change == "policy" {
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.archive_scope", "", nil, func(data *domain.Bootstrap) error {
					data.APIKeys[0].Name = "initial name"
					data.APIKeys[0].TeamRestriction = "all"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			before, err := readMetadataStamp(t.Context(), f.db, workspace)
			if err != nil {
				t.Fatal(err)
			}
			epoch, err := f.AuthzEpoch(t.Context(), before.workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			var changedPolicy bool
			var attempts, events int
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "settings.project_archive" {
					events++
				}
			})
			var trace WorkspaceReloadTrace
			ctx := WithSQLStatementObserver(WithWorkspaceReloadTrace(t.Context(), &trace), func(query string) {
				// Interleave after the snapshot closes but before the first
				// lock. No wall-clock sleeps or shared test hooks.
				if !strings.HasPrefix(query, "SELECT generation FROM record_journal_mode") {
					return
				}
				attempts++
				if attempts != 1 {
					return
				}
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.archive_peer", "", nil, func(data *domain.Bootstrap) error {
					switch change {
					case "disable":
						s := data.TeamSettings[team]
						s.AutoArchiveMonths = -1
						data.TeamSettings[team] = s
					case "refresh":
						for i := range data.Projects {
							if data.Projects[i].ID == id {
								data.Projects[i].UpdatedAt = now
								data.Projects[i].Name = "updated by peer"
							}
						}
					case "policy":
						data.APIKeys[0].TeamRestriction = "selected"
						data.APIKeys[0].TeamIDs = []string{team}
					case "other", "firstRename":
						data.APIKeys[0].Name = "unrelated peer"
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				after, err := readMetadataStamp(t.Context(), f.db, workspace)
				if err != nil || after.revision <= before.revision {
					t.Fatalf("peer did not advance metadata: %v", err)
				}
				updated, err := f.AuthzEpoch(t.Context(), before.workspaceID)
				if err != nil {
					t.Fatal(err)
				}
				changedPolicy = updated != epoch
				if change == "other" && changedPolicy || change == "policy" && !changedPolicy {
					t.Fatalf("unexpected policy change=%t", changedPolicy)
				}
				t.Logf("peer policy changed=%t", changedPolicy)
			})
			if err := view.ArchiveStaleProjects(ctx, workspace, snapshot, now); err != nil {
				t.Fatal(err)
			}
			wantAttempts, wantEvents := 1, 1
			if change == "refresh" || change == "policy" || change == "firstRename" && changedPolicy {
				wantAttempts = 2
			}
			if change == "disable" {
				wantEvents = 0
			}
			if events != wantEvents || attempts != wantAttempts || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
				t.Fatalf("archive attempts=%d events=%d delta=%d full=%d", attempts, events, trace.DeltaAttempts, trace.FullAttempts)
			}
			for _, project := range snapshot.Projects {
				p := documentPointStoredProject(t, f, project.ID)
				want := change != "disable" && !(change == "refresh" && project.ID == id)
				if (p.ArchivedAt != nil) != want || change == "refresh" && project.ID == id && p.Name != "updated by peer" {
					t.Fatalf("archive overwrote %s", project.ID)
				}
			}
		})
	}
}

func TestPointProjectArchiveBatch(t *testing.T) {
	f, view, workspace, snapshot, now := archiveProjectFixture(t, 101)
	snapshot.Projects = slices.Clone(snapshot.Projects)
	slices.Reverse(snapshot.Projects)
	events := 0
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "settings.project_archive" {
			events++
		}
	})
	for batch := range 2 {
		if err := view.ArchiveStaleProjects(t.Context(), workspace, snapshot, now); err != nil {
			t.Fatal(err)
		}
		if events != 1 {
			t.Fatalf("repeated archive events=%d", events)
		}
		if batch == 0 {
			// The first 100 selected keys, not the first 100 in SQL order.
			for i, project := range snapshot.Projects {
				if (documentPointStoredProject(t, f, project.ID).ArchivedAt != nil) != (i < 100) {
					t.Fatalf("wrong archive target %d", i)
				}
			}
		}
	}
	snapshot.Projects = snapshot.Projects[100:]
	if err := view.ArchiveStaleProjects(t.Context(), workspace, snapshot, now); err != nil {
		t.Fatal(err)
	}
	if events != 2 || documentPointStoredProject(t, f, snapshot.Projects[0].ID).ArchivedAt == nil {
		t.Fatal("second batch lost its remaining project")
	}
}

func TestPointProjectArchiveImportedAggregate(t *testing.T) {
	f, view, workspace, snapshot, now := archiveProjectFixture(t, 1)
	// A credential-independent nested resource imported after the local
	// installation shadows the literal archive aggregate ID.
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.archive_import", "", nil, func(data *domain.Bootstrap) error {
		resource := &data.Projects[0].Resources[0]
		resource.ID, resource.Title = "workspace", "imported archive resource"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fresh := coldIncrementalReloadedView(t, f, workspace)
	prior, err := fresh.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer prior.Release()
	var payload []byte
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "settings.project_archive" {
			payload = bytes.Clone(e.Payload)
		}
	})
	if err := view.ArchiveStaleProjects(t.Context(), workspace, snapshot, now); err != nil {
		t.Fatal(err)
	}
	after, err := coldIncrementalReloadedView(t, f, workspace).retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Release()
	oracle, err := fresh.prepareMetadataAggregatePublication(t.Context(), metadataAggregateImage{Source: prior}, metadataAggregateImage{Source: after}, RecordKey{ID: "workspace"}, false, nil, "settings.project_archive")
	if err != nil {
		t.Fatal(err)
	}
	defer oracle.Close()
	if !bytes.Contains(payload, []byte("imported archive resource")) || !bytes.Equal(payload, oracle.RealtimePayload) {
		t.Fatal("archive changed the legacy aggregate winner or bytes")
	}
}

func TestPointProjectArchiveMissingVersion(t *testing.T) {
	f, view, workspace, snapshot, now := archiveProjectFixture(t, 2)
	key := RecordKey{"projects", snapshot.Projects[0].ID}
	where, args := recordFencePredicate(workspace, []RecordKey{key}, f.dialect == "sqlite")
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM record_versions WHERE "+where, args...); err != nil {
		t.Fatal(err)
	}
	if err := view.ArchiveStaleProjects(t.Context(), workspace, snapshot, now); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("missing version accepted: %v", err)
	}
	for _, p := range snapshot.Projects {
		if documentPointStoredProject(t, f, p.ID).ArchivedAt != nil {
			t.Fatal("failed batch still archived a project")
		}
	}
}

func TestPointProjectArchiveLateInstall(t *testing.T) {
	f, view, workspace, snapshot, now := archiveProjectFixture(t, 2)
	first, second := snapshot, snapshot
	first.Projects, second.Projects = snapshot.Projects[:1], snapshot.Projects[1:]
	var winner *metadataLogicalSource
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[workspace] == nil || tx.context().Value(pausedCommitKey{}) == nil {
			return
		}
		if err := view.ArchiveStaleProjects(t.Context(), workspace, second, now); err != nil {
			t.Fatal(err)
		}
		var err error
		winner, err = view.retainMetadataLogicalSource(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(winner.Release)
	}})
	defer f.db.commitHooks.Store(nil)
	if err := view.ArchiveStaleProjects(context.WithValue(t.Context(), pausedCommitKey{}, true), workspace, first, now); err != nil {
		t.Fatal(err)
	}
	installed, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer installed.Release()
	if installed != winner || !installed.behind.Load() {
		t.Fatal("late publication displaced or certified a newer installation")
	}
	for _, project := range snapshot.Projects {
		if documentPointStoredProject(t, f, project.ID).ArchivedAt == nil {
			t.Fatal("missing archived project")
		}
	}
}
