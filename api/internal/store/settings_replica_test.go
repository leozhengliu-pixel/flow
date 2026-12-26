package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPulseScheduleGeneration(t *testing.T) {
	f, view, ws, _, _ := settingsFenceFixture(t)
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	// Advance the installed generation before the callback takes its read.
	err := view.RunPulseSchedule(t.Context(), ws, func(ctx context.Context) error {
		if _, err := f.db.ExecContext(ctx, "UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=?", ws, cacheKindMetadata); err != nil {
			return err
		}
		if err := view.ReloadWorkspace(ctx, ws); err != nil {
			return err
		}
		read, found, err := view.BeginPulseScheduleRead(ctx, ws)
		if err != nil {
			return err
		}
		if !found {
			t.Fatal("workspace missing")
		}
		read.Close()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPulseRecordYields(t *testing.T) {
	for _, lock := range []string{"cursor", "policy", "epoch"} {
		t.Run(lock, func(t *testing.T) {
			f, view, ws, actor, _ := settingsFenceFixture(t)
			if view.dialect == "sqlite" {
				t.Skip("row locks require a network database")
			}
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
			tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var value string
			if lock == "epoch" {
				err = tx.QueryRowContext(t.Context(), "SELECT workspace_id FROM workspace_authz_epochs WHERE workspace_id=? FOR UPDATE", f.data.Workspace.ID).Scan(&value)
			} else {
				field, key := "settings", "pulseDeliveryCursors"
				if lock == "policy" {
					field, key = "userSettings", actor.ID
				}
				err = tx.QueryRowContext(t.Context(), "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=? FOR UPDATE", ws, field, key).Scan(&value)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := scalePulseSummaryCursor(t, view, ws)
			attempts := 0
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if strings.Contains(q, "FROM workspace_states WHERE workspace_key=? AND workspace_id=?") {
					attempts++
				}
			})
			candidates := []PulseSummaryCandidate{{UserID: actor.ID, Schedule: "daily", End: time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)}}
			err = view.CommitPulseSummaries(ctx, ws, candidates, scalePulseSummaryPrepare)
			if ctx.Err() != nil || !errors.Is(err, ErrDatabaseWriteBusy) || attempts < 2 || !bytes.Equal(before, scalePulseSummaryCursor(t, view, ws)) {
				t.Fatalf("Pulse attempts=%d result=%v context=%v", attempts, err, ctx.Err())
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := view.CommitPulseSummaries(t.Context(), ws, candidates, scalePulseSummaryPrepare); err != nil || bytes.Equal(before, scalePulseSummaryCursor(t, view, ws)) {
				t.Fatal("next tick", err)
			}
		})
	}
}

func TestMetadataInlineConversion(t *testing.T) {
	for _, field := range []string{"userSettings", "settings"} {
		t.Run(field, func(t *testing.T) {
			f, view, ws, actor, token := settingsFenceFixture(t)
			before := scaleColdTeamNative(t, view, ws)
			after := cloneBootstrap(before)
			long := strings.Repeat("x", 192)
			peer := coldIncrementalReloadedView(t, f, ws)
			peer.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
			if field == "userSettings" {
				after.UserSettings[long] = domain.UserSettings{UserID: long}
				err := peer.MutateUserSettings(settingsSession(t, peer, ws, actor, token), ws, actor.ID, nil, func(data *domain.Bootstrap) error {
					v := data.UserSettings[actor.ID]
					v.Language = "fr"
					data.UserSettings[actor.ID] = v
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				after.Settings[long] = true
				if err := peer.CommitPulseSummaries(t.Context(), ws, []PulseSummaryCandidate{{UserID: actor.ID, Schedule: "daily", End: time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)}}, scalePulseSummaryPrepare); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := view.db.BeginTx(t.Context(), view.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err = view.writeWorkspaceMetadataDelta(t.Context(), tx, ws, before, &after); !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("stale %s conversion: %v", field, err)
			}
		})
	}
}

func TestSettingsRetrySelection(t *testing.T) {
	for _, pulse := range []bool{true, false} {
		field := "userSettings"
		if pulse {
			field = "settings"
		}
		t.Run(field, func(t *testing.T) {
			f, view, ws, actor, token := settingsFenceFixture(t)
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
			key := actor.ID
			if pulse {
				key = "pulseDeliveryCursors"
			}
			ctx := settingsSession(t, view, ws, actor, token)
			old := f.db.commitHooks.Load()
			defer f.db.commitHooks.Store(old)
			rolledBack := false
			f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
				if tx.readOnly || rolledBack {
					return
				}
				rolledBack = true
				f.db.commitHooks.Store(old)
				if err := tx.Tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				tx.writeErr = ErrConcurrentWrite
				if _, err := f.db.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", ws, field, key); err != nil {
					t.Fatal(err)
				}
			}})
			if pulse {
				end := time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)
				if err := view.CommitPulseSummaries(t.Context(), ws, []PulseSummaryCandidate{{UserID: actor.ID, Schedule: "daily", End: end}}, scalePulseSummaryPrepare); err != nil {
					t.Fatal(err)
				}
				var got map[string]time.Time
				if json.Unmarshal(scalePulseSummaryCursor(t, view, ws), &got) != nil || !got[actor.ID].Equal(end) {
					t.Fatal("fallback cursor")
				}
			} else {
				err := view.MutateUserSettings(ctx, ws, actor.ID, nil, func(data *domain.Bootstrap) error {
					v := data.UserSettings[actor.ID]
					v.Language = "fr"
					data.UserSettings[actor.ID] = v
					return nil
				})
				if !errors.Is(err, ErrSettingsSelection) {
					t.Fatal("selection after rollback", err)
				}
			}
			if !rolledBack {
				t.Fatal("first attempt did not reach commit")
			}
		})
	}
}

func TestPulseScheduleEpoch(t *testing.T) {
	for _, mode := range []string{"missing", "held", "queued"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws, actor, _ := settingsFenceFixture(t)
			ctx := t.Context()
			id := f.data.Workspace.ID
			var holder *sqlTx
			if mode == "missing" {
				if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", id); err != nil {
					t.Fatal(err)
				}
			} else {
				if view.dialect == "sqlite" {
					t.Skip("independent row locks require a network database")
				}
				var err error
				holder, err = f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer holder.Rollback()
				var epoch int64
				if err = holder.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR UPDATE", id).Scan(&epoch); err != nil {
					t.Fatal(err)
				}
			}
			locks := 0
			release := func() {
				t.Helper()
				if err := lockRows(ctx, holder, "SELECT 1 FROM workspace_states WHERE workspace_key=? FOR UPDATE NOWAIT", ws); err != nil {
					t.Fatal("workspace root still locked", err)
				}
				if err := holder.Rollback(); err != nil {
					t.Fatal(err)
				}
				holder = nil
			}
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(ctx context.Context, workspace string, apply func() error) error {
				locks++
				if mode == "held" && holder != nil {
					release()
				}
				return apply()
			}))
			if mode == "queued" {
				ctx = WithSQLStatementObserver(ctx, func(q string) {
					if holder != nil && strings.HasPrefix(q, "SELECT 1 FROM workspace_authz_epochs WHERE workspace_id=? FOR SHARE") {
						release()
					}
				})
			}
			c := scalePulseSummaryCandidates("schedule", 1, true)[0]
			c.UserID, c.Notification.RecipientID = actor.ID, actor.ID
			c.Notification.ID = fmt.Sprintf("pulse_%s_%d", actor.ID, c.End.Unix())
			attempts := 0
			err := view.RunPulseSchedule(ctx, ws, func(ctx context.Context) error {
				if err := view.PinPulseSchedule(ctx, ws); err != nil {
					return err
				}
				read, found, err := view.BeginPulseScheduleRead(ctx, ws)
				if err != nil || !found {
					t.Fatal("schedule", err)
				}
				defer read.Close()
				if err = read.LoadSchedule(ctx); err != nil {
					return err
				}
				return view.CommitPulseSummaries(ctx, ws, []PulseSummaryCandidate{c}, func(PulseSummaryDispatchInput) (PulseSummaryDispatch, error) {
					attempts++
					return PulseSummaryDispatch{Send: true}, nil
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "held" && (locks != 1 || attempts < 2) || mode == "missing" && locks != 0 || mode == "queued" && (locks != 2 || holder != nil) {
				t.Fatalf("workspace locks %d, callbacks %d", locks, attempts)
			}
			var cursor map[string]time.Time
			if json.Unmarshal(scalePulseSummaryCursor(t, view, ws), &cursor) != nil || !cursor[actor.ID].Equal(c.End) {
				t.Fatal("window not advanced")
			}
			var rows int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND id=?", ws, c.Notification.ID).Scan(&rows); err != nil || rows != 1 {
				t.Fatal("summary count", rows, err)
			}
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_authz_epochs WHERE workspace_id=?", id).Scan(&rows); err != nil || rows != 1 {
				t.Fatal("epoch count", rows, err)
			}
		})
	}
}

func TestMetadataInlinePreimage(t *testing.T) {
	for _, mode := range []string{"default", "legacy", "held"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws, actor, _ := settingsFenceFixture(t)
			ctx := t.Context()
			if mode == "default" {
				if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?", ws, actor.ID); err != nil {
					t.Fatal(err)
				}
			} else if mode == "legacy" {
				raw, err := json.Marshal(domain.UserSettings{UserID: actor.ID, Language: "fr"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.db.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='userSettings' AND record_key=?", raw, ws, actor.ID); err != nil {
					t.Fatal(err)
				}
			}
			view = coldIncrementalReloadedView(t, f, ws)
			before := scaleColdTeamNative(t, view, ws)
			if before.UserSettings[actor.ID].PersonalSettingsVersion != 1 {
				t.Fatal("fixture lacks normalized settings")
			}
			after := cloneBootstrap(before)
			long := strings.Repeat("x", 192)
			after.UserSettings[long] = domain.UserSettings{UserID: long}
			if mode == "held" {
				if view.dialect == "sqlite" {
					t.Skip("independent row locks require a network database")
				}
				holder, err := f.db.BeginTx(ctx, f.recordTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				defer holder.Rollback()
				var key string
				if err = holder.QueryRowContext(ctx, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=? FOR UPDATE", ws, actor.ID).Scan(&key); err != nil {
					t.Fatal(err)
				}
				for i := range after.Users {
					if after.Users[i].ID == actor.ID {
						after.Users[i].DisplayName += " changed"
					}
				}
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
			}
			tx, err := view.db.BeginTx(ctx, view.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			_, err = view.writeWorkspaceMetadataDelta(ctx, tx, ws, before, &after)
			if mode == "held" {
				if !errors.Is(err, ErrConcurrentWrite) || ctx.Err() != nil {
					t.Fatal("conversion did not yield", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var raw []byte
			if err = tx.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var saved domain.Bootstrap
			if err = json.Unmarshal(raw, &saved); err != nil || !reflect.DeepEqual(saved.UserSettings, after.UserSettings) {
				t.Fatal("inline settings differ", err)
			}
		})
	}
}

func TestMetadataInlineRetry(t *testing.T) {
	f, view, ws, actor, token := settingsFenceFixture(t)
	peer := coldIncrementalReloadedView(t, f, ws)
	peer.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	session := settingsSession(t, peer, ws, actor, token)
	long := strings.Repeat("x", 192)
	calls := 0
	err := view.MutateWorkspace(WithColdWork(t.Context(), "settings conversion"), ws, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error {
		calls++
		if calls == 1 {
			if err := peer.MutateUserSettings(session, ws, actor.ID, nil, func(d *domain.Bootstrap) error {
				v := d.UserSettings[actor.ID]
				v.Language = "fr"
				d.UserSettings[actor.ID] = v
				return nil
			}); err != nil {
				return err
			}
		}
		data.UserSettings[long] = domain.UserSettings{UserID: long}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatal("conversion attempts", calls, err)
	}
	got := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, ws), ws)
	if got.UserSettings[actor.ID].Language != "fr" || got.UserSettings[long].UserID != long {
		t.Fatal("conversion omitted a saved value")
	}
}

func TestPulseScheduleMissingTeamSettings(t *testing.T) {
	f, _, ws, actor, _ := settingsFenceFixture(t)
	team := f.data.Teams[0].ID
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='teamSettings' AND record_key=?", ws, team); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	c := scalePulseSummaryCandidates("schedule", 1, true)[0]
	c.UserID, c.Notification.RecipientID = actor.ID, actor.ID
	c.Notification.ID = fmt.Sprintf("pulse_%s_%d", actor.ID, c.End.Unix())
	attempts, sent := 0, 0
	err := view.RunPulseSchedule(t.Context(), ws, func(ctx context.Context) error {
		if err := view.PinPulseSchedule(ctx, ws); err != nil {
			return err
		}
		read, found, err := view.BeginPulseScheduleRead(ctx, ws)
		if err != nil || !found {
			t.Fatal("schedule", err)
		}
		defer read.Close()
		if err := read.LoadSchedule(ctx); err != nil {
			return err
		}
		settings := read.Snapshot.TeamSettings[team]
		if settings.Timezone != "Etc/UTC" {
			t.Fatal("default zone", settings.Timezone)
		}
		attempts++
		if attempts == 1 {
			// A window prepared in another zone must be recalculated.
			settings.Timezone = "Asia/Tokyo"
			read.Snapshot.TeamSettings[team] = settings
		}
		return view.CommitPulseSummaries(ctx, ws, []PulseSummaryCandidate{c}, func(PulseSummaryDispatchInput) (PulseSummaryDispatch, error) {
			sent++
			return PulseSummaryDispatch{Send: true}, nil
		})
	})
	var cursor map[string]time.Time
	if err != nil || attempts != 2 || sent != 1 || json.Unmarshal(scalePulseSummaryCursor(t, view, ws), &cursor) != nil || !cursor[actor.ID].Equal(c.End) {
		t.Fatalf("attempts=%d dispatches=%d cursor=%v err=%v", attempts, sent, cursor, err)
	}
}
