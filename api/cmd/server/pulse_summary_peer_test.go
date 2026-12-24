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
	for _, change := range []string{"post", "timezone", "post during preparation", "busy until next tick"} {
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
			attempts := 0
			peer.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
				attempts++
				if attempts == 1 && change == "post during preparation" {
					save(post)
				}
				if change == "busy until next tick" && attempts <= 3 {
					save(func(data *domain.Bootstrap) {
						post(data)
						data.ProjectUpdates[project][0].Body = strconv.Itoa(attempts)
					})
				}
				return apply()
			}))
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
			if change == "busy until next tick" {
				err := scheduler.preparePulseSummaries(ctx, ws, end.Add(time.Hour))
				if !errors.Is(err, store.ErrResourceAccessChanged) || attempts != 3 || !cursor().Equal(end.Add(-24*time.Hour)) {
					t.Fatalf("expected an open window after three changes, attempts=%d cursor=%v err=%v", attempts, cursor(), err)
				}
			}
			if err := scheduler.preparePulseSummaries(ctx, ws, end.Add(time.Hour)); err != nil {
				t.Fatal(err)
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
