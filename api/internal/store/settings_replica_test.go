package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
