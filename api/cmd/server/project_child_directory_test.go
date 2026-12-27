package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestProjectChildDirectoryReferences(t *testing.T) {
	const path = "/api/projects/project_children/"
	for _, variant := range []string{"historical keys", "duplicate", "overlong"} {
		t.Run(variant, func(t *testing.T) {
			if variant == "historical keys" && httpAllocationDatabaseFixtureScaleDatabaseConfig(t).Driver != "sqlite" {
				t.Skip("SQLite storage classes")
			}
			db := projectMemberFixture(t, 5)
			id, want := db.users[1].ID, "Test member"
			if variant == "historical keys" {
				metadataReloadSourceExec(t, db, "UPDATE workspace_metadata_records SET record_key=CAST(record_key AS BLOB) WHERE workspace_key=? AND ((field='users' AND record_key=?) OR (field IN ('teams','teamSettings') AND record_key='team_test'))", db.key, id)
				repairFixtureJournal(t, db.repo)
			} else {
				want = "Last directory name"
				if variant == "overlong" {
					id = strings.Repeat("p", 192)
				}
				err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.directory", "", nil, func(data *domain.Bootstrap) error {
					current := domain.User{ID: id, Name: want, DisplayName: want, Active: true}
					data.Users = append(data.Users, current)
					for i := range data.Projects {
						if data.Projects[i].ID == "project_children" {
							data.Projects[i].Lead = &domain.User{ID: id, Name: "Previous name"}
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
				if !rows.Next() || rows.Scan(&count) != nil || count != 0 {
					t.Fatal("expected inline directory")
				}
				rows.Close()
			}
			handler := db.handler(t, true)
			var snapshot struct{ Entity domain.Project }
			db.repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
				if event.Type == "project.milestone_created" {
					if err := json.Unmarshal(event.Snapshot, &snapshot); err != nil {
						t.Error(err)
					}
				}
			})
			defer db.repo.SetWebhookSink(nil)
			requestJSON[domain.ProjectMilestone](t, handler, "POST", path+"milestones", map[string]string{"name": "Review"}, 201)
			var stored domain.Project
			if err := json.Unmarshal(projectChildRows(t, db)[1], &stored); err != nil {
				t.Fatal(err)
			}
			for _, p := range []domain.Project{snapshot.Entity, stored} {
				if p.Lead == nil || p.Lead.ID != id || p.Lead.Name != want || p.Creator == nil || p.Creator.Name != "Test admin" {
					t.Errorf("expected lead %q and creator Test admin", want)
				}
			}
			resource := requestJSON[domain.ProjectResource](t, handler, "PATCH", path+"resources/link", map[string]any{"pinnedTeamIds": []string{"team_test"}}, 200)
			if !slices.Equal(resource.PinnedTeamIDs, []string{"team_test"}) {
				t.Error("missing team_test pin")
			}
			comment := requestJSON[domain.Comment](t, handler, "PATCH", path+"comments/note", map[string]bool{"resolved": true}, 200)
			if comment.ThreadSummary == nil || comment.ThreadSummary.Content != "Note" {
				t.Error("expected summary Note")
			}
		})
	}
}

func TestProjectChildFallbackMembership(t *testing.T) {
	db := projectMemberFixture(t, 5)
	ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), domain.User{ID: "outside", Active: true})
	for _, n := range []int{1, 47, 51} {
		var ids []string
		var mentions []any
		for i := range n {
			id := fmt.Sprintf("ref-%d", i)
			ids = append(ids, id)
			mentions = append(mentions, map[string]any{"type": "userMention", "id": id})
		}
		for _, tc := range []struct {
			operation, event string
			input            any
		}{
			{"comment", "project.comment_updated", domain.CommentUpdateInput{Body: "Edited", BodyData: map[string]any{"content": mentions}}},
			{"resource", "project.resource_updated", domain.ProjectResourceMutationInput{PinnedTeamIDs: &ids}},
		} {
			t.Run(fmt.Sprintf("%s/%d", tc.operation, n), func(t *testing.T) {
				scoped := projectRecordScope(ctx, "project", tc.operation, "project_children", tc.input)
				called := false
				err := db.repo.MutateWorkspace(scoped, db.key, tc.event, "project_children", tc.input, func(*domain.Bootstrap) error {
					called = true
					return store.ErrNoMutation
				})
				if called || !errors.Is(err, store.ErrAuthForbidden) {
					t.Fatalf("expected forbidden before callback, called=%t err=%v", called, err)
				}
			})
		}
	}
}
