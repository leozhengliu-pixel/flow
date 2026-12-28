package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestLabelDeletionDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	for _, scenario := range []string{"label", "group", "edit", "wide", "rollback", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			var want string
			for _, point := range []bool{true, false} {
				t.Run(fmt.Sprintf("point-%t", point), func(t *testing.T) {
					got := labelDeletionOutcome(t, scenario, point)
					if point {
						want = got
					} else if want != got {
						t.Error(policyFirstDifference(want, got))
					}
				})
			}
		})
	}
}

func labelDeletionOutcome(t *testing.T, scenario string, point bool) string {
	start := time.Now().UTC()
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	ctx, ws, team := t.Context(), f.data.Workspace, f.data.Teams[0]
	db := &scaleDatabase{config: cfg, repo: repo, key: ws.URLKey, workspaceID: ws.ID}
	reader := db.sqlDB(t)
	t.Cleanup(func() { _ = reader.Close() })
	sql := scaleTriageWriterFixture{reader: db}
	rows := func(q string) [][]any { return sql.rows(t, q, db.key) }
	const remove, keep, group = "cmp-remove", "cmp-keep", "cmp-group"
	const project = "cmp-project-000"
	path, status := "/api/labels/"+remove, 204
	switch scenario {
	case "group":
		path = "/api/label-groups/" + group
	case "missing":
		path, status = "/api/labels/cmp-absent", 404
	case "rollback":
		status = 500
	}
	at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	target := domain.IssueLabel{ID: remove, Name: remove, Scope: "Workspace", ResourceType: "issue", GroupID: group}
	sibling := domain.IssueLabel{ID: "cmp-sibling", Name: "Sibling", Scope: "Workspace", ResourceType: "issue", GroupID: group}
	refs := []string{remove, keep, sibling.ID}
	personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.labels", "", nil, func(d *domain.Bootstrap) error {
		d.LabelGroups = append(d.LabelGroups, domain.LabelGroup{ID: group, Name: group, Scope: "Workspace", ResourceType: "issue", MultiSelect: true})
		d.Labels = append(d.Labels, target, sibling, domain.IssueLabel{ID: keep, Name: keep, Scope: "Workspace", ResourceType: "issue"})
		for i := range 103 {
			id := fmt.Sprintf("cmp-project-%03d", i)
			d.Projects = append(d.Projects, domain.Project{ID: id, Name: id, SlugID: id, TeamIDs: []string{team.ID}, LabelIDs: slices.Clone(refs), CreatedAt: at, UpdatedAt: at})
		}
		d.Projects = append(d.Projects, domain.Project{ID: "cmp-control", Name: remove, LabelIDs: []string{keep}})
		d.Initiatives = append(d.Initiatives, domain.Initiative{ID: "cmp-initiative", Name: "Initiative", LabelIDs: slices.Clone(refs)})
		d.IssueTemplates = append(d.IssueTemplates, domain.IssueTemplate{ID: "cmp-template", Name: "Template", TeamID: team.ID, LabelIDs: slices.Clone(refs)})
		template := domain.ProjectTemplate{ID: "cmp-wide", Name: "Template", LabelIDs: []string{keep}}
		if scenario == "wide" || scenario == "rollback" {
			// Include the optional description field when sizing the retained template.
			template.Description = "x"
			raw, err := json.Marshal(template)
			if err != nil {
				return err
			}
			wantBytes := store.MetadataRecordPageMaxBytes
			if scenario == "rollback" {
				wantBytes += 100
			}
			padding := 1 + wantBytes - len(raw) - len(template.ID)
			template.Description = strings.Repeat("x", padding)
			raw, err = json.Marshal(template)
			if err != nil {
				return err
			}
			if got := len(raw) + len(template.ID); got != wantBytes {
				return fmt.Errorf("retained template and key occupy %d bytes, want %d", got, wantBytes)
			}
		}
		template.LabelIDs = []string{remove, keep}
		d.ProjectTemplates = append(d.ProjectTemplates, domain.ProjectTemplate{ID: "cmp-small", Name: "Small", LabelIDs: slices.Clone(refs)}, template)
		d.TriageRoutingRules = append(d.TriageRoutingRules, domain.TriageRoutingRule{ID: "cmp-triage", TeamID: team.ID, LabelIDs: slices.Clone(refs)})
		d.SavedViews = append(d.SavedViews, domain.SavedView{ID: "cmp-view", Name: "View", Scope: "workspace", Resource: "issues", Filters: json.RawMessage(`{"labelIds":["cmp-remove","cmp-keep"]}`)})
		d.Favorites = append(d.Favorites, domain.Favorite{ID: "cmp-favorite", UserID: d.Viewer.ID, ResourceType: "label", ResourceID: remove})
		d.Subscriptions = append(d.Subscriptions, domain.Subscription{ID: "cmp-subscription", UserID: d.Viewer.ID, ResourceType: "label", ResourceID: remove})
		d.WorkflowDefinitions = append(d.WorkflowDefinitions, labelWorkflow("cmp-workflow", "", remove, map[string]string{"labelId": remove}))
		d.Loops = append(d.Loops, domain.Loop{ID: "cmp-loop", TriggerType: "issue", TriggerConfig: map[string]any{"event": "labels", "value": remove}})
		return nil
	}))
	issue := domain.Issue{ID: "cmp-issue", Number: 1, Identifier: team.Key + "-1", Title: "Issue", Creator: f.data.Viewer, Team: team, State: statesForTeam(&f.data, team.ID)[0], Version: 1, Labels: []domain.IssueLabel{target}, CreatedAt: at, UpdatedAt: at}
	personalCheck(t, repo.ImportIssues(store.WithColdTool(ctx), db.key, []domain.Issue{issue}))
	if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	personalCheck(t, repo.RefreshInstalledMetadataSource(ctx, db.key))
	state := func() [][][]any {
		return [][][]any{
			rows("SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND record_key LIKE 'cmp-%' ORDER BY field,record_key"),
			rows("SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? AND record_key LIKE 'cmp-%' ORDER BY field,record_key"),
			rows("SELECT label_id FROM issue_label_tombstones WHERE workspace_key=? ORDER BY label_id"),
			rows("SELECT issue_id,label_id FROM issue_label_records WHERE workspace_key=? ORDER BY issue_id,label_id"),
			rows("SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' ORDER BY resource_id"),
			rows("SELECT scope_type,state_type,priority,archived,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,state_type,priority,archived,total"),
			rows("SELECT id,version FROM issue_records WHERE workspace_key=? ORDER BY id"),
		}
	}
	var live []domain.RealtimeEvent
	var hooks []domain.DomainEvent
	repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type != "project.updated" {
			live = append(live, e)
		}
	})
	repo.SetWebhookSink(func(_ string, e domain.DomainEvent) {
		if e.Type != "project.updated" {
			hooks = append(hooks, e)
		}
	})
	defer repo.SetRealtimeSink(nil)
	defer repo.SetWebhookSink(nil)
	if point {
		ctx = store.WithLabelPointReadsForTesting(ctx)
	}
	before := state()
	kinds := map[any]bool{}
	for _, row := range before[0] {
		kinds[row[0]] = true
		if row[1] == "cmp-wide" && (scenario == "wide" || scenario == "rollback") && len(row[3].(string)) <= store.MetadataRecordPageMaxBytes {
			t.Fatal("expected an oversized input")
		}
	}
	for _, kind := range []string{"labels", "labelGroups", "projects", "initiatives", "issueTemplates", "projectTemplates", "triageRoutingRules", "savedViews", "favorites", "subscriptions", "workflowDefinitions", "loops"} {
		if !kinds[kind] {
			t.Fatalf("missing %s rows", kind)
		}
	}
	head := journalHead(t, repo, ws.ID)
	handler := labelRoutesHandler(f.service)
	edited := false
	if scenario == "edit" {
		// Commit a second authenticated request while the delete is in
		// flight. SQLite must allow the edit before taking its writer turn.
		edit := func() {
			edited = true
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, draftRequest(t.Context(), f, f.admin, "PATCH", "/api/projects/"+project, `{"summary":"Concurrent edit"}`))
			if w.Code != 200 {
				t.Fatalf("project edit HTTP %d %s", w.Code, w.Body)
			}
			head = journalHead(t, repo, ws.ID)
		}
		if cfg.Driver == "sqlite" {
			mux := http.NewServeMux()
			mux.HandleFunc("DELETE /api/labels/{id}", func(w http.ResponseWriter, r *http.Request) { edit(); f.service.deleteWorkspaceLabel(w, r) })
			handler = f.service.withColdMetadataRouteMux(mux, f.service.authenticate(mux))
		} else {
			ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if !edited && strings.HasPrefix(q, "SELECT octet_length(data) FROM workspace_metadata_records") && slices.Contains(args, any(project)) {
					edit()
				}
			})
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, draftRequest(ctx, f, f.admin, "DELETE", path, ""))
	if w.Code != status || edited != (scenario == "edit") {
		t.Fatalf("HTTP %d %s edit=%t", w.Code, w.Body, edited)
	}
	jobs := rows("SELECT id,data FROM post_commit_jobs WHERE workspace_key=? AND kind='cascade_issue_labels'")
	var job store.PostCommitJob
	if status == 204 {
		if len(jobs) != 1 || len(live) != 1 || len(hooks) != 1 || live[0].ID != hooks[0].ID {
			t.Fatalf("jobs=%d live=%d hooks=%d", len(jobs), len(live), len(hooks))
		}
		// Claim only this fixture's job, leaving other workspaces untouched.
		personalCheck(t, json.Unmarshal([]byte(jobs[0][1].(string)), &job))
		job.ID, job.Workspace, job.Kind, job.Token = jobs[0][0].(string), db.key, store.PostCommitCascadeIssueLabels, "fixture-claim"
		metadataReloadSourceExec(t, db, "UPDATE post_commit_jobs SET claim_token=? WHERE workspace_key=? AND id=? AND claim_token=''", job.Token, db.key, job.ID)
		personalCheck(t, repo.RunIssueLabelCascadeBatch(t.Context(), job))
		job.EnqueuedAtMS = 0
	}
	after := state()
	page, err := repo.ReadCommittedChanges(t.Context(), ws.ID, head, 100, 0)
	personalCheck(t, err)
	if page.HasMore || page.ResyncRequired {
		t.Fatal("incomplete journal")
	}
	events := sql.rows(t, "SELECT id,event_type,aggregate_id,payload FROM domain_events WHERE workspace_id=? AND event_type IN ('label.deleted','label_group.deleted','issue.batch_updated') ORDER BY seq", ws.ID)
	if status != 204 {
		if len(jobs)+len(events)+len(hooks)+len(live)+len(page.Transactions) != 0 || !reflect.DeepEqual(before, after) {
			t.Fatal("failed deletion changed persisted or published state")
		}
	} else {
		if len(events) != 2 || len(live) != 2 || len(page.Transactions) != 2 || len(after[3]) != 0 || len(after[4]) != 1 || len(after[6]) != 1 || scaleTeamMoveInt(t, after[6][0][1]) != 2 {
			t.Fatalf("incomplete cascade events=%d live=%d transactions=%d", len(events), len(live), len(page.Transactions))
		}
		for i, e := range events {
			seq, err := repo.RecordJournalEventSeq(t.Context(), live[i].ID)
			personalCheck(t, err)
			if e[0] != live[i].ID || page.Transactions[i].Seq != seq {
				t.Fatal("journal event differs from publication")
			}
			page.Transactions[i].TxID = ""
		}
		var history struct {
			Version int
			Fields  map[string]int
		}
		personalCheck(t, json.Unmarshal([]byte(after[4][0][1].(string)), &history))
		if history.Version != 2 || history.Fields["labelIds"] != 2 {
			t.Fatal("issue history missing label change")
		}
		projects := 0
		for _, row := range after[0] {
			key, raw := row[1].(string), row[3].(string)
			if key != "cmp-control" && strings.Contains(raw, remove) {
				t.Fatalf("%s still references deleted label", key)
			}
			if strings.HasPrefix(key, "cmp-project-") {
				projects++
				var p domain.Project
				personalCheck(t, json.Unmarshal([]byte(raw), &p))
				want := refs[1:]
				if scenario == "group" {
					want = want[:1]
				}
				if !slices.Equal(p.LabelIDs, want) || key == project && edited && p.Summary != "Concurrent edit" {
					t.Fatalf("unexpected project %s", key)
				}
			}
		}
		if projects != 103 {
			t.Fatalf("got %d referencing projects", projects)
		}
	}
	return scaleTriageNormalize(t, []any{w.Code, w.Body.String(), after, page.Transactions, events, hooks, live, job}, start)
}
