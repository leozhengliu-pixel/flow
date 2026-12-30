package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestBulkSubscriberReadCost(t *testing.T) { measureIssueGroup(t, "subscribers") }
func TestTemplateCreateCost(t *testing.T)     { measureIssueGroup(t, "template") }
func TestFamilyCloseCost(t *testing.T)        { measureIssueGroup(t, "family") }

func issueGroupSQL(q string, args []any) string {
	read := strings.HasPrefix(q, "SELECT ")
	switch {
	case strings.HasPrefix(q, "SELECT 'member' AS kind,m.user_id AS a,m.role AS b,"):
		return "subscriberMemberships"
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
	mu                sync.Mutex
	previous          string
	last              time.Duration
	total             func(telemetry.Stage) time.Duration
	times             map[string]time.Duration
	counts            map[string]int
	locked, committed time.Time
}

// The first statement after the ordered scan gives a lower bound on the
// interval held through commit. Creation serializes on the number sequence.
func (s *issueGroupTrace) observe(q string, args []any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total != nil {
		now := s.total(telemetry.SQL)
		s.times["sql."+s.previous] += now - s.last
		s.last = now
		if (s.previous == "issueLock" || s.previous == "sequence") && s.committed.IsZero() {
			s.locked = time.Now()
		}
	}
	if q != "" {
		s.previous = issueGroupSQL(q, args)
		if s.locked.IsZero() && s.counts["sequence"] == 0 && strings.Contains(q, "THEN id ELSE NULL END,collection_order,") && strings.Contains(q, " FROM issue_records ") {
			s.previous = "issueLock"
		}
		if s.previous == "prior" && s.counts["issueLock"]+s.counts["sequence"] == 0 {
			s.previous = "discovery"
		}
		s.counts[s.previous]++
		s.counts["total"]++
	}
}

func (s *issueGroupTrace) commit(tx *sql.Tx) error {
	err := tx.Commit()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && !s.locked.IsZero() && s.committed.IsZero() {
		s.committed = time.Now()
	}
	return err
}

func (s *issueGroupTrace) diagnostic(t *testing.T, rec *telemetry.Recorder, f referenceFixture, r *http.Request, w *httptest.ResponseRecorder) map[string]time.Duration {
	t.Helper()
	ctx := rec.BeginRequest(t.Context(), r.URL.Path, r.Method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	total := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	times := map[string]time.Duration{}
	s.mu.Lock()
	s.previous, s.last, s.total, s.times, s.counts = "other", 0, total, times, map[string]int{}
	s.locked, s.committed = time.Time{}, time.Time{}
	s.mu.Unlock()
	r = r.WithContext(store.WithSQLStatementArgsObserverForTesting(ctx, s.observe))
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	times["tracedRequest"] = time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	s.observe("", nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked.IsZero() || s.committed.Before(s.locked) {
		t.Fatalf("missing lock interval HTTP %d counts=%v", w.Code, s.counts)
	}
	times["scanToCommit"] = s.committed.Sub(s.locked)
	times["begin"], times["commit"] = total(telemetry.SQLBegin), total(telemetry.CommitSQL)
	times["writerWait"], times["workWait"], times["slotWait"] = total(telemetry.WriteLockWait), total(telemetry.WriteWorkWait), total(telemetry.ColdSlotWait)
	times["server"] = times["tracedRequest"] - s.last - times["begin"] - times["commit"] - times["writerWait"] - times["workWait"] - times["slotWait"]
	return times
}

const issueGroupRounds = 10

func issueGroupFixture(t *testing.T, action string, n, size int) referenceFixture {
	t.Helper()
	return seedIssueGroup(t, action, n, size, "", nil)
}

func seedIssueGroup(t *testing.T, action string, n, size int, childDescription string, beforeServe func(*store.SQLiteStore)) referenceFixture {
	t.Helper()
	var open domain.WorkflowState
	var subscribers []string
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	return seedReferenceRows(t, size, 2500, 800, referenceSeedOptions{config: &cfg, beforeServe: beforeServe,
		seedWorkspace: func(d *domain.Bootstrap, viewer domain.User, ids []string) {
			team := d.Teams[0].ID
			open = *firstStateOfType(d, team, "unstarted")
			switch action {
			case "subscribers":
				subscribers = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == viewer.ID })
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
			if action == "subscribers" && i < (2*issueGroupRounds+1)*n {
				issue.SubscriberIDs = []string{subscribers[i%n]}
			}
			if action == "family" && i < min(size/n, 2*issueGroupRounds+1)*n {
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
	if action == "subscribers" {
		priority := 2
		input.Update = domain.IssueUpdateInput{Priority: &priority}
	}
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
	changed := func(row domain.Issue) bool {
		if action == "subscribers" {
			return row.Priority == 2 && len(row.SubscriberIDs) == 1
		}
		return row.State.Type == "completed"
	}
	if action == "bulk" || action == "subscribers" {
		var rows []domain.Issue
		if json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != n {
			t.Fatalf("updated %d issues, want %d", len(rows), n)
		}
		for i, row := range rows {
			if row.ID != ids[i] || row.Version != 2 || !changed(row) {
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
		} else if row.Version != 2 || !changed(row) {
			t.Fatalf("%s v%d state=%s", id, row.Version, row.State.Type)
		}
		if action != "bulk" && action != "subscribers" && i > 0 && (row.ParentID == nil || *row.ParentID != ids[0]) {
			t.Fatalf("wrong parent for %s", id)
		}
	}
	return stored
}

func measureIssueGroup(t *testing.T, action string) {
	useProductionAggregateLookups(t)
	sizes := []int{10, 100}
	if action == "subscribers" {
		sizes = []int{1, 10, 100}
	}
	for _, n := range sizes {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := issueGroupFixture(t, action, n, 20000)
			const rounds = issueGroupRounds
			var samples [rounds]map[string]time.Duration
			for i := range rounds {
				r, ids := issueGroupRequest(t, f, action, n, i*n)
				w := httptest.NewRecorder()
				before := store.WriteLockHoldsSnapshot()
				start := time.Now()
				f.host.Config.Handler.ServeHTTP(w, r)
				wall := time.Since(start)
				var held time.Duration
				for name, stat := range store.WriteLockHoldsSnapshot() {
					held += time.Duration(stat[1] - before[name][1])
				}
				checkIssueGroup(t, f, action, n, ids, w)
				samples[i] = map[string]time.Duration{"request": wall, "writeMu": held}
			}
			// Count a separate request before installing any commit hook.
			r, ids := issueGroupRequest(t, f, action, n, rounds*n)
			w := httptest.NewRecorder()
			trace := &issueGroupTrace{counts: map[string]int{}}
			var tx atomic.Int64
			ctx := store.WithSQLTransactionCountForTesting(t.Context(), &tx)
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementArgsObserverForTesting(ctx, trace.observe)))
			checkIssueGroup(t, f, action, n, ids, w)
			if action == "subscribers" && trace.counts["subscriberMemberships"] == 0 {
				t.Fatal("missing subscriber membership reads")
			}
			t.Logf("%s %s %s issues=20000 projects=2500 members=800 changed=%d HTTP=%d bytes=%d tx=%d statements=%v", f.db.driver, r.Method, r.URL.Path, n, w.Code, w.Body.Len(), tx.Load(), trace.counts)

			rec, err := telemetry.New(telemetry.Options{Enabled: true, Interval: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			rec.Start()
			defer rec.Close(context.Background())
			timing := &issueGroupTrace{}
			f.repository.SetWriteCommitForTesting(t, false, nil, timing.commit, false)
			keys := map[string]bool{}
			for i := range rounds {
				r, ids := issueGroupRequest(t, f, action, n, (rounds+1+i)*n)
				w := httptest.NewRecorder()
				for k, v := range timing.diagnostic(t, rec, f, r, w) {
					samples[i][k] = v
				}
				checkIssueGroup(t, f, action, n, ids, w)
				t.Logf("%s %s rows=%d round=%d stages=%v", f.db.driver, action, n, i, timing.times)
				for k := range samples[i] {
					keys[k] = true
				}
			}
			for k := range keys {
				var values []time.Duration
				for _, sample := range samples {
					values = append(values, sample[k])
				}
				slices.Sort(values)
				t.Logf("%s %s rows=%d rounds=%d %s p50=%s p95=%s", f.db.driver, action, n, rounds, k, (values[4]+values[5])/2, values[9])
			}
		})
	}
}
