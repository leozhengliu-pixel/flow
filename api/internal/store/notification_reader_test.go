package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A row stored under an issue follows that issue. The others are judged by
// their sources, also one whose issue is gone and one of an older version that
// is stored under nothing. A page reads on past hidden rows, and every read
// leaves out the same ones.
func TestInboxReadsLeaveOutHiddenRows(t *testing.T) {
	repo, data := notificationStateScaleStore(t)
	workspace, person := data.Workspace.URLKey, data.Viewer.ID
	now := time.Now().UTC()
	issues := []domain.Issue{}
	for _, name := range []string{"open", "closed"} {
		team := domain.Team{ID: idgen.New("reader-team-"), Key: fmt.Sprintf("R%d", len(issues)), Name: name}
		issues = append(issues, domain.Issue{ID: idgen.New("reader-issue-"), Identifier: team.Key + "-1", Number: 1, Title: name, Team: team, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now,
			State: domain.WorkflowState{ID: idgen.New("reader-state-"), TeamID: team.ID, Name: "Todo", Type: "unstarted"}})
	}
	if err := repo.MutateWorkspace(WithColdWork(ContextWithActor(t.Context(), data.Viewer), "workspace fixture"), workspace, "test.reader", "", nil, func(d *domain.Bootstrap) error {
		for _, issue := range issues {
			d.Teams, d.States, d.Issues = append(d.Teams, issue.Team), append(d.States, issue.State), append(d.Issues, issue)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tx, err := repo.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	want, hidden := []string{}, []string{}
	read := now
	for i := range 120 {
		row := domain.Notification{ID: idgen.New("reader-"), RecipientID: person, Actor: data.Viewer, SourceType: "project", SourceID: "open project", ProjectID: "open project", CreatedAt: now.Add(-time.Duration(i/2) * time.Minute), UpdatedAt: now}
		resource, open := row.SourceID, true
		switch {
		case i%40 == 39:
			row.SourceType, row.ProjectID, row.IssueID, row.SourceID = "issue", "", issues[0].ID, issues[0].ID
			resource = row.IssueID
		case i%40 == 38:
			resource = "" // as older versions stored it
		case i%40 == 37:
			row.ReadAt = &read
		case i%4 == 0:
			row.IssueID, resource, open = issues[1].ID, issues[1].ID, false
		case i%4 == 1:
			row.IssueID, resource, open = "gone", "gone", false
		case i%4 == 2:
			row.SourceID, row.ProjectID, resource, open = "closed project", "closed project", "", false
		default:
			row.SourceID, row.ProjectID, resource, open = "closed project", "closed project", "closed project", false
		}
		if err := writeContentRecord(t.Context(), tx, workspace, "notification", resource, row); err != nil {
			t.Fatal(err)
		}
		if open {
			want = append(want, row.ID)
		} else {
			hidden = append(hidden, row.ID)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	query := NotificationQuery{Workspace: workspace, UserID: person, Limit: 2, Issues: &IssueRecordAccess{UserID: person, WorkspaceID: data.Workspace.ID, VisibleTeamIDs: []string{issues[0].Team.ID}},
		Judge: func(_ context.Context, rows []domain.Notification) (map[string]bool, error) {
			closed := map[string]bool{}
			for _, row := range rows {
				if row.IssueID == issues[0].ID || row.IssueID == issues[1].ID {
					t.Errorf("a row about an issue that exists is judged by its sources: %+v", row)
				}
				closed[row.ID] = row.IssueID != "" || row.ProjectID != "open project"
			}
			for id := range closed {
				if !closed[id] {
					delete(closed, id)
				}
			}
			return closed, nil
		}}
	unread := len(want) - 3
	got := []string{}
	for page := query; ; {
		result, err := repo.QueryNotifications(t.Context(), page)
		if err != nil {
			t.Fatal(err)
		}
		if result.UnreadCount != unread {
			t.Errorf("a page counts %d unread, want %d", result.UnreadCount, unread)
		}
		for _, row := range result.Notifications {
			got = append(got, row.ID)
		}
		if !result.HasMore {
			break
		}
		if len(result.Notifications) != 2 || len(got) > len(want) {
			t.Fatalf("a page has %d rows after %d of %d", len(result.Notifications), len(got), len(want))
		}
		page.Cursor = result.NextCursor
	}
	sorted := func(ids []string) []string { ids = slices.Clone(ids); slices.Sort(ids); return ids }
	if !slices.Equal(sorted(got), sorted(want)) {
		t.Errorf("the pages list %d rows, want %d", len(got), len(want))
	}
	state, err := repo.ReadableNotificationState(t.Context(), query)
	if err != nil || state.UnreadCount != unread {
		t.Errorf("the number is %d (%v), want %d", state.UnreadCount, err, unread)
	}
	about, others, err := repo.HiddenNotifications(t.Context(), query)
	if err != nil || !slices.Equal(sorted(append(about, others...)), sorted(hidden)) {
		t.Errorf("%d rows are hidden (%v), want %d", len(about)+len(others), err, len(hidden))
	}
	// More hidden rows than a statement can name, the first pages only of those.
	if tx, err = repo.db.BeginTx(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range 70_000 {
		id := fmt.Sprintf("0-%05d", i)
		others = append(others, id)
		if i < 1_100 {
			if err := writeContentRecord(t.Context(), tx, workspace, "notification", "closed project", domain.Notification{ID: id, RecipientID: person, Actor: data.Viewer, SourceType: "project", SourceID: "closed project", ProjectID: "closed project", CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	updated, err := repo.BatchReadableNotificationRecords(t.Context(), query, others, domain.NotificationBatchInput{Action: "deleteAll"}, nil)
	if err != nil || updated != len(want) {
		t.Errorf("deleting all changed %d rows (%v), want %d", updated, err, len(want))
	}
	// Nothing unread is left, and the number still has its revision.
	if state, err = repo.ReadableNotificationState(t.Context(), query); err != nil || state.UnreadCount != 0 || state.Revision == "" {
		t.Errorf("after deleting all the state is %+v (%v)", state, err)
	}
}
