package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestAggregateCollisionEvidence(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		const pipelineKey = "sw25-key"
		ids := []string{"migration_sw25_collision", "review_event_sw25_collision", "release_pipeline_sw25_collision"}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21_sw25.collisions", "", nil, func(data *domain.Bootstrap) error {
			data.Drafts = nil
			for _, id := range ids {
				data.Drafts = append(data.Drafts, domain.Draft{
					ID: id + "-draft", ContentData: map[string]any{"id": id, "marker": id + "-earlier-reference", "hiddenCount": 37},
				})
			}
			data.Documents = append(data.Documents, domain.Document{
				ID: "sw25-release-collision-doc", Title: "Earlier reference", Creator: f.data.Viewer,
				ContentData: map[string]any{"id": ids[2], "marker": ids[2] + "-earlier-reference", "hiddenCount": 37},
			})
			data.MigrationJobs = []domain.MigrationJob{{ID: ids[0], UserID: f.data.Viewer.ID, Status: "mapping", Target: "before"}}
			data.Reviews = []domain.CodeReview{{
				ID: "review_sw25_collision", Events: []domain.ReviewEvent{{ID: ids[1], Type: "comment", Body: "Comment", Actor: f.data.Viewer}},
			}}
			data.ReleasePipelines = []domain.ReleasePipeline{{ID: ids[2], Name: "Pipeline", AccessKeyHash: secretHash(pipelineKey)}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for index, operation := range []func(){
			func() {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, f.host.URL+"/api/migrations/"+ids[0]+"/mappings", bytes.NewBufferString(`{"target":"flow"}`))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Workspace-Key", workspace)
				for _, cookie := range f.admin.Jar.Cookies(r.URL) {
					r.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatal(w.Code, w.Body.String())
				}
			},
			func() {
				actor := mcpActor{WorkspaceKey: workspace, User: f.data.Viewer}
				if _, err := f.service.callFlowTool(t.Context(), actor, "resolve_diff_thread", map[string]any{"threadId": ids[1]}); err != nil {
					t.Fatal(err)
				}
			},
			func() {
				w := resourceAccessScaleRead(t, f.scalePlatformFixture, nil, pipelineKey, http.MethodGet, "/api/release-ci/pipeline", "")
				if w.Code != http.StatusOK {
					t.Fatal(w.Code, w.Body.String())
				}
			},
		} {
			var event domain.RealtimeEvent
			repo.SetRealtimeSink(func(_ string, next domain.RealtimeEvent) { event = next })
			operation()
			var payload struct {
				Entity struct {
					ID          string `json:"id"`
					Marker      string `json:"marker"`
					HiddenCount int    `json:"hiddenCount"`
				} `json:"entity"`
			}
			if err := json.Unmarshal(event.Payload, &payload); err != nil ||
				event.AggregateID != ids[index] || payload.Entity.ID != ids[index] ||
				payload.Entity.Marker != ids[index]+"-earlier-reference" || payload.Entity.HiddenCount != 37 {
				t.Fatalf("legacy aggregate closure changed for %s: %s, err=%v", ids[index], event.Payload, err)
			}
		}
		cycleID := "sw25-existing-cycle-without-prefix"
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "cycle.updated", "", nil, func(data *domain.Bootstrap) error {
			data.Cycles = []domain.Cycle{
				{ID: "cycle_sw25_earlier", TeamID: f.public, Resources: []domain.CycleResource{{ID: cycleID, Title: "Earlier resource"}}},
				{ID: cycleID, TeamID: f.public, CalendarToken: "flow_cycle_sw25_existing"},
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var cycleEvent domain.RealtimeEvent
		repo.SetRealtimeSink(func(_ string, next domain.RealtimeEvent) { cycleEvent = next })
		w := resourceAccessScaleRead(t, f.scalePlatformFixture, f.admin, "", http.MethodPost, "/api/cycles/"+cycleID+"/calendar-token", workspace)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		var cyclePayload struct {
			Entity struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			} `json:"entity"`
		}
		if err := json.Unmarshal(cycleEvent.Payload, &cyclePayload); err != nil ||
			cyclePayload.Entity.ID != cycleID || cyclePayload.Entity.Title != "Earlier resource" {
			t.Fatal("nonprefix cycle aggregate no longer resolves its earlier resource", err)
		}
		current, ok := repo.WorkspaceMetadata(workspace)
		if !ok || current.MigrationJobs[0].Target != "flow" || !current.Reviews[0].Events[0].Resolved ||
			current.ReleasePipelines[0].AccessKeyLastUsedAt == nil || current.ReleasePipelines[0].AccessKeyLastUsedAt.After(time.Now().UTC()) {
			t.Fatal("collision fixture did not commit the intended target changes")
		}
	}
}
