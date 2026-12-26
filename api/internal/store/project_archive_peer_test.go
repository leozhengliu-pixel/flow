package store

import (
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func archiveProjectFixture(t *testing.T, count int) (scaleFixture, *SQLiteStore, string, domain.Bootstrap, time.Time) {
	t.Helper()
	peer, _, workspace := coldIncrementalFixture(t)
	return seedProjectArchive(t, peer, workspace, count)
}

func seedProjectArchive(t *testing.T, peer scaleFixture, workspace string, count int) (scaleFixture, *SQLiteStore, string, domain.Bootstrap, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	projects := documentPointProjects(count, 3, now.AddDate(-1, 0, 0))
	team := peer.data.Teams[0].ID
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.archive_seed", "", nil, func(data *domain.Bootstrap) error {
		settings := data.TeamSettings[team]
		settings.AutoArchiveMonths = 1
		data.TeamSettings[team] = settings
		for i := range projects {
			projects[i].TeamIDs = []string{team}
			projects[i].Status.Type = "completed"
			projects[i].UpdatedAt = projects[i].CreatedAt
		}
		data.Projects = projects
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, peer, workspace)
	read, found, err := view.BeginTeamMaintenanceRead(t.Context(), workspace)
	if err != nil || !found || len(read.Data.Projects) != count {
		t.Fatalf("archive snapshot found=%t err=%v", found, err)
	}
	t.Cleanup(read.Close)
	for _, project := range read.Data.Projects {
		if !projectAutoArchiveDue(project, read.Data.TeamSettings, now) {
			t.Fatal("seed project is not due")
		}
	}
	return peer, view, workspace, read.Data, now
}

// Also runs without the archive patch. Updating a credential on a second
// replica must not force the scheduler to install the whole workspace.
func TestPointProjectArchiveAfterUnrelatedPeerCommit(t *testing.T) {
	peer, view, workspace, snapshot, now := archiveProjectFixture(t, 2)
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "unrelated credential"), workspace, "api_key.updated", "", nil, func(data *domain.Bootstrap) error {
		data.APIKeys[0].Name = "new credential name"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stamp, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, stamp) {
		t.Fatalf("expected lagging replica: %v", err)
	}
	var events, locks int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "settings.project_archive" && e.AggregateID == "workspace" {
			events++
		}
	})
	var trace WorkspaceReloadTrace
	ctx := WithSQLStatementObserver(WithWorkspaceReloadTrace(t.Context(), &trace), func(query string) {
		if strings.Contains(query, "FROM workspace_states") && strings.Contains(query, "FOR UPDATE") {
			locks++
		}
	})
	delta, full := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	if err := view.ArchiveStaleProjects(ctx, workspace, snapshot, now); err != nil {
		t.Fatal(err)
	}
	delta, full = residentReloadIncrementals.Load()-delta, residentReloadFulls.Load()-full
	if events != 1 || locks != 0 || delta != 0 || full != 0 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("archive events=%d workspace locks=%d delta=%d full=%d", events, locks, delta, full)
	}
	for _, project := range snapshot.Projects {
		p := documentPointStoredProject(t, peer, project.ID)
		if p.ArchivedAt == nil || !p.ArchivedAt.Equal(now) || !p.UpdatedAt.Equal(now) || len(p.Resources) == 0 {
			t.Fatal("archive timestamps or resources were not preserved")
		}
	}
	final, err := readMetadataStamp(t.Context(), peer.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, final) {
		t.Fatalf("certified a partial installation: %v", err)
	}
}
