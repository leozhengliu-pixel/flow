package main

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestDocumentSubscriberMembershipDifferential(t *testing.T) {
	t.Setenv("FLOW_API_RATE_LIMIT", "off")
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			if !repo.SmallRecordWritesEnabled() {
				t.Fatal("expected the bounded document writer")
			}
			f := resourceAccessScaleFixture(t, repo)
			workspace, actor := f.data.Workspace.URLKey, f.data.Viewer.ID
			api := f.host.URL
			team := f.data.Teams[0].ID
			client, member := resourceAccessScaleJoin(t, f, "Subscriber", idgen.New("document-subscriber-")+"@example.test", "member", team)
			_, suspended := resourceAccessScaleJoin(t, f, "Suspended", idgen.New("document-suspended-")+"@example.test", "member", team)
			_, nonMember := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, api, "Non-member", idgen.New("document-non-member-")+"@example.test")
			authRequest[any](t, f.admin, http.MethodPost, api+"/api/workspaces/"+workspace+"/members/"+suspended.ID+"/suspend", nil, "", http.StatusNoContent)
			ctx := store.WithMetadataFields(workspaceFixtureContext(t.Context()), "users")
			if err := repo.MutateWorkspace(ctx, workspace, "workspace.agent_guidance_updated", "", nil, func(data *domain.Bootstrap) error {
				data.Users = slices.DeleteFunc(data.Users, func(user domain.User) bool { return user.ID == member.ID })
				data.Users = append(data.Users, nonMember)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			members, err := repo.ListMembers(t.Context(), f.data.Workspace.ID)
			if err != nil || !slices.ContainsFunc(members, func(row domain.WorkspaceMember) bool { return row.User.ID == member.ID && row.Status == "active" }) {
				t.Fatalf("fixture member missing from active SQL membership: %v", err)
			}
			assertDirectoryGap := func(t *testing.T) {
				t.Helper()
				read, found, err := repo.BeginMemberDirectoryRead(t.Context(), workspace, false)
				if err != nil || !found {
					t.Fatalf("read installed member directory: found=%t err=%v", found, err)
				}
				defer read.Close()
				if _, ok := read.Users[member.ID]; ok || read.Users[nonMember.ID].ID == "" {
					t.Fatal("fixture directory must omit the member and include the non-member")
				}
			}
			assertDirectoryGap(t)
			project := authRequest[domain.Project](t, f.admin, http.MethodPost, api+"/api/projects", map[string]any{"name": "Subscriber project", "teamIds": []string{team}}, workspace, http.StatusCreated)
			want := []string{actor, member.ID}
			assertSubscribers := func(t *testing.T, doc domain.Document, ids []string) {
				t.Helper()
				if !slices.Equal(doc.SubscriberIDs, ids) {
					t.Fatalf("document %s subscriber IDs = %v, want %v", doc.ID, doc.SubscriberIDs, ids)
				}
			}
			for _, tc := range []struct {
				name     string
				projects []string
			}{
				{name: "standalone"},
				{name: "linked", projects: []string{project.ID}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					for _, addOn := range []string{"create", "patch"} {
						t.Run(addOn, func(t *testing.T) {
							input := map[string]any{"title": tc.name + " " + addOn, "projectIds": tc.projects}
							requested := []string{actor, " " + member.ID + " ", member.ID}
							if addOn == "create" {
								input["subscriberIds"] = requested
							}
							created := authRequest[domain.Document](t, f.admin, http.MethodPost, api+"/api/documents", input, workspace, http.StatusCreated)
							path := api + "/api/documents/" + created.ID
							if addOn == "create" {
								assertSubscribers(t, created, want)
							} else {
								assertSubscribers(t, created, []string{actor})
							}
							authRequest[any](t, f.admin, http.MethodPatch, path+"/access", map[string]any{
								"grants": []map[string]string{{"subjectType": "user", "subjectId": member.ID, "role": "viewer"}},
							}, workspace, http.StatusOK)
							assertDirectoryGap(t)
							if addOn == "patch" {
								updated := authRequest[domain.Document](t, f.admin, http.MethodPatch, path, map[string]any{"subscriberIds": requested}, workspace, http.StatusOK)
								assertSubscribers(t, updated, want)
							}
							assertSubscribers(t, authRequest[domain.Document](t, client, http.MethodGet, path, nil, workspace, http.StatusOK), want)
							assertDirectoryGap(t)
							authRequest[any](t, f.admin, http.MethodDelete, path, nil, workspace, http.StatusNoContent)
							page, err := repo.QueryNotifications(t.Context(), store.NotificationQuery{Workspace: workspace, UserID: member.ID, IncludeArchived: true, Limit: 100})
							if err != nil {
								t.Fatal(err)
							}
							notices := 0
							for _, notice := range page.Notifications {
								if notice.Type == notificationDocumentDeleted && notice.SourceID == created.ID {
									notices++
								}
							}
							if notices != 1 {
								t.Fatalf("document %s deletion notices = %d, want 1", created.ID, notices)
							}
						})
					}
				})
			}
			t.Run("refuses-invalid-additions", func(t *testing.T) {
				const unknown = "unknown-subscriber"
				checkError := func(response map[string]string, invalid ...string) {
					t.Helper()
					for _, id := range invalid {
						if !strings.Contains(response["error"], fmt.Sprintf("%q", id)) {
							t.Fatalf("subscriber error should name %q", id)
						}
					}
					if strings.Contains(response["error"], member.ID) {
						t.Fatal("subscriber error included an active member")
					}
				}
				invalid := []string{unknown, suspended.ID, nonMember.ID, ""}
				requested := append(slices.Clone(want), invalid...)
				response := authRequest[map[string]string](t, f.admin, http.MethodPost, api+"/api/documents", map[string]any{"subscriberIds": requested}, workspace, http.StatusBadRequest)
				checkError(response, invalid...)
				created := authRequest[domain.Document](t, f.admin, http.MethodPost, api+"/api/documents", map[string]string{"title": "Reject invalid subscribers"}, workspace, http.StatusCreated)
				path := api + "/api/documents/" + created.ID
				response = authRequest[map[string]string](t, f.admin, http.MethodPatch, path, map[string]any{"subscriberIds": requested}, workspace, http.StatusBadRequest)
				checkError(response, invalid...)
				for i := range 1001 {
					requested = append(requested, fmt.Sprintf("missing-%04d", i))
				}
				response = authRequest[map[string]string](t, f.admin, http.MethodPatch, path, map[string]any{"subscriberIds": requested}, workspace, http.StatusBadRequest)
				checkError(response, "missing-0000", "missing-1000", suspended.ID, nonMember.ID)
				readback := authRequest[domain.Document](t, f.admin, http.MethodGet, path, nil, workspace, http.StatusOK)
				assertSubscribers(t, readback, []string{actor})
				if readback.Version != created.Version {
					t.Fatal("refused PATCH changed the document version")
				}
			})
		})
	}
}
