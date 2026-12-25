package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// A retains yesterday's feed while B receives one update. Pause each tick at
// the prepared batch before opening its transaction, then choose the winner.
func TestPulseScheduleFencedPeers(t *testing.T) {
	for _, mode := range []string{"A-first", "B-first", "preferences", "disabled", "schedule", "erasure", "first-cursor", "workspace-default", "opt-out", "guest", "removed", "push"} {
		t.Run(mode, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			repo := openScaleServerTestStore(t, config)
			f := resourceAccessScaleFixture(t, repo)
			if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			ws, id := f.data.Workspace.URLKey, f.data.Viewer.ID
			if mode == "guest" || mode == "removed" {
				_, member := resourceAccessScaleJoin(t, f, "Recipient", idgen.New("recipient-")+"@example.test", "member", f.data.Teams[0].ID)
				id = member.ID
			}
			end := time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)
			now := end.Add(4 * time.Hour)
			project := "scheduled-" + id
			seed := func(edit func(*domain.Bootstrap)) {
				t.Helper()
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error { edit(data); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			seed(func(data *domain.Bootstrap) {
				data.WorkspaceSettings.FeatureFlags["pulse"] = true
				data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = "never"
				settings := data.UserSettings[id]
				settings.UserID, settings.PulseSchedule, settings.Timezone = id, "daily", "UTC"
				if mode == "workspace-default" {
					settings.PulseSchedule = "default"
					data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = "daily"
				}
				data.UserSettings[id] = settings
				data.Settings["pulseDeliveryCursors"] = map[string]time.Time{id: end.Add(-24 * time.Hour)}
				if mode == "first-cursor" {
					delete(data.Settings, "pulseDeliveryCursors")
				}
				on := domain.NotificationChannelPreferences{Enabled: true}
				data.NotificationPreferences[id] = domain.NotificationPreferences{UserID: id, Inbox: on, Desktop: on, Email: on, EmailFormat: "digest"}
				data.Projects = append(data.Projects, domain.Project{ID: project, Name: "Scheduled project", TeamIDs: []string{f.data.Teams[0].ID}, MemberIDs: []string{id}})
			})
			a := openScaleServerTestStore(t, config)
			if err := a.ReloadWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			seed(func(data *domain.Bootstrap) {
				if data.ProjectUpdates == nil {
					data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
				}
				data.ProjectUpdates[project] = []domain.ProjectUpdate{{ID: "window-update", ProjectID: project, Body: "Update", User: domain.User{ID: "pulse-writer"}, CreatedAt: end.Add(-time.Hour)}}
			})
			b := openScaleServerTestStore(t, config)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			var wg sync.WaitGroup
			defer func() { cancel(); wg.Wait() }()
			type tick struct {
				ready, run chan struct{}
				done       chan error
			}
			var ticks [2]tick
			var coordinator sync.Mutex
			for i, source := range []*store.SQLiteStore{a, b} {
				source.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
					if mode != "first-cursor" {
						t.Error("scheduled an existing cursor under the workspace lock")
					}
					coordinator.Lock()
					defer coordinator.Unlock()
					return apply()
				}))
				job := tick{make(chan struct{}), make(chan struct{}), make(chan error, 1)}
				ticks[i] = job
				wg.Add(1)
				go func() {
					defer wg.Done()
					svc := &server{store: source}
					var pause sync.Once
					job.done <- source.RunPulseSchedule(ctx, ws, func(ctx context.Context) error {
						return svc.preparePulseWindow(ctx, ws, now, nil, func(batch []store.PulseSummaryCandidate) error {
							pause.Do(func() {
								prepared := false
								for _, c := range batch {
									if c.UserID == id && c.Notification != nil {
										prepared = true
									}
								}
								if !prepared {
									t.Error("missing notification before intervening edit")
								}
								close(job.ready)
								select {
								case <-job.run:
								case <-ctx.Done():
								}
							})
							return source.CommitPulseSummaries(ctx, ws, batch, pulseSummaryDispatch)
						})
					})
				}()
			}
			for _, job := range ticks {
				select {
				case <-job.ready:
				case err := <-job.done:
					t.Fatal("tick ended before preparing", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			winner := 0
			switch mode {
			case "A-first", "first-cursor":
			case "B-first":
				winner = 1
			case "guest":
				if err := repo.UpdateMemberRole(ctx, f.data.Workspace.ID, id, "guest"); err != nil {
					t.Fatal(err)
				}
			case "removed":
				if err := repo.RemoveMember(ctx, f.data.Workspace.ID, id); err != nil {
					t.Fatal(err)
				}
			default:
				seed(func(data *domain.Bootstrap) {
					switch mode {
					case "push":
						data.PushSubscriptions = append(data.PushSubscriptions, domain.PushSubscription{ID: "pulse-push", UserID: id, Enabled: true})
					case "opt-out":
						p := data.NotificationPreferences[id]
						p.Inbox.Enabled = false
						data.NotificationPreferences[id] = p
					case "workspace-default":
						data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = "never"
					case "preferences":
						p := data.NotificationPreferences[id]
						p.Email.Enabled = false
						data.NotificationPreferences[id] = p
					case "disabled":
						data.WorkspaceSettings.FeatureFlags["pulse"] = false
					case "erasure":
						for i := range data.Users {
							if data.Users[i].ID == id {
								data.Users[i] = domain.DeletedUserIdentity(id)
							}
						}
					case "schedule":
						v := data.UserSettings[id]
						v.PulseSchedule = "never"
						data.UserSettings[id] = v
					}
				})
			}
			head, err := repo.RecordJournalHead(ctx, f.data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "first-cursor" {
				close(ticks[0].run)
				close(ticks[1].run)
			}
			for _, i := range []int{winner, 1 - winner} {
				if mode != "first-cursor" {
					close(ticks[i].run)
				}
				if err := <-ticks[i].done; err != nil {
					t.Fatal(err)
				}
			}
			after, err := repo.RecordJournalHead(ctx, f.data.Workspace.ID)
			before, parseErr := strconv.ParseInt(head, 10, 64)
			notificationID := "pulse_" + id + "_" + strconv.FormatInt(end.Unix(), 10)
			n, notificationErr := repo.NotificationRecord(ctx, ws, id, notificationID)
			rows := pulseSummaryDeliveryRows(t, repo, ws, notificationID, now)
			stopped := mode == "disabled" || mode == "schedule" || mode == "erasure" || mode == "removed" || mode == "workspace-default"
			if stopped || mode == "guest" || mode == "opt-out" {
				if !errors.Is(notificationErr, sql.ErrNoRows) || len(rows) != 0 {
					t.Fatal("unexpected summary", notificationErr, len(rows))
				}
			} else {
				if notificationErr != nil || n.Payload == nil || len(n.Payload.UpdateIDs) != 1 || n.Payload.UpdateIDs[0] != "window-update" {
					t.Fatal("missing scheduled update", notificationErr)
				}
				want := 2
				if mode == "preferences" {
					want = 1
				}
				if mode == "push" {
					want = 3
				}
				if len(rows) != want || rows[0].Channel != "desktop" || want >= 2 && rows[want-1].Channel != "email" || want == 3 && rows[1].Channel != "push" {
					t.Fatal("delivery channels", len(rows))
				}
			}
			if stopped {
				if err != nil || after != head {
					t.Fatal("policy change followed by a cursor commit", head, after, err)
				}
				return
			}
			if err != nil || parseErr != nil || after != strconv.FormatInt(before+1, 10) {
				t.Fatal("cursor commits", head, after, err)
			}
			cursor, err := repo.ReadCanonicalRecords(ctx, ws, []store.RecordKey{{Kind: "settings", ID: "pulseDeliveryCursors"}}, "detail")
			var got map[string]time.Time
			if err != nil || len(cursor.Items) != 1 || json.Unmarshal(cursor.Items[0].Data, &got) != nil || !got[id].Equal(end) {
				t.Fatal("cursor", err)
			}
		})
	}
}
