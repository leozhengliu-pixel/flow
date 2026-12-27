package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const slaUnrelated = "sla-unrelated-"

type slaRuleRead struct {
	query string
	args  []any
}

// Replay after the request. The marked issues and comments never change.
func (r slaRuleRead) unrelatedRows(t *testing.T, db *sql.DB, driver string) int {
	t.Helper()
	query := strings.TrimSuffix(strings.TrimSuffix(r.query, " FOR UPDATE"), " FOR SHARE")
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(driver, query), r.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]sql.RawBytes, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(slaUnrelated)) {
				count++
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestSLARuleWritesSkipUnrelatedRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws := f.data.Workspace.URLKey
	const unrelated, matching = 300, 205
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.sla_scope", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		data.Settings["sla"] = map[string]any{"enabled": true}
		// Keep project progress independent of the priority selection.
		project := domain.ProjectSummary{ID: "sla-other", Name: "Other"}
		data.Projects = append(data.Projects, domain.Project{ID: project.ID, Name: project.Name, TeamIDs: []string{data.Teams[0].ID}, CreatedAt: now, UpdatedAt: now})
		for i := range unrelated + matching {
			id, priority, owner := fmt.Sprintf("%s%d", slaUnrelated, i), 3, &project
			if i >= unrelated {
				id, priority, owner = fmt.Sprintf("sla-match-%d", i), 1, nil
			}
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("SLA-%d", i+1), Title: id, Priority: priority, Project: owner,
				Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: data.Viewer, Version: 1, CreatedAt: now}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := slaRuleRead{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if got := read.unrelatedRows(t, db, config.Driver); got != unrelated {
			t.Fatalf("%s seeded %d rows", table, got)
		}
	}

	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	save := func(method, suffix, body string, status int, full bool) string {
		t.Helper()
		var mu sync.Mutex
		var reads []slaRuleRead
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
			q := strings.TrimSpace(query)
			if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
				(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
				mu.Lock()
				reads = append(reads, slaRuleRead{q, slices.Clone(args)})
				mu.Unlock()
			}
		})
		w := (outageRequest{method, "/api/sla-rules" + suffix, body, cookie}).serve(ctx, f.host.Config.Handler)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d", method, suffix, w.Code, status)
		}
		mu.Lock()
		observed := slices.Clone(reads)
		mu.Unlock()
		var issues, content, locked int
		var priorityLookup bool
		var lockedIDs []string
		for _, read := range observed {
			if strings.Contains(read.query, "archived IN (0,1) AND priority IN (") {
				priorityLookup = true
			}
			if strings.Contains(read.query, "MIN(created_at) FROM issue_records WHERE workspace_key=? AND project_id=?") {
				t.Error("rule save recomputed progress for an unrelated project")
			}
			if strings.Contains(read.query, " FROM issue_records ") && strings.Contains(read.query, " FOR UPDATE") {
				for _, arg := range read.args {
					if id, ok := arg.(string); ok && (strings.HasPrefix(id, "sla-match-") || strings.HasPrefix(id, slaUnrelated)) {
						lockedIDs = append(lockedIDs, id)
					}
				}
			}
			if strings.Contains(read.query, " FROM issue_records ") && strings.Contains(read.query, "id IN (") && len(read.args) > 201 {
				t.Errorf("issue lookup bound %d arguments, want at most a workspace and 200 IDs", len(read.args))
			}
			n := read.unrelatedRows(t, db, config.Driver)
			if strings.Contains(read.query, " workspace_content_records ") {
				content += n
			} else {
				issues += n
			}
			if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
				locked += n
			}
		}
		if full {
			if priorityLookup || issues < unrelated || content < unrelated || config.Driver != "sqlite" && locked < 2*unrelated {
				t.Errorf("%s %s: expected full issue and content reads for a rule without selectors, got issues=%d content=%d locked=%d", method, suffix, issues, content, locked)
			}
		} else {
			if !priorityLookup || issues+content+locked != 0 {
				t.Errorf("%s %s: priority lookup=%t unrelated issues=%d content=%d locked=%d, want indexed priority selection and zero unrelated rows", method, suffix, priorityLookup, issues, content, locked)
			}
			if config.Driver != "sqlite" && (len(lockedIDs) != matching || !slices.IsSorted(lockedIDs) || len(slices.Compact(lockedIDs)) != matching) {
				t.Errorf("%s %s: expected one sorted lock pass over %d issues, observed %d IDs", method, suffix, matching, len(lockedIDs))
			}
		}
		if suffix == "/reorder" {
			return ""
		}
		var rule domain.SLARule
		if json.Unmarshal(w.Body.Bytes(), &rule) != nil || rule.ID == "" {
			t.Fatal("missing saved rule")
		}
		return rule.ID
	}
	check := func(rule, status string, want int) {
		t.Helper()
		data, ok := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
		if !ok {
			t.Fatal("missing workspace")
		}
		got := 0
		for _, sla := range data.IssueSLAs {
			if sla.RuleID == rule && sla.Status == status && (strings.HasPrefix(sla.IssueID, "sla-match-") || strings.HasPrefix(sla.IssueID, slaUnrelated)) {
				got++
			}
		}
		if got != want {
			t.Fatalf("immediately after save: got %d %s clocks, want %d", got, status, want)
		}
	}
	urgent := save(http.MethodPost, "", `{"name":"Urgent","filters":{"priority":1}}`, 201, false)
	check(urgent, "active", matching)
	save(http.MethodPatch, "/"+urgent, fmt.Sprintf(`{"pauseStatuses":[%q]}`, f.data.States[0].ID), 200, false)
	check(urgent, "paused", matching)
	remove := save(http.MethodPost, "", `{"name":"Remove urgent","action":"remove","filters":{"priority":1}}`, 201, false)
	save(http.MethodPost, "/reorder", fmt.Sprintf(`{"ids":[%q,%q]}`, remove, urgent), 200, false)
	check(urgent, "removed", matching)
	save(http.MethodPatch, "/"+remove, `{"filters":{}}`, 200, true)
	save(http.MethodPatch, "/"+remove, `{"action":"add"}`, 200, true)
	check(remove, "active", matching+unrelated)
}

func TestSLARuleWriteRenamedLabel(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	label := domain.IssueLabel{ID: "sla-label", Name: "Escalated", ResourceType: "issue", CreatedAt: now}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.sla_scope", "", nil, func(data *domain.Bootstrap) error {
		data.Settings["sla"] = map[string]any{"enabled": true}
		data.Labels = append(data.Labels, label)
		data.SLARules = []domain.SLARule{{ID: "urgent", Name: "Urgent", Enabled: true, Filters: map[string]any{"priority": 1}, TargetMinutes: 60}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	label.Name = "Former name"
	issue := domain.Issue{ID: "sla-import", Identifier: "SLA-1", Number: 1, Title: "Imported", Priority: 3, Labels: []domain.IssueLabel{label},
		Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now}
	if err := repo.ImportIssues(t.Context(), ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	request := outageRequest{http.MethodPost, "/api/sla-rules", `{"name":"Review","filters":{"label":"Escalated"}}`, cookie}
	var indexed atomic.Bool
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "SELECT l.issue_id FROM issue_label_records") {
			indexed.Store(true)
		}
	})
	w := request.serve(ctx, f.host.Config.Handler)
	var rule domain.SLARule
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &rule) != nil || rule.ID == "" || !indexed.Load() {
		t.Fatalf("rule save returned %d, label index used=%t", w.Code, indexed.Load())
	}
	data, ok := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
	if !ok || !slices.Equal(activeSLARules(data, issue.ID), []string{rule.ID}) {
		t.Fatal("expected an active SLA for the current label name")
	}
}

// The extra rule never matches this fixture. Its noncanonical priority
// selects the full writer, giving both runs the same effective rules.
func TestSLARuleWriteDifferential(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws, public := f.data.Workspace.URLKey, f.data.Teams[0].ID
	sign := func(role string) func(*http.Request) {
		client, _ := resourceAccessScaleJoin(t, f, role, role+"-"+ws+"@example.test", role, public)
		return outageCookie(ws, sessionTokenOf(t, client, f.host.URL))
	}
	member, guest, admin := sign("member"), sign("guest"), sign("admin")
	key := signedByKey(scaleKey(t, f, []string{"read", "write"}, []string{public}))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Request-ID", "sla-rule-comparison")
		f.host.Config.Handler.ServeHTTP(w, r)
	})
	now := time.Now().UTC()
	const prior = "sla_rule_prior"
	audit := func() map[[2]string]int {
		counts, err := repo.AuditEntryTypeCounts(t.Context(), f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		return counts
	}
	run := func(full bool) []string {
		t.Helper()
		priority, lookup := "4", "loadScopedIssues"
		if full {
			priority, lookup = "04", "readIssueRecordsWithBase"
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.sla_compare", "", nil, func(data *domain.Bootstrap) error {
			private := domain.Team{ID: "sla-private", Key: "SLP", Name: "Private", Private: true}
			if full {
				data.Teams = append(data.Teams, private)
				data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private"}
				data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "sla-hook", Enabled: true, URL: "https://example.invalid"})
			}
			data.Settings["sla"] = map[string]any{"enabled": true}
			data.SLARules = []domain.SLARule{
				{ID: "unused", Name: "Unused", Enabled: true, Filters: map[string]any{"priority": priority}, TargetMinutes: 60},
				{ID: prior, Name: "Prior", Enabled: true, Filters: map[string]any{"priority": 1}, TargetMinutes: 60},
			}
			data.Issues = []domain.Issue{
				{ID: "sla-public", Identifier: "SLP-1", Title: "SlaSearchable", Team: data.Teams[0], Priority: 1, State: data.States[0], Creator: data.Viewer, SubscriberIDs: []string{data.Viewer.ID}, Version: 1, CreatedAt: now, UpdatedAt: now},
				{ID: "sla-hidden", Identifier: "SLP-2", Title: "Hidden", Team: private, Priority: 1, State: data.States[0], Creator: data.Viewer, ArchivedAt: &now, Version: 1, CreatedAt: now, UpdatedAt: now},
			}
			data.IssueSLAs = []domain.IssueSLA{{ID: "clock", IssueID: "sla-public", RuleID: prior, Status: "active", StartedAt: now.Add(-90 * time.Minute), DueAt: now.Add(-30 * time.Minute)}}
			data.SLAEvents = []domain.SLAEvent{}
			data.Activities = map[string][]domain.ActivityEvent{}
			data.Notifications = []domain.Notification{}
			data.NotificationDeliveries = []domain.NotificationDelivery{}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		var results []string
		normalize := func(raw []byte) string {
			return strings.ReplaceAll(normalizeMutationJSON(raw, false), `"priority":"04"`, `"priority":"4"`)
		}
		var events []domain.DomainEvent
		var realtime []string
		repo.SetWebhookSink(func(workspace string, e domain.DomainEvent) {
			if workspace == ws && strings.HasPrefix(e.Type, "sla_rule.") {
				events = append(events, e)
				results = append(results, e.Type+" "+normalize(e.Payload)+" "+normalize(e.PreviousValues)+" "+normalize(e.Snapshot))
			}
		})
		defer repo.SetWebhookSink(nil)
		repo.SetRealtimeSink(func(workspace string, e domain.RealtimeEvent) {
			if workspace == ws && strings.HasPrefix(e.Type, "sla_rule.") {
				realtime = append(realtime, e.ID)
				results = append(results, e.Type+" "+e.ActorID+" "+mutationNanoID.ReplaceAllString(e.AggregateID, "<n>")+" "+normalize(e.Payload))
			}
		})
		defer repo.SetRealtimeSink(nil)
		before := audit()
		create := outageRequest{http.MethodPost, "/api/sla-rules", `{"name":"Next","filters":{"priority":1},"targetMinutes":120}`, admin}
		for _, headers := range []func(*http.Request){member, guest, key} {
			q := create
			q.headers = headers
			w := q.serve(t.Context(), handler)
			if w.Code != 401 && w.Code != 403 {
				t.Fatalf("unexpected rule access status %d", w.Code)
			}
			results = append(results, fmt.Sprint(w.Code)+" "+normalize(w.Body.Bytes()))
		}
		outage, failed := projectOutage(t, f, f.admin, 1, create.method, create.path, create.body, nil)
		if !failed {
			t.Fatal("did not reach SQL admission")
		}
		assertRetryableOutage(t, outage)
		// An expired request in the writer is distinct from an unavailable
		// database at admission. Compare its status and retry policy too.
		expired := create.serve(interruptStoreLookup(t, t.Context(), lookup), handler)
		if expired.Code < 500 || expired.Body.Len() == 0 {
			t.Fatalf("writer deadline returned %d", expired.Code)
		}
		results = append(results, fmt.Sprintf("deadline %d %s", expired.Code, expired.Header().Get("Retry-After")))
		func() {
			ctx, scope := store.WithColdScope(t.Context(), "POST /api/sla-rules")
			defer scope.Close()
			read, err := repo.BeginColdMetadataRead(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			repo.SetColdQueueForTesting(0, time.Second)
			defer repo.SetColdQueueForTesting(64, 15*time.Second)
			assertRetryableOutage(t, create.serve(t.Context(), handler))
		}()

		save := func(q outageRequest, want int) []byte {
			t.Helper()
			w := q.serve(t.Context(), handler)
			if w.Code != want {
				t.Fatalf("%s %s returned %d, want %d", q.method, q.path, w.Code, want)
			}
			results = append(results, normalize(w.Body.Bytes()))
			return w.Body.Bytes()
		}
		var created domain.SLARule
		if json.Unmarshal(save(create, 201), &created) != nil || created.ID == "" {
			t.Fatal("missing rule")
		}
		patch := outageRequest{http.MethodPatch, "/api/sla-rules/" + created.ID, fmt.Sprintf(`{"pauseStatuses":[%q]}`, f.data.States[0].ID), admin}
		save(patch, 200)
		save(patch, 200)
		save(outageRequest{http.MethodPost, "/api/sla-rules/reorder", `{"ids":[]}`, admin}, 400)
		save(outageRequest{http.MethodPost, "/api/sla-rules/reorder", fmt.Sprintf(`{"ids":["unused",%q,%q]}`, created.ID, prior), admin}, 200)
		if len(events) != 3 || len(realtime) != 3 {
			t.Fatalf("published %d rule events and %d realtime events, want 3 each", len(events), len(realtime))
		}
		after := audit()
		for i, event := range events {
			if event.ID != realtime[i] {
				t.Error("realtime event differs from webhook")
			}
			k := [2]string{"sla_rule", strings.TrimPrefix(event.Type, "sla_rule.")}
			if after[k]-before[k] != 1 {
				t.Errorf("expected one audit for %s", event.Type)
			}
			rows, err := repo.Events(t.Context(), event.AggregateID)
			if err != nil || !slices.ContainsFunc(rows, func(row domain.DomainEvent) bool {
				return row.ID == event.ID && row.Type == event.Type && bytes.Equal(row.Payload, event.Payload) && bytes.Equal(row.PreviousValues, event.PreviousValues)
			}) {
				t.Fatalf("missing committed %s event: %v", event.Type, err)
			}
		}
		data, ok := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
		if !ok || len(data.Activities["sla-public"]) == 0 || !slices.Equal(activeSLARules(data, "sla-hidden"), []string{created.ID}) {
			t.Fatal("missing breach activity or replacement clock on the archived private issue")
		}
		raw, err := json.Marshal(map[string]any{"rules": data.SLARules, "clocks": data.IssueSLAs, "events": data.SLAEvents, "activities": data.Activities,
			"notifications": data.Notifications, "notificationDeliveries": data.NotificationDeliveries})
		if err != nil {
			t.Fatal(err)
		}
		results = append(results, normalize(raw))
		search := outageResponse[domain.SearchResponse](t, handler, outageRequest{http.MethodGet, "/api/search?q=SlaSearchable&types=issue", "", admin}, 200)
		if len(search.Results) != 1 || search.Results[0].ID != "sla-public" {
			t.Fatal("issue missing from search")
		}
		return results
	}
	full := run(true)
	compareMutationLists(t, "SLA rule", run(false), full)
}
