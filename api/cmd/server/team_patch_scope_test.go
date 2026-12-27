package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestTeamPatchSkipsUnrelatedRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, owner, team := f.data.Workspace.URLKey, f.data.Viewer, f.data.Teams[0]
	const marker, size = "team-patch-unrelated-", 300
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.team_patch", "", nil, func(data *domain.Bootstrap) error {
		other := domain.Team{ID: "other-team", Name: "Other", Key: "OTH"}
		data.Teams = append(data.Teams, other)
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		now := time.Now().UTC()
		for i := range size + 1 {
			id := fmt.Sprintf("%s%d", marker, i)
			target := other
			if i == size {
				id, target = "patch-target", team
			}
			issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", target.Key, i+1), Number: i + 1, Title: id, Team: target,
				State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now}
			if i == size {
				issue.Assignee = &domain.User{ID: "outside"}
				issue.SubscriberIDs = []string{owner.ID, "outside"}
			}
			data.Issues = append(data.Issues, issue)
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := taskIssueSelect{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if got := read.markedRows(t, db, config.Driver, marker); got != size {
			t.Fatalf("seeded %d unrelated rows in %s, want %d", got, table, size)
		}
	}

	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	actor := mcpActor{WorkspaceKey: ws, User: owner, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	wantKey := team.Key
	for _, test := range []struct {
		name, body string
		tool       bool
	}{
		{"key", `{"key":"PAT"}`, false},
		{"tool-key", `{"key":"TPT"}`, true},
		{"tool-private", `{"private":true}`, true},
		{"public", `{"private":false}`, false},
		{"private", `{"private":true}`, false},
		{"tool-empty", `{}`, true},
		{"empty", `{}`, false},
		{"subteam", `{"subTeamAction":"detach"}`, false},
		{"retire", `{"retired":true}`, false},
		{"restore", `{"retired":false}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			switch test.name {
			case "key":
				wantKey = "PAT"
			case "tool-key":
				wantKey = "TPT"
			}
			var mu sync.Mutex
			var reads []taskIssueSelect
			var count int
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				mu.Lock()
				defer mu.Unlock()
				count++
				q = strings.TrimSpace(q)
				if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
					(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
					reads = append(reads, taskIssueSelect{q, slices.Clone(args)})
				}
			})
			if test.tool {
				args := map[string]any{"id": team.ID}
				if err := json.Unmarshal([]byte(test.body), &args); err != nil {
					t.Fatal(err)
				}
				result, err := f.service.callFlowTool(store.ContextWithActor(ctx, owner), actor, "save_team", args)
				var receipt domain.Team
				if err != nil || jsonClone(result, &receipt) != nil || receipt.ID != team.ID || receipt.Key != wantKey {
					t.Fatalf("save_team returned an unexpected receipt: %v", err)
				}
			} else {
				req := outageRequest{http.MethodPatch, "/api/workspaces/" + ws + "/teams/" + team.ID, test.body, cookie}
				w := req.serve(ctx, f.host.Config.Handler)
				var got domain.Team
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != team.ID || got.Key != wantKey {
					t.Fatalf("unexpected team response (HTTP %d)", w.Code)
				}
			}

			// Replay after the request, without taking the observed locks.
			mu.Lock()
			total, observed := count, slices.Clone(reads)
			mu.Unlock()
			var issues, content, locked, target int
			for _, read := range observed {
				n := read.markedRows(t, db, config.Driver, marker)
				if strings.Contains(read.query, " workspace_content_records ") {
					content += n
				} else {
					issues += n
					target += read.markedRows(t, db, config.Driver, "patch-target")
				}
				if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
					locked += n
				}
			}
			t.Logf("%s statements=%d selects=%d unrelated issues=%d content=%d locked=%d", config.Driver, total, len(observed), issues, content, locked)
			if total == 0 || issues+content != 0 || locked != 0 {
				t.Error("want observed statements and zero unrelated rows read or locked")
			}
			if (target > 0) != (test.name == "tool-private" || test.name == "private") {
				t.Errorf("unexpected target issue reads: %d", target)
			}
			if test.name == "tool-private" {
				issue, err := repo.IssueRecord(t.Context(), ws, "patch-target")
				if err != nil || issue.Team.Key != wantKey || issue.Identifier != fmt.Sprintf("%s-%d", team.Key, size+1) ||
					issue.Assignee != nil || !slices.Equal(issue.SubscriberIDs, []string{owner.ID}) {
					t.Fatalf("unexpected target issue after privacy change: %v", err)
				}
			}
		})
	}
}

// Keep the old full writer as the oracle for the inputs exercised below.
// The distinct payload type preserves the event JSON and selects the
// original collection replacement instead of the typed PATCH callback.
func fullTeamPatch(s *server, w http.ResponseWriter, r *http.Request) {
	type originalInput domain.TeamMutationInput
	var input originalInput
	if !decodeJSON(w, r, &input) {
		return
	}
	ws, id := r.PathValue("workspaceKey"), r.PathValue("teamId")
	metadata, _ := s.store.WorkspaceSettingsMetadata(ws)
	members, err := s.store.ListTeamMembers(r.Context(), metadata.Workspace.ID)
	if writeAuthCheckFailure(w, err) {
		return
	}
	var updated domain.Team
	err = s.store.MutateWorkspace(r.Context(), ws, "team.updated", id, input, func(data *domain.Bootstrap) error {
		if len(data.TeamMembers) == 0 && len(members) > 0 {
			data.TeamMembers = slices.Clone(members)
		}
		i := domain.TeamIndex(data, id)
		if i < 0 {
			return errNotFound
		}
		team := &data.Teams[i]
		if input.Key != nil {
			key := strings.ToUpper(strings.TrimSpace(*input.Key))
			if domain.TeamKeyTaken(data, key, id) {
				return errTeamKeyTaken
			}
			team.Key = key
		}
		if input.Private != nil {
			team.Private = *input.Private
			if settings, exists := data.TeamSettings[id]; exists {
				if team.Private {
					settings.Access = "private"
				} else if strings.EqualFold(settings.Access, "private") {
					settings.Access = "public"
				}
				data.TeamSettings[id] = settings
			}
		}
		if input.Retired != nil && *input.Retired && input.SubTeamAction == "detach" {
			now := time.Now().UTC()
			team.RetiredAt = &now
			for child, settings := range data.TeamSettings {
				if settings.ParentTeamID == id {
					settings.ParentTeamID = ""
					settings.InheritIssueEstimation, settings.InheritWorkflowStatuses = false, false
					settings.InheritProjectStatuses, settings.InheritCycles = false, false
					data.TeamSettings[child] = settings
				}
			}
		}
		if input.Key == nil && input.Private == nil && input.Retired == nil {
			updated = *team
			return store.ErrNoMutation
		}
		now := time.Now().UTC()
		team.UpdatedAt = &now
		updated = *team
		allowed := map[string]bool{}
		for _, member := range data.TeamMembers {
			if member.TeamID == id {
				allowed[member.UserID] = true
			}
		}
		for i := range data.Issues {
			issue := &data.Issues[i]
			if issue.Team.ID != id {
				continue
			}
			if input.Private != nil && *input.Private {
				if issue.Assignee != nil && !allowed[issue.Assignee.ID] {
					issue.Assignee = nil
				}
				issue.SubscriberIDs = slices.DeleteFunc(issue.SubscriberIDs, func(user string) bool { return !allowed[user] })
			}
			issue.Team = updated
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func TestTeamPatchDifferential(t *testing.T) {
	t.Run("current counts", func(t *testing.T) { checkTeamPatchDifferential(t, true) })
	t.Run("stale counts", func(t *testing.T) { checkTeamPatchDifferential(t, false) })
}

func checkTeamPatchDifferential(t *testing.T, current bool) {
	f := scaleTeamCreateSetup(t)
	ws, team, owner := f.data.Workspace.URLKey, f.data.Teams[0], f.data.Viewer
	assigned := []string{"tm-l-bug", "tm-l-shared", "tm-l-area"}
	f.scaleTriageWriterFixture.prepare = f.prepare(func(t *testing.T) {
		if current {
			// The fixture assigns these labels after creating the catalog.
			err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.team_patch_counts", "", nil, func(data *domain.Bootstrap) error {
				for i := range data.Labels {
					if slices.Contains(assigned, data.Labels[i].ID) {
						data.Labels[i].ResourceType = "issue"
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	})
	member := f.principals[2].user
	adminCookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	memberCookie := outageCookie(ws, sessionTokenOf(t, f.principalClients[member.ID], f.host.URL))
	f.editBaseline = func(data *domain.Bootstrap) {
		child := domain.Team{ID: "patch-child", Key: "CHD", Name: "Child"}
		data.Teams = append(data.Teams, child)
		data.TeamSettings[child.ID] = domain.TeamSettings{TeamID: child.ID, ParentTeamID: team.ID, InheritWorkflowStatuses: true, InheritCycles: true}
		at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		data.Issues = append(data.Issues, domain.Issue{ID: "patch-issue", Identifier: team.Key + "-701", Number: 701, Version: 4,
			Title: "Team edit", Team: team, State: data.States[0], Creator: owner, Assignee: &member, SubscriberIDs: []string{member.ID, owner.ID}, CreatedAt: at, UpdatedAt: at})
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		data.Comments["patch-issue"] = []domain.Comment{{ID: "patch-comment", Body: "Existing discussion", User: owner, Version: 1, CreatedAt: at}}
	}
	path := "/api/workspaces/" + ws + "/teams/" + team.ID
	var want string
	for _, full := range []bool{true, false} {
		before := map[string]string{}
		var labels []domain.IssueLabel
		got, start := f.coldWritersRun(t, "legacy", []string{"teams", "teamSettings", "teamMembers"}, func(s *server) string {
			for _, row := range f.rows(t, `SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='labels'`, ws) {
				before[row[0].(string)] = row[1].(string)
			}
			mux := http.NewServeMux()
			patch := s.updateTeam
			if full {
				patch = func(w http.ResponseWriter, r *http.Request) { fullTeamPatch(s, w, r) }
			}
			mux.HandleFunc("PATCH /api/workspaces/{workspaceKey}/teams/{teamId}", patch)
			handler := s.withColdMetadataRouteMux(mux, s.authenticate(mux))
			var replies strings.Builder
			for _, step := range []struct {
				body   string
				cookie func(*http.Request)
				status int
			}{
				{`{"private":true}`, memberCookie, http.StatusForbidden},
				{`{"key":"CHD"}`, adminCookie, http.StatusBadRequest},
				{`{}`, adminCookie, http.StatusOK},
				{`{"key":" edt "}`, adminCookie, http.StatusOK},
				{`{"private":true,"key":"PVT"}`, adminCookie, http.StatusOK},
				{`{"private":false}`, adminCookie, http.StatusOK},
				{`{"retired":true,"subTeamAction":"detach"}`, adminCookie, http.StatusOK},
			} {
				w := (outageRequest{http.MethodPatch, path, step.body, step.cookie}).serve(t.Context(), handler)
				if w.Code != step.status {
					t.Fatalf("full=%t %s: HTTP %d, want %d", full, step.body, w.Code, step.status)
				}
				fmt.Fprintf(&replies, "%d %s\n", w.Code, w.Body.String())
			}
			view, ok := s.store.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
			if !ok {
				t.Fatal("missing team patch workspace")
			}
			labels = view.Labels
			return replies.String()
		})
		if len(got.State.Events) != 4 || len(got.Webhooks) != 4 || len(got.Realtime) != 4 {
			t.Fatalf("full=%t events/webhooks/realtime = %d/%d/%d", full, len(got.State.Events), len(got.Webhooks), len(got.Realtime))
		}
		for _, id := range assigned {
			i := slices.IndexFunc(labels, func(l domain.IssueLabel) bool { return l.ID == id })
			j := slices.IndexFunc(got.State.Metadata, func(row []any) bool { return row[0] == "labels" && row[1] == id })
			if i < 0 || j < 0 || labels[i].IssueCount != 1 || labels[i].ResourceType != "issue" {
				t.Fatalf("full=%t: expected one issue for label %s", full, id)
			}
			seed := labels[i]
			if !current {
				seed.IssueCount, seed.ResourceType = 0, ""
			}
			if before[id] != string(mustJSON(t, seed)) {
				t.Fatalf("unexpected initial label %s: %s", id, before[id])
			}
			row := got.State.Metadata[j]
			if full {
				if row[3] != string(mustJSON(t, labels[i])) {
					t.Fatalf("full writer did not refresh %s: %s", id, row[3])
				}
				// Only the full writer refreshes stale catalog counts. Expect
				// the scoped writer to preserve the exact original bytes.
				if !current {
					row[3] = before[id]
				}
			} else if row[3] != before[id] {
				t.Fatalf("team patch changed label %s: %s", id, row[3])
			}
		}
		actual := scaleTriageNormalize(t, []any{got, labels,
			f.rows(t, `SELECT id,identifier,version,collection_order,data FROM issue_records WHERE workspace_key=? ORDER BY id`, ws),
			f.rows(t, `SELECT issue_id,user_id FROM issue_subscriber_records WHERE workspace_key=? ORDER BY issue_id,user_id`, ws),
			f.rows(t, `SELECT issue_id,content FROM issue_search_documents WHERE workspace_key=? ORDER BY issue_id`, ws),
			f.rows(t, `SELECT kind,resource_id,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id`, ws),
		}, start)
		if full {
			want = actual
		} else if actual != want {
			t.Fatalf("team patch changed: %s", policyFirstDifference(want, actual))
		}
	}
}
