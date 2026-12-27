package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestGitLabInstalledSourceOutcomes(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		for _, spec := range []struct{ name, provider, status string }{
			{"provider-NUL", "git\x00lab", "connected"},
			{"status-NUL", "gitlab", "con\x00nected"},
			{"config-NUL", "gitlab", "connected"},
		} {
			t.Run(spec.name, func(t *testing.T) {
				id := idgen.New("sw19-gitlab-source-")
				ctx := store.WithMetadataFields(workspaceFixtureContext(t.Context()), "integrationConnections")
				if err := repo.MutateWorkspace(ctx, workspace, "scale_p21_sw19.gitlab_source", "", nil, func(data *domain.Bootstrap) error {
					data.IntegrationConnections = []domain.IntegrationConnection{{
						ID: id, Provider: spec.provider, Status: spec.status,
						Config: map[string]string{"username": "before\x00after", "rotationEnabled": "tr\x00ue"},
					}}
					return nil
				}); err != nil {
					t.Fatal("accepted typed producer", err)
				}
				hydrated, err := repo.HydrateWorkspaceMetadata(t.Context(), workspace, store.MetadataRecordScope{
					Read: []store.RecordKey{{Kind: "integrationConnections", ID: id}},
				})
				if err != nil || len(hydrated.Data.IntegrationConnections) != 1 {
					t.Fatal("stored GitLab connection missing", err)
				}
				stored := hydrated.Data.IntegrationConnections[0]
				if stored.ID != id || stored.Provider != "gitlab" || stored.Status != "connected" ||
					stored.Config["username"] != "beforeafter" || stored.Config["rotationEnabled"] != "true" {
					t.Fatal("stored GitLab connection was not normalized")
				}
				service := &server{store: repo, authDisabled: true}
				for _, phase := range []string{"warm", "reloaded"} {
					t.Run(phase, func(t *testing.T) {
						if phase == "reloaded" {
							if err := repo.RefreshMetadataRecord(t.Context(), workspace, "integrationConnections", id); err != nil {
								t.Fatal(err)
							}
							if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
								t.Fatal(err)
							}
						}
						connections, err := (gitlabCodingSource{s: service}).GitLabConnections(t.Context(), workspace)
						if err != nil || len(connections) != 1 || connections[0].ID != id || connections[0].Username != "beforeafter" {
							t.Fatal("coding source lost the normalized GitLab connection", len(connections), err)
						}
						request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/integrations/gitlab/"+id+"/token", nil)
						request.Header.Set("X-Workspace-Key", workspace)
						_, connection := service.gitlabConnectionSnapshot(httptest.NewRecorder(), request, id)
						if connection == nil || connection.Config["rotationEnabled"] != "true" {
							t.Fatal("token snapshot lost the normalized rotation setting")
						}
					})
				}
			})
		}
	}
}

func TestGitLabAggregateSourceHold(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		workspace, id := f.data.Workspace.URLKey, idgen.New("sw19-gitlab-aggregate-")
		reset := func() {
			t.Helper()
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21_sw19.gitlab_collision", "", nil, func(data *domain.Bootstrap) error {
				data.Documents = []domain.Document{{
					ID:          idgen.New("sw19-gitlab-document-"),
					ContentData: map[string]any{"id": id, "name": "Earlier unrelated aggregate"},
				}}
				data.IntegrationConnections = []domain.IntegrationConnection{{
					ID: id, Provider: "gitlab", Status: "connected", Name: "Connection",
					Config: map[string]string{"rotationEnabled": "false"},
				}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		var payloads []json.RawMessage
		for _, bounded := range []bool{false, true} {
			reset()
			source := repo
			if bounded {
				var err error
				source, err = repo.BoundedMetadataViewForTesting(t.Context())
				if err != nil {
					t.Fatal(err)
				}
			}
			var event domain.RealtimeEvent
			source.SetRealtimeSink(func(_ string, actual domain.RealtimeEvent) { event = actual })
			updated, err := (&server{store: source}).saveGitLabConnection(context.Background(), workspace, id, "integration.token_rotation_updated", func(connection *domain.IntegrationConnection, _ time.Time) {
				connection.Config["rotationEnabled"] = "true"
			})
			source.SetRealtimeSink(nil)
			if err != nil || updated.Config["rotationEnabled"] != "true" {
				t.Fatal("actual connection update failed", err)
			}
			var payload map[string]any
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			entity, ok := payload["entity"].(map[string]any)
			if !ok || entity["id"] != id {
				t.Fatal("actual event entity missing", string(event.Payload))
			}
			if entity["name"] != "Earlier unrelated aggregate" {
				t.Fatalf("aggregate collision witness changed: bounded=%v entity=%v", bounded, entity)
			}
			canonical, err := source.HydrateWorkspaceMetadata(t.Context(), workspace, store.MetadataRecordScope{
				Read: []store.RecordKey{{Kind: "integrationConnections", ID: id}},
			})
			if err != nil || len(canonical.Data.IntegrationConnections) != 1 || canonical.Data.IntegrationConnections[0].Config["rotationEnabled"] != "true" {
				t.Fatal("canonical connection update changed", err)
			}
			payloads = append(payloads, event.Payload)
		}
		if !reflect.DeepEqual(payloads[0], payloads[1]) {
			t.Fatalf("aggregate effects differ: legacy=%s bounded=%s", payloads[0], payloads[1])
		}
	}
}
