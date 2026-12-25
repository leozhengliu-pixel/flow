package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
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
			locks, writes := 0, 0
			peer.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				return apply()
			}))
			runCtx := ctx
			if change == "unrelated writes" {
				runCtx = store.WithSQLStatementObserver(ctx, func(q string) {
					if writes == 0 && strings.Contains(q, "SELECT m.team_id,m.user_id,m.role,m.joined_at") {
						writes++
						save(func(data *domain.Bootstrap) { data.Settings["display"] = strconv.Itoa(writes) })
					}
				})
			}
			if err := scheduler.preparePulseSummaries(runCtx, ws, end.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if locks != 0 {
				t.Fatalf("expected row-locked Pulse write without workspace locks, got %d", locks)
			}
			if change == "unrelated writes" && writes != 1 {
				t.Fatalf("expected one unrelated write during preparation, got %d", writes)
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

// A new workspace delivers daily, its people have no time zone of their own,
// and its team has one. The first tick stores the cursors; every later tick
// writes only that row and must not take the loaded feed for a changed zone.
func TestPulseScheduleTeamTimezone(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	ctx := t.Context()
	ws, id, team := f.data.Workspace.URLKey, f.data.Viewer.ID, f.data.Teams[0].ID
	if err := writer.MutateWorkspace(workspaceFixtureContext(ctx), ws, "workspace.updated", "", nil, func(data *domain.Bootstrap) error {
		if zone := data.UserSettings[id].Timezone; zone != "" {
			t.Errorf("default personal time zone = %q", zone)
		}
		if zone := data.TeamSettings[team].Timezone; zone != "Etc/UTC" {
			t.Errorf("default team time zone = %q", zone)
		}
		data.Projects = append(data.Projects, domain.Project{ID: "scheduled-" + id, Name: "Scheduled project", TeamIDs: []string{team}, MemberIDs: []string{id}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer := openScaleServerTestStore(t, config)
	locks := 0
	peer.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks++
		return apply()
	}))
	scheduler := &server{store: peer}
	end := time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)
	for day := range 3 {
		end := end.AddDate(0, 0, day)
		update := "update-" + strconv.Itoa(day)
		if err := writer.MutateWorkspace(workspaceFixtureContext(ctx), ws, "workspace.updated", "", nil, func(data *domain.Bootstrap) error {
			if data.ProjectUpdates == nil {
				data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
			}
			project := "scheduled-" + id
			data.ProjectUpdates[project] = append([]domain.ProjectUpdate{{ID: update, ProjectID: project, Body: "Update", User: domain.User{ID: "writer"}, CreatedAt: end.Add(-time.Hour)}}, data.ProjectUpdates[project]...)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		locks = 0
		if err := scheduler.preparePulseSummaries(ctx, ws, end.Add(time.Hour)); err != nil {
			t.Fatalf("tick %d: %v", day, err)
		}
		if day > 0 && locks != 0 {
			t.Fatalf("tick %d took the workspace lock %d times", day, locks)
		}
		rows, err := writer.ReadCanonicalRecords(ctx, ws, []store.RecordKey{{Kind: "settings", ID: "pulseDeliveryCursors"}}, "detail")
		var cursors map[string]time.Time
		if err != nil || len(rows.Items) != 1 || json.Unmarshal(rows.Items[0].Data, &cursors) != nil || !cursors[id].Equal(end) {
			t.Fatalf("tick %d left the cursor at %v (%v)", day, cursors[id], err)
		}
		n, err := writer.NotificationRecord(ctx, ws, id, "pulse_"+id+"_"+strconv.FormatInt(end.Unix(), 10))
		if err != nil || n.Payload == nil || !slices.Equal(n.Payload.UpdateIDs, []string{update}) {
			t.Fatalf("tick %d has no summary of its update (%v)", day, err)
		}
	}
}
