package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestPersonalNotificationCardOutcomes(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
			t.Fatal(err)
		}
		workspace, actor := f.data.Workspace.URLKey, f.principals[2].user
		prefix := idgen.New("sw55-card-")
		record := domain.ChatIntegrationRecord{WorkspaceKey: workspace, ConnectionID: prefix + "connection", Provider: "lark", AppID: prefix + "app"}
		if err := repo.PutChatIntegration(t.Context(), record); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.DeleteChatIntegration(context.Background(), workspace, record.ConnectionID) })
		if err := repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "states", "teamSettings"), workspace, "scale_p21.sw55_workflow", "", nil, func(data *domain.Bootstrap) error {
			data.States = append(data.States,
				domain.WorkflowState{ID: prefix + "todo", TeamID: f.public, Name: "SW55 exact todo", Type: "unstarted", Default: true},
				domain.WorkflowState{ID: prefix + "done", TeamID: f.public, Name: "SW55 exact done", Type: "completed"})
			settings := data.TeamSettings[f.public]
			settings.DefaultStateID = prefix + "todo"
			data.TeamSettings[f.public] = settings
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			map[string]any{"title": "SW55 visible notification issue", "teamId": f.public, "stateId": prefix + "todo", "assigneeId": actor.ID}, workspace, http.StatusCreated)
		metadata, found := repo.WorkspaceMetadata(workspace)
		if !found {
			t.Fatal("notification fixture metadata missing")
		}
		privateTeam := ""
		for _, project := range metadata.Projects {
			if project.ID == "m2-unrelated" {
				privateTeam = project.TeamIDs[0]
			}
		}
		if privateTeam == "" {
			t.Fatal("notification fixture private team missing")
		}
		privateAdmin := authClient(t)
		authRequest[domain.AuthSession](t, privateAdmin, http.MethodPost, f.host.URL+"/api/auth/login",
			map[string]string{"email": f.principals[1].user.Email, "password": "p03-fixture-password"}, "", http.StatusOK)
		hidden := authRequest[domain.Issue](t, privateAdmin, http.MethodPost, f.host.URL+"/api/issue-records",
			map[string]any{"title": "SW55 hidden notification issue", "teamId": privateTeam}, workspace, http.StatusCreated)
		at := time.Date(2026, 11, 14, 6, 0, 0, 0, time.UTC)
		for _, language := range []struct{ name, saved, provider, want string }{
			{"english-over-feishu", "en-US", "feishu", "en"},
			{"chinese-over-lark", "zh-CN", "lark", "zh"},
			{"system-feishu", "system", "feishu", "zh"},
		} {
			for _, variant := range []string{"missing-issue", "review-precedence", "unauthorized-issue", "allowed-issue"} {
				t.Run(language.name+"/"+variant, func(t *testing.T) {
					notificationID := prefix + "notification"
					if err := repo.MutateUserSettings(t.Context(), workspace, actor.ID, map[string]json.RawMessage{}, func(data *domain.Bootstrap) error {
						settings := data.UserSettings[actor.ID]
						settings.UserID, settings.Language = actor.ID, language.saved
						data.UserSettings[actor.ID] = settings
						return nil
					}); err != nil {
						t.Fatal("save recipient language", err)
					}
					ctx := store.WithMetadataFields(workspaceFixtureContext(t.Context()), "notifications")
					if err := repo.MutateWorkspace(ctx, workspace, "scale_p21.sw55_notification", "", nil, func(data *domain.Bootstrap) error {
						notification := domain.Notification{ID: notificationID, RecipientID: actor.ID, IssueID: issue.ID,
							Type: "assignment", Title: "SW55 notification", Text: "SW55 exact notification line", Actor: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
						switch variant {
						case "missing-issue":
							notification.IssueID = prefix + "missing"
						case "review-precedence":
							notification.ReviewID = prefix + "review"
						case "unauthorized-issue":
							notification.IssueID = hidden.ID
						}
						data.Notifications = []domain.Notification{notification}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					type outcome struct {
						Card    json.RawMessage
						Actions []domain.ChatAction
					}
					var outputs []outcome
					baseline := repo.WorkspaceMetadataDecodes()
					for _, phase := range []string{"warm", "reloaded"} {
						t.Run(phase, func(t *testing.T) {
							if phase == "reloaded" {
								if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
									t.Fatal(err)
								}
								baseline = repo.WorkspaceMetadataDecodes()
							}
							ctx, closeOutput := beginMetadataOutputReads(t.Context())
							defer closeOutput()
							localRecord := record
							localRecord.Provider = language.provider
							identity := domain.ChatIdentity{UserID: actor.ID, OpenID: prefix + "open", AuthProvider: "password", AuthenticatedAt: time.Now().UTC()}
							started := time.Now().UTC()
							card, actions, err := (&server{store: repo}).chatPersonalNotificationCard(ctx, localRecord, identity,
								chatPersonalJob{UserID: actor.ID, NotificationID: notificationID},
								notificationEmailItem{Title: "SW55 card title", Line: "SW55 exact card line", URL: "https://flow.example.test/sw55"},
								domain.ChatJob{DedupKey: prefix + language.name + variant})
							if err != nil {
								t.Fatal(err)
							}
							if repo.MetadataWorkUsedForTesting() == 0 {
								t.Fatal("returned notification card lost output ownership before encoding")
							}
							raw, err := json.Marshal(card)
							if err != nil || !strings.Contains(string(raw), chatT(language.want, "open_in_flow")) {
								t.Fatalf("notification card lost recipient language %q: %s (%v)", language.want, raw, err)
							}
							wantActions := 0
							if variant == "allowed-issue" {
								wantActions = 3
								if !strings.Contains(string(raw), issue.Title) || !strings.Contains(string(raw), prefix+"todo") {
									t.Fatal("allowed notification card lost its issue or workflow selector")
								}
							}
							if len(actions) != wantActions || strings.Contains(string(raw), hidden.Title) {
								t.Fatal("notification card exposed hidden issue data or changed controls", len(actions))
							}
							for index := range actions {
								action := &actions[index]
								stored, err := repo.GetChatAction(ctx, workspace, record.ConnectionID, action.ID)
								a, _ := json.Marshal(action)
								b, _ := json.Marshal(stored)
								if err != nil || !bytes.Equal(a, b) || action.ExpiresAt.Before(started.Add(14*24*time.Hour)) || action.ExpiresAt.After(time.Now().UTC().Add(14*24*time.Hour)) {
									t.Fatal("notification card durable action changed", err)
								}
								if consumed, err := repo.ConsumeChatAction(ctx, workspace, record.ConnectionID, action.ID); err != nil || !consumed {
									t.Fatal("notification card action was not live", consumed, err)
								}
								action.ExpiresAt = time.Time{}
							}
							outputs = append(outputs, outcome{Card: raw, Actions: actions})
						})
						if repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != baseline {
							t.Fatal("notification card leaked work or decoded full workspace metadata")
						}
					}
					if len(outputs) == 2 && !reflect.DeepEqual(outputs[0], outputs[1]) {
						t.Fatal("reloaded personal notification card differs from warm output", policyFirstDifference(outputs[0], outputs[1]))
					}
				})
			}
		}
	}
}
