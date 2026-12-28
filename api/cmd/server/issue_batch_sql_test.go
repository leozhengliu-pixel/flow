package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestIssueBatchAssignmentStatements(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	team, key := f.data.Teams[0], f.data.Workspace.URLKey
	_, member := resourceAccessScaleJoin(t, f, "Assignee", idgen.New("assignee-")+"@example.test", "member", team.ID)
	at := time.Now().UTC().Add(-time.Hour)
	input := domain.BatchIssueUpdateInput{Update: domain.IssueUpdateInput{AssigneeID: &member.ID}, ExpectedVersions: domain.IssueVersions{}}
	issues := make([]domain.Issue, 100)
	for i := range issues {
		id := fmt.Sprintf("issue_%s_%05d", key, i+1)
		issues[i] = domain.Issue{ID: id, Number: i + 1, Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Title: "Assign", Version: 1,
			Team: team, State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
		input.IssueIDs = append(input.IssueIDs, id)
		input.ExpectedVersions[id] = 1
	}
	if err := repo.ImportIssues(t.Context(), key, issues); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var count atomic.Int64
	ctx := store.WithSQLStatementObserver(t.Context(), func(string) { count.Add(1) })
	const path = "/api/issues/batch"
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	r.Header = scaleSmallReadRequest(f, path).Header
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	var got []domain.Issue
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != 100 {
		t.Fatalf("status=%d issues=%d", w.Code, len(got))
	}
	for _, issue := range got {
		if issue.Assignee == nil || issue.Assignee.ID != member.ID || issue.Version != 2 || input.ExpectedVersions[issue.ID] != 1 {
			t.Fatalf("unexpected assignment for %s at version %d", issue.ID, issue.Version)
		}
		delete(input.ExpectedVersions, issue.ID)
	}
	if n := count.Load(); n == 0 || n > 160 {
		t.Fatalf("100 assignments took %d statements, want 1..160", n)
	}
}

func TestIssueBatchAccessChange(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	viewer := f.principals[4].user
	ids := []string{f.visible.ID, f.hidden.ID}
	f.editBaseline = func(data *domain.Bootstrap) {
		pinIssueFixtureAges(false, ids...)(data)
		for i := range data.Issues {
			if slices.Contains(ids, data.Issues[i].ID) {
				data.Issues[i].SubscriberIDs = []string{viewer.ID}
				data.Issues[i].Priority = 0
			}
		}
		data.Notifications, data.NotificationDeliveries = nil, nil
	}
	s := f.reset(t, "warm")
	r := f.literalRequest(viewer, nil, nil)
	_, query, err := s.issueRecordsQuery(r)
	if err != nil {
		t.Fatal(err)
	}
	if visible, err := s.store.VisibleIssueRecordIDs(r.Context(), query, ids); err != nil || !visible[f.hidden.ID] || !visible[f.visible.ID] {
		t.Fatalf("expected both issues at admission: %v", err)
	}
	f.triageMemberSnapshotsTeamMember(t, f.private, viewer.ID, false)
	w := f.batch(s, f.principals[1].user, nil, ids, map[string]any{"priority": 3}, false)
	if w.Code != http.StatusOK {
		t.Fatalf("batch status=%d", w.Code)
	}
	var notified []string
	for _, row := range f.rows(t, "SELECT owner_id,resource_id FROM workspace_content_records WHERE workspace_key=? AND kind='notification'", f.data.Workspace.URLKey) {
		if row[0] == viewer.ID {
			notified = append(notified, row[1].(string))
		}
	}
	if !slices.Equal(notified, []string{f.visible.ID}) {
		t.Fatalf("subscriber notified for %v, want only the public issue", notified)
	}
}

func TestIssueBatchMergedDelivery(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ws, member := f.data.Workspace.URLKey, f.principals[2].user
	ids := []string{f.visible.ID, f.triage.ID}
	f.editBaseline = func(data *domain.Bootstrap) {
		pinIssueFixtureAges(false, ids...)(data)
		for i := range data.Issues {
			if slices.Contains(ids, data.Issues[i].ID) {
				data.Issues[i].SubscriberIDs = []string{member.ID}
				data.Issues[i].Priority = 0
			}
		}
		// A nil collection leaves the previous case in SQL.
		data.Notifications, data.NotificationDeliveries = []domain.Notification{}, []domain.NotificationDelivery{}
	}
	email := func(want int) domain.NotificationDelivery {
		t.Helper()
		const query = `SELECT d.data,n.resource_id,n.data FROM workspace_content_records d
			JOIN workspace_content_records n ON n.workspace_key=d.workspace_key AND n.id=d.parent_id
			WHERE d.workspace_key=? AND d.kind='delivery' AND n.kind='notification'`
		var found domain.NotificationDelivery
		for _, row := range f.rows(t, query, ws) {
			var d domain.NotificationDelivery
			if err := json.Unmarshal([]byte(row[0].(string)), &d); err != nil {
				t.Fatal(err)
			}
			if d.Channel == "email" && d.RecipientID == member.ID && row[1] == f.visible.ID {
				var group domain.Notification
				if err := json.Unmarshal([]byte(row[2].(string)), &group); err != nil {
					t.Fatal(err)
				}
				if found.ID != "" || group.OccurrenceCount != want {
					t.Fatalf("duplicate email=%t, occurrences=%d want %d", found.ID != "", group.OccurrenceCount, want)
				}
				found = d
			}
		}
		if found.ID == "" {
			t.Fatal("missing email for the visible issue")
		}
		return found
	}
	// Compare the second bulk edit with the single edit's update of the same delivery.
	type answer struct {
		id       string
		version  int64
		priority int
		status   string
	}
	edit := func(bulk bool) answer {
		s := f.reset(t, "warm")
		if w := f.batch(s, f.data.Viewer, nil, ids, map[string]any{"priority": 3}, false); w.Code != http.StatusOK {
			t.Fatalf("first batch status=%d", w.Code)
		}
		before := email(1)
		change := map[string]any{"priority": 2}
		var issue domain.Issue
		if bulk {
			w := f.batch(s, f.data.Viewer, nil, ids, change, false)
			var issues []domain.Issue
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &issues) != nil || len(issues) != 2 {
				t.Fatalf("second batch status=%d issues=%d", w.Code, len(issues))
			}
			for _, item := range issues {
				if item.ID == f.visible.ID {
					issue = item
				}
			}
		} else {
			w := f.patch(s, f.data.Viewer, nil, f.visible.ID, change, false)
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &issue) != nil {
				t.Fatalf("single edit status=%d", w.Code)
			}
		}
		after := email(2)
		if issue.ID != f.visible.ID || issue.Priority != 2 || after.ID != before.ID || !after.UpdatedAt.After(before.UpdatedAt) {
			t.Fatalf("bulk=%t issue=%s priority=%d same email=%t updated=%v to %v", bulk, issue.ID, issue.Priority, after.ID == before.ID, before.UpdatedAt, after.UpdatedAt)
		}
		return answer{issue.ID, issue.Version, issue.Priority, after.Status}
	}
	if want, got := edit(false), edit(true); got != want {
		t.Fatalf("bulk edit = %+v, single edit = %+v", got, want)
	}
}
