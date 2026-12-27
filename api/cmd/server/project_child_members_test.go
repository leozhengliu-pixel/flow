package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func projectMemberFixture(t *testing.T, members int) *scaleDatabase {
	t.Helper()
	db := newScaleDatabase(t)
	if !db.repo.BoundedMetadataEnabled() {
		t.Fatal("expected resident metadata")
	}
	extra := members - len(db.users)
	db.repo.SeedAgentBudgetMembersForTesting(t, db.key, db.workspaceID, extra)
	err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		for i := range extra {
			name := fmt.Sprintf("member%d", i)
			id := db.key + "-" + name
			data.Users = append(data.Users, domain.User{ID: id, Name: name, DisplayName: name, Email: id + "@example.test", Active: true, EmailVerified: true})
		}
		team := data.Teams[0].ID
		if data.TeamSettings == nil {
			data.TeamSettings = map[string]domain.TeamSettings{}
		}
		settings := data.TeamSettings[team]
		settings.TeamID, settings.ResolvedSummaries = team, true
		data.TeamSettings[team] = settings
		creator, lead := data.Users[0], data.Users[1]
		lead.Name = "Previous name"
		project := domain.Project{
			ID: "project_children", Name: "Children", TeamIDs: []string{team}, Lead: &lead, Creator: &creator, CreatorID: creator.ID,
			MemberIDs: []string{lead.ID, creator.ID}, Initiatives: []string{"initiative_children"},
			Milestones: []domain.ProjectMilestone{{ID: "first", ProjectID: "project_children", Name: "First", Description: "Draft"}, {ID: "last", ProjectID: "project_children", Name: "Last"}},
			Resources:  []domain.ProjectResource{{ID: "link", ProjectID: "project_children", Type: "link", Title: "Link", URL: "https://example.test"}},
			Comments:   []domain.Comment{{ID: "note", Body: "Note", Version: 1, User: creator}},
		}
		data.Projects = append(data.Projects, project)
		data.Initiatives = append(data.Initiatives, domain.Initiative{
			ID: "initiative_children", Name: "Parent", ProjectIDs: []string{project.ID}, LeadTeamID: team, Owner: &lead, Creator: creator,
			Comments: []domain.Comment{{ID: "note", Body: "Note", Version: 1, User: creator}},
		})
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: "key_children", Name: "Children", CreatorID: creator.ID})
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "children", Enabled: true, URL: "https://example.test/events", CreatorID: creator.ID})
		data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: "label_group_children", Name: "Group", ResourceType: "project"})
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "label_children", Name: "Children", ResourceType: "project", Scope: "Workspace", GroupID: "label_group_children"})
		if members >= 60 {
			for len(data.Teams) < 60 {
				id := fmt.Sprintf("T%d", len(data.Teams))
				data.Teams = append(data.Teams, domain.Team{ID: id, Key: id, Name: id})
				data.TeamSettings[id] = domain.TeamSettings{TeamID: id}
			}
			for len(data.Labels) < 60 {
				id := fmt.Sprintf("label_extra_%d", len(data.Labels))
				data.Labels = append(data.Labels, domain.IssueLabel{ID: id, Name: id})
			}
			for len(data.Projects) < 60 {
				id := fmt.Sprintf("project_extra_%d", len(data.Projects))
				data.Projects = append(data.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{team}})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := db.query(t, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='users'", db.key)
	defer rows.Close()
	var count int
	if !rows.Next() || rows.Scan(&count) != nil || count != members {
		t.Fatalf("stored users = %d, want %d", count, members)
	}
	return db
}

func projectChildRows(t *testing.T, db *scaleDatabase) []json.RawMessage {
	t.Helper()
	rows := db.query(t, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND ((field='projects' AND record_key='project_children') OR (field='initiatives' AND record_key='initiative_children')) ORDER BY field", db.key)
	defer rows.Close()
	var result []json.RawMessage
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		result = append(result, raw)
	}
	if err := rows.Err(); err != nil || len(result) != 2 {
		t.Fatalf("parent rows = %d, error = %v", len(result), err)
	}
	return result
}

func TestProjectChildMemberCounts(t *testing.T) {
	t.Run("project members", func(t *testing.T) {
		collectionPageCases(t, func(t *testing.T, size int) {
			db := projectMemberFixture(t, 45)
			ids := make([]string, 40)
			err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.seed", "", nil, func(data *domain.Bootstrap) error {
				users := data.Users[len(data.Users)-len(ids):]
				for i := range users {
					ids[i] = users[i].ID
				}
				if size != 0 {
					padding := collectionPadding(t, size, users)
					for i := range users {
						users[i].Name += padding[i*len(padding)/len(users) : (i+1)*len(padding)/len(users)]
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			handler := db.handler(t, true)
			db.repo.SetWebhookSink(nil)
			got := requestJSON[domain.Project](t, handler, "PATCH", "/api/projects/project_children", map[string]any{"memberIds": ids}, 200)
			var saved domain.Project
			if err := json.Unmarshal(projectChildRows(t, db)[1], &saved); err != nil || !slices.Equal(saved.MemberIDs, ids) || !slices.Equal(got.MemberIDs, ids) {
				t.Fatal("incomplete project member list")
			}
		})
	})
	type action struct {
		event, method, path string
		body                any
		status              int
	}
	const project = "/api/projects/project_children/"
	actions := []action{
		{"project.milestone_updated", "PATCH", project + "milestones/first", map[string]string{"description": "Ready"}, 200},
		{"project.milestones_reordered", "POST", project + "milestones/reorder", map[string]any{"ids": []string{"last", "first"}}, 200},
		{"project.milestone_created", "POST", project + "milestones", map[string]string{"name": "Review"}, 201},
		{"project.resource_updated", "PATCH", project + "resources/link", map[string]any{"pinnedTeamIds": []string{"team_test"}}, 200},
		{"project.resource_created", "POST", project + "resources", map[string]string{"url": "https://example.test/new"}, 201},
		{"project.resource_deleted", "DELETE", project + "resources/link", nil, 204},
	}
	for _, kind := range []string{"project", "initiative"} {
		path := "/api/" + kind + "s/" + kind + "_children/comments"
		actions = append(actions,
			action{kind + ".commented", "POST", path, map[string]string{"body": "New"}, 201},
			action{kind + ".comment_updated", "PATCH", path + "/note", map[string]string{"body": "Edited"}, 200},
			action{kind + ".comment_resolved", "PATCH", path + "/note", map[string]bool{"resolved": true}, 200},
			action{kind + ".comment_unresolved", "PATCH", path + "/note", map[string]bool{"resolved": false}, 200},
			action{kind + ".comment_reaction_toggled", "POST", path + "/note/reactions", map[string]string{"emoji": "eyes"}, 200},
		)
	}
	actions = append(actions,
		action{"project.updated", "PATCH", "/api/projects/project_children", map[string]string{"summary": "Revised"}, 200},
		action{"initiative.updated", "PATCH", "/api/initiatives/initiative_children", map[string]string{"summary": "Revised"}, 200},
	)
	want := map[string]string{}
	for _, size := range []int{5, 60, 500} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			db := projectMemberFixture(t, size)
			handler := db.handler(t, true)
			events := make(chan domain.DomainEvent, len(actions))
			db.repo.SetWebhookSink(func(key string, event domain.DomainEvent) {
				if key == db.key && (event.AggregateID == "project_children" || event.AggregateID == "initiative_children") {
					events <- event
				}
			})
			defer db.repo.SetWebhookSink(nil)
			replace := []string{db.key, "workspace", db.workspaceID, "workspaceID"}
			for i, user := range db.users {
				replace = append(replace, user.ID, fmt.Sprintf("user%d", i), user.Email, fmt.Sprintf("user%d@example.test", i))
			}
			identity := strings.NewReplacer(replace...)
			for _, a := range actions {
				t.Run(a.event, func(t *testing.T) {
					code, body := rawRequest(t, handler, a.method, a.path, a.body)
					if code != a.status {
						t.Fatalf("HTTP %d, want %d: %s", code, a.status, body)
					}
					var event domain.DomainEvent
					select {
					case event = <-events:
					default:
						t.Fatal("missing webhook event")
					}
					if event.Type != a.event || event.ActorID != db.users[0].ID {
						t.Fatalf("unexpected event %s by %s", event.Type, event.ActorID)
					}
					if a.event == "project.comment_resolved" && !strings.Contains(body, "threadSummary") {
						t.Fatal("missing team thread summary")
					}
					if a.event == "project.milestone_updated" && !strings.Contains(body, "Draft") {
						t.Fatal("missing description history")
					}
					if a.event == "project.milestone_updated" {
						var snapshot struct{ Entity domain.Project }
						if err := json.Unmarshal(event.Snapshot, &snapshot); err != nil || snapshot.Entity.Lead == nil || snapshot.Entity.Lead.Name != db.users[1].Name {
							t.Fatal("webhook snapshot did not refresh the project lead")
						}
					}
					rows := db.query(t, "SELECT payload FROM domain_events WHERE id=?", event.ID)
					defer rows.Close()
					var payload []byte
					if !rows.Next() || rows.Scan(&payload) != nil || scaleNormalize(payload) != scaleNormalize(event.Payload) || rows.Next() || rows.Err() != nil {
						t.Fatal("expected one stored event matching the webhook input")
					}
					rows.Close()
					var answer any
					if code != http.StatusNoContent {
						if err := json.Unmarshal([]byte(body), &answer); err != nil {
							t.Fatal(err)
						}
					}
					raw, err := json.Marshal([]any{answer, event.Type, event.AggregateID, event.Payload, event.PreviousValues, event.Snapshot, projectChildRows(t, db)})
					if err != nil {
						t.Fatal(err)
					}
					got := scaleNormalize([]byte(identity.Replace(string(raw))))
					if size == 5 {
						want[a.event] = got
					} else if got != want[a.event] {
						t.Errorf("response, event or parent rows differ: got %s, want %s", got, want[a.event])
					}
				})
			}
		})
	}
}

func TestMilestoneConcurrentEditors(t *testing.T) {
	db := projectMemberFixture(t, 60)
	handler := db.handler(t, false)
	db.repo.SetWebhookSink(nil)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, user := range db.users[:2] {
		_, token, err := db.repo.Login(t.Context(), user.Email, scalePassword)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]string{"name": user.ID})
		req := httptest.NewRequest("POST", "/api/projects/project_children/milestones", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		go func() {
			<-start
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			results <- w
		}()
	}
	close(start)
	for range 2 {
		if w := <-results; w.Code != 201 {
			t.Errorf("HTTP %d: %s", w.Code, w.Body)
		}
	}
	var p domain.Project
	if err := json.Unmarshal(projectChildRows(t, db)[1], &p); err != nil {
		t.Fatal(err)
	}
	for _, user := range db.users[:2] {
		if len(p.Milestones) != 4 || !slices.ContainsFunc(p.Milestones, func(m domain.ProjectMilestone) bool { return m.Name == user.ID }) {
			t.Fatalf("missing concurrent edit by %s", user.ID)
		}
	}
}

func TestMilestoneSuspendedLead(t *testing.T) {
	db := projectMemberFixture(t, 60)
	lead := db.users[1]
	if err := db.repo.SuspendMember(t.Context(), db.workspaceID, lead.ID); err != nil {
		t.Fatal(err)
	}
	handler := db.handler(t, true)
	db.repo.SetWebhookSink(nil)
	requestJSON[domain.ProjectMilestone](t, handler, "POST", "/api/projects/project_children/milestones", map[string]string{"name": "Review"}, 201)
	var p domain.Project
	if err := json.Unmarshal(projectChildRows(t, db)[1], &p); err != nil {
		t.Fatal(err)
	}
	if p.Lead == nil || p.Lead.ID != lead.ID || p.Lead.Name != lead.Name || !slices.Contains(p.MemberIDs, lead.ID) {
		t.Fatal("suspended lead or member reference changed")
	}
}

func TestProjectLabelDirectoryWrites(t *testing.T) {
	db := projectMemberFixture(t, 60)
	handler := db.handler(t, true)
	db.repo.SetWebhookSink(nil)
	t.Run("project", func(t *testing.T) {
		p := requestJSON[domain.Project](t, handler, "PATCH", "/api/projects/project_children", map[string]any{"labelIds": []string{"label_children"}}, 200)
		if !slices.Equal(p.LabelIDs, []string{"label_children"}) {
			t.Fatalf("project labels = %v", p.LabelIDs)
		}
	})
	t.Run("archive", func(t *testing.T) {
		requestJSON[domain.LabelGroup](t, handler, "PATCH", "/api/label-groups/label_group_children", map[string]string{"archivedAt": "2026-01-01T00:00:00Z"}, 200)
		rows := db.query(t, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key='label_children'", db.key)
		defer rows.Close()
		var raw []byte
		var label domain.IssueLabel
		if !rows.Next() || rows.Scan(&raw) != nil || json.Unmarshal(raw, &label) != nil || label.ArchivedAt == nil {
			t.Fatal("group archive did not update the stored label")
		}
	})
}

func TestAPIKeyTeamDirectoryWrite(t *testing.T) {
	db := projectMemberFixture(t, 60)
	handler := db.handler(t, true)
	db.repo.SetWebhookSink(nil)
	key := requestJSON[domain.APIKey](t, handler, "PATCH", "/api/api-keys/key_children", map[string]any{"teamIds": []string{"team_test"}}, 200)
	if !slices.Equal(key.TeamIDs, []string{"team_test"}) || key.TeamRestriction != "selected" {
		t.Fatalf("team selection = %v, mode = %s", key.TeamIDs, key.TeamRestriction)
	}
	for _, n := range []int{47, 48} {
		t.Run(fmt.Sprintf("create/%d", n), func(t *testing.T) {
			ids := make([]string, n)
			for i := range ids {
				ids[i] = fmt.Sprintf("T%d", 59-i)
			}
			result := requestJSON[struct{ Key domain.APIKey }](t, handler, "POST", "/api/api-keys", map[string]any{
				"name": fmt.Sprintf("Selected %d", n), "teamIds": ids,
			}, 201)
			if result.Key.ID == "" || result.Key.TeamRestriction != "selected" || !slices.Equal(result.Key.TeamIDs, ids) {
				t.Fatal("incorrect team restriction")
			}
			rows := db.query(t, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' ORDER BY collection_order LIMIT 1", db.key)
			defer rows.Close()
			var first string
			if !rows.Next() || rows.Scan(&first) != nil || first != result.Key.ID {
				t.Fatal("expected the new key first")
			}
		})
	}
}
