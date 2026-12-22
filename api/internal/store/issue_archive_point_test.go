package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func checkStoredArchiveMonths(t *testing.T, view *SQLiteStore, ws, team string, want int) {
	t.Helper()
	var raw []byte
	if err := view.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='teamSettings' AND record_key=?", ws, team).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored domain.TeamSettings
	if err := json.Unmarshal(raw, &stored); err != nil || stored.TeamID != team || stored.AutoArchiveMonths != want {
		t.Fatalf("SQL team=%q months=%d want=%d err=%v", stored.TeamID, stored.AutoArchiveMonths, want, err)
	}
}

func archivePointFixture(t *testing.T) (scaleFixture, *SQLiteStore, domain.Issue, time.Time) {
	t.Helper()
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	at := now.AddDate(0, -3, 0)
	team := domain.Team{ID: "archive-team", Key: "ARC", Name: "Archive", Private: true}
	state := domain.WorkflowState{ID: "archive-completed", TeamID: team.ID, Name: "Completed", Type: "completed"}
	project := domain.Project{ID: "archive-project", Name: "Selected", CreatedAt: at, Status: domain.ProjectStatus{ID: "archive-planned", Name: "Planned", Type: "planned"}}
	issue := domain.Issue{
		ID: "archive-issue", Identifier: "ARC-1", Number: 1, Version: 1, Title: "Completed issue",
		Team: team, State: state, Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at, CompletedAt: &at,
		Project: &domain.ProjectSummary{ID: project.ID, Name: project.Name},
	}
	// Create the settings row together with its team. A reload of a bare
	// team synthesizes default settings, and a subsequent delta against a
	// missing SQL row must preserve a possible concurrent deletion.
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.archive_issue_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, team)
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, AutoArchiveMonths: 1}
		data.States = append(data.States, state)
		data.Projects = append(data.Projects, project)
		data.Issues = append(data.Issues, issue)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	data, source, err := view.issuePointImage(WithIssueRecordMutations(t.Context(), issue.ID), ws, true)
	if err != nil {
		t.Fatal(err)
	}
	source.Release()
	var row []byte
	var live domain.Issue
	if err := view.db.QueryRowContext(t.Context(), "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", ws, issue.ID).Scan(&row); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(row, &live); err != nil {
		t.Fatal(err)
	}
	normalizeIssueRecord(&live)
	checkStoredArchiveMonths(t, view, ws, team.ID, 1)
	if policy := data.TeamSettings[team.ID]; policy.TeamID != team.ID || policy.AutoArchiveMonths != 1 {
		t.Fatalf("policy team=%q months=%d", policy.TeamID, policy.AutoArchiveMonths)
	}
	if !ScheduledIssueArchiveScope(issue.Team.ID, now).archive.eligible(&data, live) {
		t.Fatalf("ineligible fixture: state=%s sameTeam=%v archived=%v age=%v months=%d teams=%d", live.State.Type, live.Team.ID == issue.Team.ID, live.ArchivedAt != nil, now.Sub(live.UpdatedAt), data.TeamSettings[issue.Team.ID].AutoArchiveMonths, len(data.Teams))
	}
	return f, view, live, now
}

func TestIssueArchivePoint(t *testing.T) {
	f, view, issue, now := archivePointFixture(t)
	ws := f.data.Workspace.URLKey
	scope := ScheduledIssueArchiveScope(issue.Team.ID, now)
	ctx, cancel := context.WithTimeout(WithIssueRecordMutations(t.Context(), issue.ID), 10*time.Second)
	defer cancel()
	if !view.archivePointWrite(ctx, &issue.Version, scope) ||
		view.archivePointWrite(ctx, &issue.Version, IssueMutationScope{Payload: scope.Payload}) ||
		view.archivePointWrite(ctx, nil, scope) ||
		view.archivePointWrite(ContextWithActor(ctx, f.data.Viewer), &issue.Version, scope) ||
		view.archivePointWrite(priorityTestPolicy(t, view, ws), &issue.Version, scope) {
		t.Fatal("invalid archive scope selection")
	}
	before, err := readMetadataStamp(ctx, view.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	view.writeMu.Lock()
	defer view.writeMu.Unlock()
	calls := 0
	edit := func(data *domain.Bootstrap, target *domain.Issue) error {
		calls++
		if data.Viewer.ID != f.data.Viewer.ID || data.TeamSettings[target.Team.ID].AutoArchiveMonths != 1 {
			t.Fatal("wrong default viewer or team settings")
		}
		target.ArchivedAt = &now
		target.UpdatedAt = now
		RecordIssueActivity(data, target.ID, domain.ActivityEvent{ID: "archive-point-activity", Type: "issue.archived", Actor: data.Viewer, CreatedAt: now, Metadata: domain.ActivityMetadata{"automation": "autoArchive"}})
		return nil
	}
	for _, kind := range []string{"project", "title", "team", "state"} {
		called := false
		_, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, scope, func(data *domain.Bootstrap, target *domain.Issue) error {
			called = true
			target.ArchivedAt = &now
			target.UpdatedAt = now
			switch kind {
			case "project":
				target.Project.ID = "different"
			case "title":
				target.Title += "!"
			case "team":
				target.Team.ID = "different"
			case "state":
				target.State.Type = "started"
			}
			return nil
		})
		if !called || !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatalf("bad %s postimage called=%v: %v", kind, called, err)
		}
	}
	if _, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, ScheduledIssueArchiveScope(issue.Team.ID, issue.UpdatedAt), edit); err != nil || calls != 0 {
		t.Fatalf("not due: calls=%d err=%v", calls, err)
	}
	got, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, scope, edit)
	if err != nil || got.ArchivedAt == nil || !got.ArchivedAt.Equal(now) || got.Version != issue.Version+1 {
		t.Fatalf("version=%d archive=%v err=%v", got.Version, got.ArchivedAt, err)
	}
	if _, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, scope, edit); !errors.Is(err, ErrIssueVersion) || calls != 1 {
		t.Fatalf("duplicate: calls=%d err=%v", calls, err)
	}
	if after, err := readMetadataStamp(ctx, view.db, ws); err != nil || before != after {
		t.Fatalf("metadata changed: %v -> %v err=%v", before, after, err)
	}
	var raw []byte
	var payload map[string]string
	if err := view.db.QueryRowContext(ctx, "SELECT payload FROM domain_events WHERE workspace_id=? AND event_type='issue.updated' AND aggregate_id=?", f.data.Workspace.ID, issue.ID).Scan(&raw); err != nil || json.Unmarshal(raw, &payload) != nil || len(payload) != 1 || payload["automation"] != "archive" {
		t.Fatalf("unexpected event: %v", err)
	}
	var activity domain.ActivityEvent
	if err := view.db.QueryRowContext(ctx, "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='activity' AND resource_id=? AND id=?", ws, issue.ID, "archive-point-activity").Scan(&raw); err != nil || json.Unmarshal(raw, &activity) != nil || activity.Actor.ID != f.data.Viewer.ID || activity.Type != "issue.archived" {
		t.Fatalf("missing archive activity: %v", err)
	}
	var jobs int
	if err := view.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind=?", ws, PostCommitProjectProgress).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("jobs=%d err=%v", jobs, err)
	}
}

func TestIssueArchivePointSettings(t *testing.T) {
	f, view, issue, now := archivePointFixture(t)
	ws := f.data.Workspace.URLKey
	ctx := WithIssueRecordMutations(t.Context(), issue.ID)
	_, source, err := view.issuePointImage(ctx, ws, true)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "test.archive_issue_disabled", "", nil, func(data *domain.Bootstrap) error {
		settings := data.TeamSettings[issue.Team.ID]
		settings.AutoArchiveMonths = -1
		data.TeamSettings[issue.Team.ID] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkStoredArchiveMonths(t, view, ws, issue.Team.ID, -1)
	tx := beginFenceTx(t, view)
	defer tx.Rollback()
	if err := view.lockIssueArchive(ctx, tx, ws, source); !errors.Is(err, ErrConcurrentWrite) || errors.Is(err, errMutationCopyStale) {
		t.Fatalf("disabled settings accepted: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	installed, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer installed.Release()
	installed.behind.Store(true)
	_, err = view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, ScheduledIssueArchiveScope(issue.Team.ID, now), func(*domain.Bootstrap, *domain.Issue) error { t.Fatal("disabled team ran callback"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !conflictSignalBehind(view, ws) {
		t.Fatal("scheduled archive refreshed the installed workspace")
	}
}

func TestIssueArchivePointContention(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f, view, issue, now := archivePointFixture(t)
	ws := f.data.Workspace.URLKey
	ctx, cancel := context.WithTimeout(WithIssueRecordMutations(t.Context(), issue.ID), 15*time.Second)
	defer cancel()
	for _, query := range []string{
		"SELECT 1 FROM metadata_field_versions WHERE workspace_key=? AND field='teamSettings' FOR UPDATE",
		"SELECT 1 FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' FOR UPDATE",
	} {
		writer := beginFenceTx(t, f.SQLiteStore)
		defer writer.Rollback()
		var one int
		if err := writer.QueryRowContext(ctx, query, ws).Scan(&one); err != nil {
			t.Fatal(err)
		}
		_, err := view.UpdateIssueRecord(ctx, ws, issue.ID, &issue.Version, ScheduledIssueArchiveScope(issue.Team.ID, now), func(*domain.Bootstrap, *domain.Issue) error { t.Fatal("ran while blocked"); return nil })
		if !errors.Is(err, ErrConcurrentWrite) {
			t.Fatalf("contended archive: %v", err)
		}
		if err := writer.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}
