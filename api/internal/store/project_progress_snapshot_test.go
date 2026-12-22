package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectProgressPinnedSnapshot(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	workspace, user := f.data.Workspace.URLKey, f.data.Viewer.ID
	const id = "progress-pinned"
	const private = "progress-private"
	date := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	write := func(move bool) {
		t.Helper()
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.progress_pinned", "", nil, func(data *domain.Bootstrap) error {
			if !move {
				data.Teams = append(data.Teams, domain.Team{ID: private, Key: "PPV", Private: true})
				data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Pinned progress", TeamIDs: []string{f.data.Teams[0].ID}, ArchivedAt: &date, ProgressHistory: []domain.ProjectProgressHistoryPoint{{Date: date, Value: 1}}})
			} else {
				for i := range data.Projects {
					if data.Projects[i].ID == id {
						data.Projects[i].TeamIDs = []string{private}
						data.Projects[i].ProgressHistory = []domain.ProjectProgressHistoryPoint{{Date: date, Value: 2}}
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	write(false)
	view, err := OpenDatabaseContext(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	view.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	before := view.MetadataWorkUsedForTesting()
	snap, err := view.BeginIssueReadSnapshot(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	pinned := snap.Context()
	window := ProjectProgressWindow{Limit: 1}
	check := func(in context.Context, ws, principal string, key *domain.APIKey, want error) {
		t.Helper()
		budget := view.MetadataWorkUsedForTesting()
		result, err := view.BeginProjectProgressRead(in, ws, principal, key, id, window)
		if result != nil {
			result.Close()
		}
		if result != nil || !errors.Is(err, want) {
			t.Fatalf("unexpected page=%t err=%v, want %v", result != nil, err, want)
		}
		if got := view.MetadataWorkUsedForTesting(); got != budget {
			t.Fatalf("refusal retained work %d, want %d", got, budget)
		}
	}
	check(pinned, "other", user, nil, ErrPeerSnapshotRequired)
	check(pinned, workspace, "", nil, ErrAuthForbidden)
	check(pinned, workspace, user, &domain.APIKey{Actor: "app"}, ErrAuthForbidden)
	check(pinned, workspace, user, &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{private}}, ErrAuthForbidden)
	held := pinned.Value(workspaceReadKey{}).(workspaceRead)
	held.reader = &sqlTx{database: view.db}
	check(context.WithValue(pinned, workspaceReadKey{}, held), workspace, user, nil, ErrPeerSnapshotRequired)
	binding := pinned.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	binding.stamp.revision++
	check(context.WithValue(pinned, issueRecordSQLSnapshotKey{}, binding), workspace, user, nil, ErrPeerSnapshotRequired)

	// Move the project into a private team after pinning. The old authorized
	// page can still be built, but validation must prevent delivery.
	write(true)
	budget := view.MetadataWorkUsedForTesting()
	read, err := view.BeginProjectProgressRead(pinned, workspace, user, nil, id, window)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if got := read.History.ProgressHistory; len(got) != 1 || got[0].Value != 1 {
		t.Fatalf("torn history: %+v", got)
	}
	if got := view.MetadataWorkUsedForTesting(); got <= budget {
		t.Fatalf("output not charged: %d <= %d", got, budget)
	}
	if _, err := snap.End(); err != nil {
		t.Fatal(err)
	}
	if err := snap.Validate(); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("delivered a revoked page: %v", err)
	}
	read.Close()
	read.Close()
	snap.Close()
	if got := view.MetadataWorkUsedForTesting(); got != before {
		t.Fatalf("page retained work %d, want %d", got, before)
	}
	check(ctx, workspace, user, nil, sql.ErrNoRows)
}
