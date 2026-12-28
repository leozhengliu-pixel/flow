package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func issueGroupSQL(q string, args []any) string {
	read := strings.HasPrefix(q, "SELECT ")
	switch {
	case strings.HasPrefix(q, "SELECT id FROM issue_records WHERE workspace_key=? AND parent_id"):
		if strings.Contains(q, "parent_id=?") || strings.Contains(q, "ORDER BY parent_id,id") {
			return "recheck"
		}
		return "children"
	case strings.HasPrefix(q, "SELECT id,COALESCE(parent_id,") ||
		strings.HasPrefix(q, "SELECT id,data FROM issue_records") && strings.Contains(q, " ORDER BY "):
		return "issueLock"
	case strings.HasPrefix(q, "SELECT last_number FROM issue_number_sequences"):
		return "sequence"
	case strings.HasPrefix(q, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?") ||
		strings.HasPrefix(q, "SELECT id,collection_order,data FROM issue_records"):
		return "prior"
	case strings.HasPrefix(q, "INSERT INTO issue_records("):
		return "upsert"
	case strings.Contains(q, "workspace_content_records") && len(args) > 1:
		switch args[1] {
		case "issue_field_history":
			if read {
				return "historyRead"
			}
			return "historyWrite"
		case "activity":
			return "activities"
		case "notification", "delivery":
			return "notifications"
		}
	case strings.Contains(q, "issue_search"):
		return "search"
	case strings.HasPrefix(q, "SELECT issue_id,") && strings.Contains(q, " WHERE workspace_key=? AND issue_id IN ("):
		return "indexRead"
	case !read && strings.Contains(q, "issue_") && (strings.Contains(q, "_records") || strings.Contains(q, "issue_identifier_aliases")):
		return "indexWrite"
	case strings.Contains(q, "application_task"):
		return "tasks"
	case strings.Contains(q, "record_journal") || strings.Contains(q, "record_versions"):
		return "journal"
	case strings.Contains(q, "issue_records"):
		return "discovery"
	}
	return "other"
}

type issueGroupTrace struct {
	mu     sync.Mutex
	counts map[string]int
}

func (s *issueGroupTrace) observe(q string, args []any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q != "" {
		group := issueGroupSQL(q, args)
		if group == "prior" && s.counts["issueLock"]+s.counts["sequence"] == 0 {
			group = "discovery"
		}
		s.counts[group]++
		s.counts["total"]++
	}
}

func issueGroupFixture(t *testing.T, action string, n, size int) referenceFixture {
	t.Helper()
	return seedIssueGroup(t, action, n, size, "", nil)
}

func seedIssueGroup(t *testing.T, action string, n, size int, childDescription string, beforeServe func(*store.SQLiteStore)) referenceFixture {
	t.Helper()
	var open domain.WorkflowState
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	return seedReferenceRows(t, size, 2500, 800, referenceSeedOptions{config: &cfg, beforeServe: beforeServe,
		seedWorkspace: func(d *domain.Bootstrap, viewer domain.User, _ []string) {
			team := d.Teams[0].ID
			open = *firstStateOfType(d, team, "unstarted")
			switch action {
			case "family":
				settings := teamSettings(d, team)
				settings.AutoCloseSubIssues = true
				if d.TeamSettings == nil {
					d.TeamSettings = map[string]domain.TeamSettings{}
				}
				d.TeamSettings[team] = settings
			case "template":
				template := domain.IssueTemplate{ID: "checklist", Title: "Checklist", Name: "Checklist", TeamID: team, Creator: viewer, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
				for i := 1; i < n; i++ {
					template.SubIssues = append(template.SubIssues, domain.TemplateSubIssue{ID: fmt.Sprintf("step-%d", i), Title: "Step", TeamID: team, Description: childDescription})
				}
				d.IssueTemplates = append(d.IssueTemplates, template)
			}
		},
		editIssue: func(i int, issue *domain.Issue, _ []domain.User) {
			issue.State = open
			if action == "family" && i < n {
				root := i - i%n
				if i == root {
					for child := 1; child < n; child++ {
						issue.SubIssueIDs = append(issue.SubIssueIDs, referenceIssue(root+child))
					}
				} else {
					parent := referenceIssue(root)
					issue.ParentID = &parent
					issue.Description = childDescription
				}
			}
		},
	})
}

func issueGroupRequest(t *testing.T, f referenceFixture, action string, n, start int) (*http.Request, []string) {
	t.Helper()
	team := f.data.Teams[0].ID
	if action == "template" {
		return f.request(t, http.MethodPost, "/api/issues", domain.IssueCreateInput{TeamID: team, TemplateID: "checklist"}), nil
	}
	done := firstStateOfType(&f.data, team, "completed")
	input := domain.BatchIssueUpdateInput{Update: domain.IssueUpdateInput{StateID: &done.ID}, ExpectedVersions: domain.IssueVersions{}}
	for i := range n {
		id := referenceIssue(start + i)
		input.IssueIDs = append(input.IssueIDs, id)
		input.ExpectedVersions[id] = 1
	}
	if action == "family" {
		v := int64(1)
		input.Update.ExpectedVersion = &v
		return f.request(t, http.MethodPatch, "/api/issues/"+input.IssueIDs[0], input.Update), input.IssueIDs
	}
	return f.request(t, http.MethodPost, "/api/issues/batch", input), input.IssueIDs
}

func checkIssueGroup(t *testing.T, f referenceFixture, action string, n int, ids []string, w *httptest.ResponseRecorder) map[string]domain.Issue {
	t.Helper()
	if w.Code < 200 || w.Code >= 300 {
		t.Fatalf("%s HTTP %d", action, w.Code)
	}
	var root domain.Issue
	if action == "bulk" {
		var rows []domain.Issue
		if json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != n {
			t.Fatalf("updated %d issues, want %d", len(rows), n)
		}
		for i, row := range rows {
			if row.ID != ids[i] || row.Version != 2 || row.State.Type != "completed" {
				t.Fatalf("unexpected bulk row %d: %s v%d", i, row.ID, row.Version)
			}
		}
	} else {
		if err := json.Unmarshal(w.Body.Bytes(), &root); err != nil {
			t.Fatal(err)
		}
		if action == "template" {
			ids = append([]string{root.ID}, root.SubIssueIDs...)
			if root.TemplateID != "checklist" || len(ids) != n {
				t.Fatalf("created %d rows from %q", len(ids), root.TemplateID)
			}
		} else if root.ID != ids[0] || root.Version != 2 {
			t.Fatalf("closed %s v%d", root.ID, root.Version)
		}
	}
	args := []any{f.data.Workspace.URLKey}
	for _, id := range ids {
		args = append(args, id)
	}
	result, err := f.db.Query("SELECT data FROM issue_records WHERE workspace_key=? AND id IN (?"+strings.Repeat(",?", len(ids)-1)+")", args...)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	stored := map[string]domain.Issue{}
	for result.Next() {
		var raw []byte
		var row domain.Issue
		if err := result.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		stored[row.ID] = row
	}
	if result.Err() != nil || len(stored) != n {
		t.Fatalf("stored %d of %d: %v", len(stored), n, result.Err())
	}
	for i, id := range ids {
		row := stored[id]
		if action == "template" {
			if row.Version != 1 || row.Number != root.Number+i || id != fmt.Sprintf("issue_%d", row.Number) {
				t.Fatalf("created %s number=%d v%d", id, row.Number, row.Version)
			}
		} else if row.Version != 2 || row.State.Type != "completed" {
			t.Fatalf("%s v%d state=%s", id, row.Version, row.State.Type)
		}
		if action != "bulk" && i > 0 && (row.ParentID == nil || *row.ParentID != ids[0]) {
			t.Fatalf("wrong parent for %s", id)
		}
	}
	return stored
}
