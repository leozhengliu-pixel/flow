package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// The old writer scanned the record directory under both locks and could
// proceed on the first acquisition even if a peer won after preflight.
func TestUserSettingsRefreshOffLock(t *testing.T) {
	for _, name := range []string{"current", "peer", "after-preflight", "lost-base-after-preflight"} {
		t.Run(name, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			actor := f.data.Viewer
			ctx := ContextWithActor(t.Context(), actor)
			events := func() int {
				t.Helper()
				var n int
				if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='user_settings.updated'", f.data.Workspace.ID).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := events()
			advance := func() {
				t.Helper()
				peer := coldIncrementalReloadedView(t, f, ws)
				err := peer.MutateUserSettings(ctx, ws, actor.ID, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
					v := data.UserSettings[actor.ID]
					v.UserID, v.Language = actor.ID, "fr"
					data.UserSettings[actor.ID] = v
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if name == "peer" {
				advance()
			}
			missing := name == "lost-base-after-preflight"
			race := missing || name == "after-preflight"
			var coordinated bool
			var locks, scans, callbacks, published int
			view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				if race && locks == 1 {
					advance()
					if missing {
						forgetColdPublications(view.metadataResidency, ws)
					}
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			})
			view.SetWebhookSink(func(workspace string, event domain.DomainEvent) {
				published++
				if coordinated || workspace != ws || event.Type != "user_settings.updated" || event.AggregateID != actor.ID {
					t.Error("unexpected settings publication")
				}
			})
			var trace WorkspaceReloadTrace
			writeCtx := WithSQLStatementObserver(WithWorkspaceReloadTrace(ctx, &trace), func(q string) {
				if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if coordinated || !view.writeMu.TryLock() {
					t.Error("record directory scanned under a write lock")
					return
				}
				view.writeMu.Unlock()
			})
			err := view.MutateUserSettings(writeCtx, ws, actor.ID, map[string]string{"interfaceTheme": "dark"}, func(data *domain.Bootstrap) error {
				callbacks++
				v := data.UserSettings[actor.ID]
				if !coordinated || data.Viewer.ID != actor.ID || data.ViewerRole != "owner" || name != "current" && v.Language != "fr" {
					t.Error("incorrect callback actor, role or peer settings")
				}
				v.UserID, v.InterfaceTheme = actor.ID, "dark"
				data.UserSettings[actor.ID] = v
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			wantLocks, wantScans, wantEvents := 1, 1, 2
			if race {
				wantLocks++
			}
			if name == "current" {
				wantScans, wantEvents = 0, 1
			}
			if locks != wantLocks || scans != wantScans || trace.LockedReload != 0 ||
				missing && trace.FullAttempts != 1 || !missing && trace.FullAttempts != 0 {
				t.Errorf("locks=%d scans=%d trace=%+v", locks, scans, trace)
			}
			if n := events() - before; callbacks != 1 || published != 1 || n != wantEvents {
				t.Fatalf("callbacks=%d published=%d events=%d", callbacks, published, n)
			}
			var raw []byte
			if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?", ws, actor.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var stored domain.UserSettings
			if err := json.Unmarshal(raw, &stored); err != nil {
				t.Fatal(err)
			}
			installed := scaleColdTeamNative(t, view, ws).UserSettings[actor.ID]
			if stored.InterfaceTheme != "dark" || name != "current" && stored.Language != "fr" ||
				installed.Language != stored.Language || installed.InterfaceTheme != stored.InterfaceTheme {
				t.Fatal("peer or local settings missing in SQL or installed source")
			}
		})
	}
}

func TestUserSettingsRefreshRefusal(t *testing.T) {
	for _, name := range []string{"cancel-before-install", "continuous-race", "forbidden"} {
		t.Run(name, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			initial := view.metadataResidency.logical[ws]
			actor := f.data.Viewer
			if name == "forbidden" {
				actor.ID += "-not-member"
			}
			ctx, cancel := context.WithCancel(ContextWithActor(t.Context(), actor))
			defer cancel()
			var locks, callbacks, published int
			view.SetWebhookSink(func(string, domain.DomainEvent) { published++ })
			if name == "cancel-before-install" {
				writerPeerChange(t, f, ws, 1)
				hook := func() { cancel() }
				previous := residentReloadBeforeInstall.Swap(&hook)
				defer residentReloadBeforeInstall.Store(previous)
			}
			view.coordinator = scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				if name == "continuous-race" {
					writerPeerChange(t, f, ws, locks)
				}
				return apply()
			})
			err := view.MutateUserSettings(ctx, ws, actor.ID, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
				callbacks++
				return nil
			})
			switch name {
			case "cancel-before-install":
				if !errors.Is(err, context.Canceled) || locks != 0 || view.metadataResidency.logical[ws] != initial {
					t.Fatalf("cancel locks=%d err=%v", locks, err)
				}
			case "continuous-race":
				if !errors.Is(err, ErrConcurrentWrite) || locks != fullMutationAttempts {
					t.Fatalf("retry limit locks=%d err=%v", locks, err)
				}
			case "forbidden":
				if !errors.Is(err, ErrAuthForbidden) || locks != 1 {
					t.Fatalf("membership locks=%d err=%v", locks, err)
				}
			}
			if callbacks != 0 || published != 0 || view.metadataResidency.work.used != 0 {
				t.Fatalf("callbacks=%d published=%d work=%d", callbacks, published, view.metadataResidency.work.used)
			}
		})
	}
}
