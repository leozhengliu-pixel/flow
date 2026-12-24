package main

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestPulseSummaryPeerCommit(t *testing.T) {
	for _, change := range []string{"post", "timezone", "post during preparation"} {
		t.Run(change, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			writer := openScaleServerTestStore(t, config)
			f := resourceAccessScaleFixture(t, writer)
			ctx := t.Context()
			ws, id := f.data.Workspace.URLKey, f.data.Viewer.ID
			end := time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)
			project := "scheduled-" + id
			save := func(edit func(*domain.Bootstrap)) {
				t.Helper()
				if err := writer.MutateWorkspace(workspaceFixtureContext(ctx), ws, "workspace.updated", "", nil, func(data *domain.Bootstrap) error {
					edit(data)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			post := func(data *domain.Bootstrap) {
				data.ProjectUpdates[project] = []domain.ProjectUpdate{{ID: "window-update", ProjectID: project, Body: "Update", User: domain.User{ID: "writer"}, CreatedAt: end.Add(-time.Hour)}}
			}
			save(func(data *domain.Bootstrap) {
				data.WorkspaceSettings.FeatureFlags["pulse"] = true
				settings := data.UserSettings[id]
				settings.UserID, settings.PulseSchedule, settings.Timezone = id, "daily", "UTC"
				data.UserSettings[id] = settings
				data.Settings["pulseDeliveryCursors"] = map[string]time.Time{id: end.Add(-24 * time.Hour)}
				data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Scheduled project", TeamIDs: []string{f.data.Teams[0].ID}, MemberIDs: []string{id}})
				if change == "timezone" {
					post(data)
				}
			})
			// Only the scheduler's own reads can refresh this second copy.
			peer := openScaleServerTestStore(t, config)
			switch change {
			case "post":
				save(post)
			case "timezone":
				save(func(data *domain.Bootstrap) {
					settings := data.UserSettings[id]
					settings.Timezone = "America/New_York"
					data.UserSettings[id] = settings
				})
				end = end.Add(5 * time.Hour)
			}
			first := true
			peer.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
				if first && change == "post during preparation" {
					first = false
					save(post)
				}
				return apply()
			}))
			if err := (&server{store: peer}).preparePulseSummaries(ctx, ws, end.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			cursor, err := writer.ReadCanonicalRecords(ctx, ws, []store.RecordKey{{Kind: "settings", ID: "pulseDeliveryCursors"}}, "detail")
			var got map[string]time.Time
			if err != nil || len(cursor.Items) != 1 || json.Unmarshal(cursor.Items[0].Data, &got) != nil || !got[id].Equal(end) {
				t.Errorf("cursor = %v, want %v (%v)", got[id], end, err)
			}
			n, err := writer.NotificationRecord(ctx, ws, id, "pulse_"+id+"_"+strconv.FormatInt(end.Unix(), 10))
			if err != nil || n.Payload == nil || !slices.Equal(n.Payload.UpdateIDs, []string{"window-update"}) {
				t.Fatalf("missing scheduled update at cursor %v (%v)", got[id], err)
			}
		})
	}
}
