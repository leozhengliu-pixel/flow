package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestPulseSummaryPeerCommit(t *testing.T) {
	for _, change := range []string{"post", "timezone", "unrelated writes", "failed refresh"} {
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
				if change != "post" {
					post(data)
				}
				if change == "failed refresh" {
					data.Loops = []domain.Loop{{ID: "scheduled-loop", Name: "Daily", TriggerType: "schedule", Status: "published", Enabled: true,
						CreatedAt: end, TriggerConfig: map[string]any{"unit": "day", "time": "10:00", "timezone": "UTC"}}}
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
			cursor := func() time.Time {
				t.Helper()
				rows, err := writer.ReadCanonicalRecords(ctx, ws, []store.RecordKey{{Kind: "settings", ID: "pulseDeliveryCursors"}}, "detail")
				var got map[string]time.Time
				if err != nil || len(rows.Items) != 1 || json.Unmarshal(rows.Items[0].Data, &got) != nil {
					t.Fatal("read cursor", err)
				}
				return got[id]
			}
			scheduler := &server{store: peer}
			if change == "failed refresh" {
				view, err := peer.BoundedMetadataViewForWorkspacesForTesting(ctx, ws)
				if err != nil {
					t.Fatal(err)
				}
				scheduler.store = view
				failure := errors.New("refresh unavailable")
				scheduler.reloadWorkspaceFn = func(context.Context, string) error { return failure }
				if err := scheduler.processDueDeliveries(store.WithColdWork(ctx, "delivery-scheduler"), end.Add(time.Hour)); !errors.Is(err, failure) {
					t.Fatalf("expected the refresh error, got %v", err)
				}
				if !cursor().Equal(end.Add(-24 * time.Hour)) {
					t.Fatal("failed refresh advanced the cursor")
				}
				loops, found, err := view.BeginLoopScheduleRead(ctx, ws, "schedule")
				if err != nil || !found {
					t.Fatal("read loop schedule", err)
				}
				defer loops.Close()
				if len(loops.Data.Loops) != 1 || loops.Data.Loops[0].NextRunAt == nil || !loops.Data.Loops[0].NextRunAt.Equal(end.Add(4*time.Hour)) {
					t.Fatal("loop schedule did not advance in the same tick")
				}
				return
			}
			writes := 0
			peer.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
				if change == "unrelated writes" {
					writes++
					save(func(data *domain.Bootstrap) { data.Settings["display"] = strconv.Itoa(writes) })
				}
				return apply()
			}))
			if err := scheduler.preparePulseSummaries(ctx, ws, end.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if change == "unrelated writes" {
				if writes != 1 {
					t.Fatalf("expected one summary write, got %d", writes)
				}
				rows, err := writer.ReadCanonicalRecords(ctx, ws, []store.RecordKey{{Kind: "settings", ID: "display"}}, "detail")
				var display string
				if err != nil || len(rows.Items) != 1 || json.Unmarshal(rows.Items[0].Data, &display) != nil || display != "1" {
					t.Fatalf("peer setting after summary = %q, err = %v", display, err)
				}
				if peer.InstalledWorkspaceCurrent(ctx, ws) {
					t.Fatal("cursor alone certified a copy missing the peer setting")
				}
			}
			got := cursor()
			if !got.Equal(end) {
				t.Errorf("cursor = %v, want %v", got, end)
			}
			n, err := writer.NotificationRecord(ctx, ws, id, "pulse_"+id+"_"+strconv.FormatInt(end.Unix(), 10))
			if err != nil || n.Payload == nil || !slices.Equal(n.Payload.UpdateIDs, []string{"window-update"}) {
				t.Fatalf("missing scheduled update at cursor %v (%v)", got, err)
			}
		})
	}
}
