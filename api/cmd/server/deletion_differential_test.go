package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type deletionResult struct {
	Issues     map[string]domain.Issue
	Progress   []string
	Answers    []string
	Tables     map[string][]string
	History    map[string]string
	Activities map[string]domain.ActivityMetadata
	Event      string
	Links      []domain.TrashProjectIssue
}

// The same route uses the single writer for a page of large bodies. Pad
// only descriptionState, which is absent from list and search projections.
func compareDeletionPages(t *testing.T, workflow bool, page int, check func(*testing.T, deletionFixture, []domain.Issue, *deletionResult)) {
	t.Helper()
	useProductionAggregateLookups(t)
	var single deletionResult
	for _, large := range []bool{true, false} {
		t.Run(map[bool]string{true: "single", false: "batch"}[large], func(t *testing.T) {
			n := page + 5
			padding := "body"
			if large {
				padding = strings.Repeat("x", 840<<10)
			}
			session := idgen.New("task_")
			var input []domain.Issue
			f := deletionSeed(t, workflow, n, false, func(issues []domain.Issue) []domain.Issue {
				for i := range issues {
					if i%page < 5 {
						issues[i].DescriptionState = padding
					}
				}
				issues[1].AgentSessionID = session
				input = issues
				neighbor := issues[6]
				neighbor.ID, neighbor.Title, neighbor.Number, neighbor.Identifier = "neighbor", "Neighbor", 9001, "SEP-9001"
				neighbor.Project = &domain.ProjectSummary{ID: "proj-0001", Name: "proj-0001"}
				neighbor.ProjectMilestoneID = nil
				neighbor.State.ID = "kept"
				other := neighbor
				other.ID, other.Number, other.Identifier = "other", 9002, "SEP-9002"
				other.State = issues[0].State
				other.Team = domain.Team{ID: "separate", Key: "SEP"}
				return append(issues, neighbor, other)
			})
			db := f.db
			metadataReloadSourceExec(t, db, `INSERT INTO application_agent_tasks(id,workspace_key,issue_id,app_user_id,status,version,data,created_at) VALUES(?,?,?,'app','active',1,?,?)`, session, db.key, input[1].ID, []byte(`{}`), input[1].CreatedAt.Format(time.RFC3339Nano))
			result := deletionResult{Issues: map[string]domain.Issue{}, History: map[string]string{}, Activities: map[string]domain.ActivityMetadata{}}
			last := input[page].ID
			logs := captureServerLogs(t)
			run := func(target deletionFixture, want int) int {
				var writes, pages, faultPage atomic.Int64
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					group, _ := deletionStatement(q, args)
					switch group {
					case "page":
						pages.Add(1)
					case "issue-write":
						writes.Add(1)
					case "history-read":
						if slices.Contains(args[2:], any(last)) {
							faultPage.Store(pages.Load())
						}
					}
				})
				w := httptest.NewRecorder()
				request := target.request(ctx)
				if want == 401 {
					request.Header.Del("Cookie")
				}
				f.host.Config.Handler.ServeHTTP(w, request)
				if w.Code != want || want == 204 && w.Body.Len() != 0 {
					t.Fatalf("delete HTTP %d, want %d", w.Code, want)
				}
				if want == 500 {
					id := w.Header().Get("X-Request-ID")
					decoded := slices.ContainsFunc(strings.Split(logs.String(), "\n"), func(line string) bool {
						return strings.Contains(line, "request_id="+id) &&
							strings.Contains(line, "cannot unmarshal array into Go value of type store.issueFieldHistory")
					})
					if !decoded || faultPage.Load() != 2 || pages.Load() != 2 {
						t.Fatalf("expected history decode failure for %s on page two: decoded=%t readPage=%d pages=%d", last, decoded, faultPage.Load(), pages.Load())
					}
				}
				body := w.Body.String()
				if w.Code >= 400 {
					id := w.Header().Get("X-Request-ID")
					if id == "" || decodeErrorBody(t, w)["requestId"] != id {
						t.Fatalf("HTTP %d request ID differs from its header", w.Code)
					}
					body = strings.Replace(body, `"requestId":"`+id+`"`, `"requestId":"-"`, 1)
				}
				result.Answers = append(result.Answers, fmt.Sprintf("%d %s", w.Code, body))
				return int(writes.Load())
			}
			checkTask := func(want string, v int) {
				rows := db.query(t, `SELECT status,version FROM application_agent_tasks WHERE workspace_key=?`, db.key)
				defer rows.Close()
				var status string
				var version int
				if !rows.Next() || rows.Scan(&status, &version) != nil || status != want || version != v || rows.Next() || rows.Err() != nil {
					t.Fatalf("expected one %s task at version %d", want, v)
				}
			}
			unchanged := func(target deletionFixture, status, writes int) {
				before := hotMutationRows(t, db)
				tables := workflowPointRows(t, db, time.Time{}, time.Time{})
				if got := run(target, status); got != writes {
					t.Fatalf("before rollback: %d upserts, want %d", got, writes)
				}
				checkTask("active", 1)
				if !reflect.DeepEqual(before, hotMutationRows(t, db)) || !reflect.DeepEqual(tables, workflowPointRows(t, db, time.Time{}, time.Time{})) {
					t.Fatal("refusal changed stored rows")
				}
			}
			unchanged(f, 401, 0)
			if workflow {
				invalid := f
				invalid.body = ""
				unchanged(invalid, 400, 0)
			}
			// A history decode error at the start of the second page must also
			// roll back the first page, its counters, activities and task change.
			var original string
			for _, row := range hotMutationRows(t, db)["content"] {
				if row[0].String == "issue_field_history" && row[1].String == last {
					original = row[3].String
				}
			}
			if original == "" {
				t.Fatal("missing second page checkpoint")
			}
			setHistory := func(payload string) {
				metadataReloadSourceExec(t, db, `UPDATE workspace_content_records SET data=? WHERE workspace_key=? AND kind='issue_field_history' AND resource_id=? AND id=?`, []byte(payload), db.key, last, last)
				// Raw fixture writes leave journal marks. Complete them before
				// project authorization checks coverage, keeping the payload intact.
				repairFixtureJournal(t, f.repository)
				if err := f.repository.RefreshInstalledMetadataSource(t.Context(), db.key); err != nil {
					t.Fatal(err)
				}
			}
			setHistory("[]")
			first := 1
			if large {
				first = page
			}
			unchanged(f, 500, first)
			setHistory(original)
			before := hotMutationRows(t, db)
			started := time.Now()
			if writes := run(f, 204); (large && writes != n) || (!large && writes != 2) {
				t.Fatalf("unexpected issue upserts: %d", writes)
			}
			finished := time.Now()
			checkTask("canceled", 2)
			after := hotMutationRows(t, db)
			for _, row := range after["issues"] {
				var issue domain.Issue
				if err := json.Unmarshal([]byte(row[1].String), &issue); err != nil {
					t.Fatal(err)
				}
				result.Issues[issue.ID] = issue
			}
			for _, key := range []string{"issues", "content"} {
				controls := func(rows [][]sql.NullString) [][]sql.NullString {
					col := 0
					if key == "content" {
						col = 1
					}
					var selected [][]sql.NullString
					for _, row := range rows {
						if row[col].String == "neighbor" || row[col].String == "other" {
							selected = append(selected, row)
						}
					}
					return selected
				}
				a, b := controls(before[key]), controls(after[key])
				if len(a) != 2 || !reflect.DeepEqual(a, b) {
					t.Fatalf("unrelated %s changed", key)
				}
			}
			if !reflect.DeepEqual(before["search"], after["search"]) {
				t.Fatal("search documents changed")
			}
			normalize := strings.NewReplacer(db.key, "workspace", f.data.Viewer.ID, "viewer", f.data.Teams[0].ID, "parent", session, "session")
			result.Tables = workflowPointRows(t, db, started, finished)
			for table, rows := range result.Tables {
				for i, row := range rows {
					if large && len(row) >= len(padding) {
						row = strings.ReplaceAll(row, padding, "body")
					}
					rows[i] = normalize.Replace(row)
				}
				slices.Sort(rows)
				result.Tables[table] = rows
			}
			for _, row := range after["content"] {
				id, raw := row[1].String, []byte(row[3].String)
				switch row[0].String {
				case "issue_field_history":
					var h struct {
						ID                   string
						Version, BaseVersion int64
						Fields               map[string]int64
						CreatedAt            time.Time
					}
					if json.Unmarshal(raw, &h) != nil || h.ID != id {
						t.Fatal("invalid history", id)
					}
					if strings.HasPrefix(id, "move-") {
						if !h.CreatedAt.Equal(result.Issues[id].UpdatedAt) || h.Fields["title"] != 3 ||
							workflow && (h.Version != 4 || h.BaseVersion != 2 || h.Fields["stateId"] != 4) ||
							!workflow && (h.Version != 3 || h.BaseVersion != 3 || h.Fields["projectId"] != 3) {
							t.Fatalf("checkpoint for %s: %+v", id, h)
						}
					}
					result.History[id] = scaleNormalize(raw)
				case "activity":
					var event domain.ActivityEvent
					if json.Unmarshal(raw, &event) != nil || event.Type != "issue.updated" || event.Actor.ID != f.data.Viewer.ID || result.Activities[id] != nil {
						t.Fatal("invalid activity", id)
					}
					result.Activities[id] = event.Metadata
				}
			}
			if len(result.History) != n+2 {
				t.Fatal("missing issue checkpoints")
			}
			eventID := ""
			for _, row := range after["events"] {
				if row[2].String == "workflow_state.deleted" || row[2].String == "project.deleted" {
					if result.Event != "" {
						t.Fatal("duplicate deletion event")
					}
					eventID = row[0].String
					result.Event = row[2].String + " " + row[3].String + " " + scaleNormalize([]byte(normalize.Replace(row[4].String)))
				}
			}
			if workflow {
				rows := db.query(t, `SELECT data FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress'`, db.key)
				defer rows.Close()
				for rows.Next() {
					var raw []byte
					var job store.PostCommitJob
					if rows.Scan(&raw) != nil || json.Unmarshal(raw, &job) != nil {
						t.Fatal("progress job")
					}
					if job.Subject == eventID {
						result.Progress = append(result.Progress, job.IDs...)
					}
				}
				if rows.Err() != nil {
					t.Fatal(rows.Err())
				}
				slices.Sort(result.Progress)
			}
			check(t, f, input, &result)
			// The normalized table comparison includes both stored projections.
			result.Issues = nil
			if large {
				single = result
				return
			}
			// Report response and persistence differences independently.
			if !slices.Equal(single.Answers, result.Answers) {
				t.Error(policyFirstDifference(single.Answers, result.Answers))
			}
			single.Answers, result.Answers = nil, nil
			if !reflect.DeepEqual(single, result) {
				t.Error(policyFirstDifference(single, result))
			}
		})
	}
}

func TestWorkflowDeletionPagesDifferential(t *testing.T) {
	compareDeletionPages(t, true, 100, func(t *testing.T, f deletionFixture, input []domain.Issue, r *deletionResult) {
		if len(r.Activities) != 0 || r.Event != fmt.Sprintf(`workflow_state.deleted moving {"affectedIssueCount":%d,"replacementStateId":"finished","stateId":"moving","teamId":"parent"}`, len(input)) {
			t.Fatal("unexpected activities or event", r.Event)
		}
		for _, old := range input {
			issue := r.Issues[old.ID]
			if issue.Version != old.Version+1 || issue.State.ID != "finished" || issue.State.Type != "completed" || issue.StatusChangedAt == nil || issue.CompletedAt == nil || !issue.UpdatedAt.Equal(*issue.StatusChangedAt) || !issue.UpdatedAt.Equal(*issue.CompletedAt) || issue.CanceledAt != nil || !issue.UpdatedAt.After(old.UpdatedAt) || issue.DescriptionState != old.DescriptionState {
				t.Fatal("status transition", old.ID)
			}
		}
		if !slices.Equal(r.Progress, []string{"proj-0000", "proj-0001"}) {
			t.Fatal("project progress", r.Progress)
		}
	})
}

func TestProjectDeletionPagesDifferential(t *testing.T) {
	compareDeletionPages(t, false, 32, func(t *testing.T, f deletionFixture, input []domain.Issue, r *deletionResult) {
		if r.Event != `project.deleted proj-0000 {"id":"proj-0000"}` {
			t.Fatal("project event", r.Event)
		}
		data, ok := f.repository.BootstrapForContext(workspaceFixtureContext(t.Context()), f.db.key)
		if !ok || len(data.Projects) != 1 || data.Projects[0].ID != "proj-0001" || len(data.Trash) != 1 || data.Trash[0].ResourceID != "proj-0000" || data.Trash[0].Links == nil {
			t.Fatal("project or trash entry")
		}
		r.Links = data.Trash[0].Links.ProjectIssues
		if len(r.Links) != len(input) {
			t.Fatal("restore links", len(r.Links))
		}
		for i, old := range input {
			issue := r.Issues[old.ID]
			if issue.Version != old.Version || issue.Project != nil || issue.ProjectMilestoneID != nil || issue.ArchivedAt == nil || issue.DescriptionState != old.DescriptionState {
				t.Fatal("project removal", old.ID)
			}
			want := domain.TrashProjectIssue{IssueID: old.ID, MilestoneID: optionalID(old.ProjectMilestoneID), Archived: old.ArchivedAt == nil}
			if r.Links[i] != want {
				t.Fatalf("link %d: %+v want %+v", i, r.Links[i], want)
			}
			var history struct{ Fields map[string]int64 }
			if json.Unmarshal([]byte(r.History[old.ID]), &history) != nil ||
				old.ProjectMilestoneID != nil && history.Fields["projectMilestoneId"] != 3 ||
				old.ArchivedAt == nil && history.Fields["archived"] != 3 ||
				old.ArchivedAt != nil && history.Fields["archived"] != 2 {
				t.Fatal("archive or milestone history", old.ID)
			}
			activity, found := r.Activities[old.ID]
			if old.ArchivedAt != nil {
				if found || !old.ArchivedAt.Equal(*issue.ArchivedAt) || !issue.UpdatedAt.Equal(old.UpdatedAt) {
					t.Fatal("previously archived", old.ID)
				}
			} else if !found || activity["archived"] != "true" || activity["project"] != "proj-0000" || !issue.UpdatedAt.Equal(*issue.ArchivedAt) || !issue.UpdatedAt.After(old.UpdatedAt) {
				t.Fatal("archive activity", old.ID)
			}
		}
	})
}
