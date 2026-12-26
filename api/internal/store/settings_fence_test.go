package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func settingsFenceFixture(t *testing.T) (scaleFixture, *SQLiteStore, string, domain.User, string) {
	t.Helper()
	f, _, ws := coldIncrementalFixture(t)
	actor, token := rotationMember(t, f, true)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "personal settings fixture"), ws, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error {
		data.UserSettings[actor.ID] = domain.UserSettings{UserID: actor.ID, Language: "en", PulseSchedule: "daily"}
		data.Settings["pulseDeliveryCursors"] = map[string]time.Time{actor.ID: time.Date(2026, 11, 15, 6, 0, 0, 0, time.UTC)}
		data.WorkspaceSettings.FeatureFlags["pulse"] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, coldIncrementalReloadedView(t, f, ws), ws, actor, token
}

func settingsSession(t *testing.T, view *SQLiteStore, ws string, actor domain.User, token string) context.Context {
	t.Helper()
	authority := admittedAuthority(t, view, ws, actor.ID, token, 30*24*time.Hour, nil)
	ctx := WithWriteAuthority(ContextWithActor(t.Context(), actor), authority)
	return WithProjectResourceSession(ctx, token, nil)
}

func TestSettingsFenceUnrelatedCommit(t *testing.T) {
	for _, kind := range []string{"settings", "cursor", "settings-key", "cursor-key"} {
		t.Run(kind, func(t *testing.T) {
			f, view, ws, actor, token := settingsFenceFixture(t)
			ctx := settingsSession(t, view, ws, actor, token)
			locks, attempts := 0, 0
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { locks++; return apply() }))
			advance := chooseMetadataShards(t, f, ws)
			project := documentPointStoredProject(t, f, "ci-project-04")
			policyStamp := view.metadataResidency.stamps[ws]
			keyActivity := strings.HasSuffix(kind, "-key")
			use := apiKeyUse{workspace: ws, keyID: "ci-key-1", at: time.Now().UTC()}
			if keyActivity && view.dialect == "sqlite" {
				// The serving copy stays on its earlier generation.
				peer := coldIncrementalReloadedView(t, f, ws)
				if err := peer.writeAPIKeyUse(t.Context(), use); err != nil {
					t.Fatal(err)
				}
			}
			var peerErr error
			hooks := &commitHooks{}
			hooks.beforeCommit = func(tx *sqlTx) {
				if tx.metadataCommitStamps[ws] == nil {
					return
				}
				attempts++
				if attempts != 1 {
					return
				}
				if !view.writeMu.TryLock() {
					t.Error("local writer lock held during SQL")
				} else {
					view.writeMu.Unlock()
				}
				if view.dialect == "sqlite" {
					if keyActivity {
						return
					}
					// SQLite admits one writer. Model the peer's counted revision on a separate shard.
					_, peerErr = tx.Tx.ExecContext(t.Context(), "UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=? AND shard=1", ws, cacheKindMetadata)
					return
				}
				peer, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
				if err != nil {
					peerErr = err
					return
				}
				defer peer.Rollback()

				if keyActivity {
					written, err := view.writeAPIKeyUseRows(t.Context(), peer, use)
					if err != nil || len(written) != 1 {
						t.Fatalf("key activity rows=%d err=%v", len(written), err)
					}
				} else {
					project.Name = "Peer title"
					journalScalePut(t, peer, ws, "projects", project.ID, project)
				}
				f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) { peerErr = advance(t.Context(), tx, 1) }})
				defer f.db.commitHooks.Store(hooks)
				err = peer.Commit()
				peerErr = errors.Join(peerErr, err)
			}
			old := f.db.commitHooks.Swap(hooks)
			defer f.db.commitHooks.Store(old)
			var err error
			if strings.HasPrefix(kind, "settings") {
				err = view.MutateUserSettings(ctx, ws, actor.ID, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
					v := data.UserSettings[actor.ID]
					v.Language = "fr"
					data.UserSettings[actor.ID] = v
					return nil
				})
			} else {
				err = view.CommitPulseSummaries(t.Context(), ws, []PulseSummaryCandidate{{UserID: actor.ID, Schedule: "daily", End: time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)}}, scalePulseSummaryPrepare)
			}
			if err != nil || peerErr != nil || attempts != 1 || locks != 0 {
				t.Fatalf("write=%v peer=%v attempts=%d workspace locks=%d", err, peerErr, attempts, locks)
			}
			if !view.WorkspaceNeedsRefresh(ws) {
				t.Fatal("partial publication omitted the reader refresh")
			}
			if !view.metadataResidency.logical[ws].behind.Load() {
				t.Fatal("partial publication marked current")
			}
			if view.metadataResidency.stamps[ws] != policyStamp {
				t.Fatal("partial write advanced the resident policy stamp")
			}
			if keyActivity {
				f.db.commitHooks.Store(old)
				if err := view.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				if view.WorkspaceUnpublished(ws) || view.checkResidentMutationCopy(t.Context(), ws) != nil {
					t.Fatal("reader did not recover the missed key activity")
				}
				for _, key := range scaleColdTeamNative(t, view, ws).APIKeys {
					if key.ID == use.keyID && key.LastUsedAt != nil && key.LastUsedAt.Equal(use.at) {
						return
					}
				}
				t.Fatal("missing key activity after reader refresh")
			}
		})
	}
}

func TestSettingsFenceSessionAndTabs(t *testing.T) {
	for _, mode := range []string{"tabs", "logout", "membership", "epoch"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws, actor, token := settingsFenceFixture(t)
			other := coldIncrementalReloadedView(t, f, ws)
			coord := scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() })
			view.SetWorkspaceCoordinator(coord)
			other.SetWorkspaceCoordinator(coord)
			ctx := settingsSession(t, view, ws, actor, token)
			var err error
			switch mode {
			case "logout":
				err = f.Logout(t.Context(), token)
			case "membership":
				_, err = f.db.ExecContext(t.Context(), "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, actor.ID)
			case "epoch":
				_, err = f.db.ExecContext(t.Context(), "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID)
			case "tabs":
				err = other.MutateUserSettings(ctx, ws, actor.ID, map[string]string{"language": "fr"}, func(data *domain.Bootstrap) error {
					v := data.UserSettings[actor.ID]
					v.Language = "fr"
					data.UserSettings[actor.ID] = v
					return nil
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			err = view.MutateUserSettings(ctx, ws, actor.ID, map[string]string{"interfaceTheme": "dark"}, func(data *domain.Bootstrap) error {
				v := data.UserSettings[actor.ID]
				v.InterfaceTheme = "dark"
				data.UserSettings[actor.ID] = v
				return nil
			})
			if mode == "tabs" {
				if err != nil {
					t.Fatal(err)
				}
				rows, err := f.db.QueryContext(t.Context(), "SELECT seq,payload FROM domain_events WHERE workspace_id=? AND event_type='user_settings.updated' AND aggregate_id=? ORDER BY seq", f.data.Workspace.ID, actor.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var last int64
				for _, field := range []string{"language", "interfaceTheme"} {
					var seq int64
					var raw []byte
					var patch map[string]string
					if !rows.Next() || rows.Scan(&seq, &raw) != nil || seq <= last || json.Unmarshal(raw, &patch) != nil || patch[field] == "" {
						t.Fatalf("out of order settings event for %s", field)
					}
					last = seq
				}
				if rows.Next() || rows.Err() != nil {
					t.Fatal("unexpected settings events", rows.Err())
				}
				if err := view.RefreshInstalledMetadataSource(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				read, ok, err := view.BeginAccountCollectionRead(t.Context(), ws, actor.ID, false)
				if err != nil || !ok {
					t.Fatal(ok, err)
				}
				defer read.Close()
				if read.Settings.Language != "fr" || read.Settings.InterfaceTheme != "dark" {
					t.Fatal("next account read omitted an edit")
				}
			} else if !errors.Is(err, ErrResourceAccessChanged) && !errors.Is(err, ErrAuthForbidden) {
				t.Fatal("stale admission", err)
			}
			var raw []byte
			if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?", ws, actor.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var got domain.UserSettings
			if json.Unmarshal(raw, &got) != nil || (got.InterfaceTheme == "dark") != (mode == "tabs") {
				t.Fatal("unexpected stored theme")
			}
		})
	}
}

func TestSettingsFenceFirstRow(t *testing.T) {
	for _, mode := range []string{"two-tabs", "erased"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws, actor, token := settingsFenceFixture(t)
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "personal settings fixture"), ws, "scale_p21.pulse_fixture", "", nil, func(data *domain.Bootstrap) error {
				delete(data.UserSettings, actor.ID)
				if mode == "erased" {
					for i, user := range data.Users {
						if user.ID == actor.ID {
							data.Users[i] = domain.DeletedUserIdentity(actor.ID)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			absent := func() {
				t.Helper()
				var n int
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='userSettings' AND record_key=?", ws, actor.ID).Scan(&n); err != nil || n != 0 {
					t.Fatal("first row", n, err)
				}
			}
			absent()
			a, b := coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws)
			var lock sync.Mutex
			coord := scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				lock.Lock()
				defer lock.Unlock()
				return apply()
			})
			ctx := ContextWithActor(t.Context(), actor)
			for _, v := range []*SQLiteStore{a, b} {
				v.SetWorkspaceCoordinator(coord)
				err := v.MutateUserSettings(settingsSession(t, v, ws, actor, token), ws, actor.ID, nil, func(*domain.Bootstrap) error { t.Fatal("missing row used the point callback"); return nil })
				if mode == "erased" {
					if !errors.Is(err, ErrAuthForbidden) {
						t.Fatal("erased point", err)
					}
					err = v.MutateUserSettings(ctx, ws, actor.ID, nil, func(*domain.Bootstrap) error { t.Fatal("erased fallback"); return nil })
					if !errors.Is(err, ErrAuthForbidden) {
						t.Fatal("erased", err)
					}
					absent()
					return
				}
				if !errors.Is(err, ErrSettingsSelection) {
					t.Fatal("selection", err)
				}
			}
			var answers [2]domain.UserSettings
			done := make(chan error, 2)
			for i, v := range []*SQLiteStore{a, b} {
				go func() {
					done <- v.MutateUserSettings(ctx, ws, actor.ID, nil, func(data *domain.Bootstrap) error {
						settings := data.UserSettings[actor.ID]
						settings.UserID = actor.ID
						if i == 0 {
							settings.Language = "fr"
						} else {
							settings.InterfaceTheme = "dark"
						}
						data.UserSettings[actor.ID] = settings
						answers[i] = settings
						return nil
					})
				}()
			}
			for range 2 {
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
			var stored domain.UserSettings
			merged := func(v domain.UserSettings) bool { return v.Language == "fr" && v.InterfaceTheme == "dark" }
			if json.Unmarshal(storedRecord(t, f.SQLiteStore, ws, "userSettings", actor.ID), &stored) != nil || !merged(stored) || !merged(answers[0]) && !merged(answers[1]) {
				t.Fatal("first edits did not merge")
			}
		})
	}
}

func TestPulsePolicyLockOrder(t *testing.T) {
	f, view, ws, actor, _ := settingsFenceFixture(t)
	var reads []string
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM workspace_metadata_records") {
			if _, where, ok := strings.Cut(q, " WHERE workspace_key=? AND "); ok {
				reads = append(reads, where)
			}
		}
	})
	err := view.smallRecordWrite(ctx, ws, false, func(ctx context.Context, a *smallRecordAttempt) error {
		w := pulseSummaryWork{store: view, ctx: ctx}
		defer w.close()
		batch := &pulseScheduleSnapshot{read: &PulseRead{Snapshot: &PulseFeedSnapshot{TeamSettings: f.data.TeamSettings}}}
		reads = nil
		if _, err := w.lockPulseInputs(a, batch, []PulseSummaryCandidate{{UserID: actor.ID, Notification: &domain.Notification{}}}); err != nil {
			return err
		}
		return ErrNoMutation
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reads) != 3 {
		t.Fatal("policy and cursor lock phases", reads)
	}
	for i, fields := range [][]string{{"notificationPreferences", "pushSubscriptions"}, {"settings"}, {"teamSettings", "userSettings", "workspaceSettings"}} {
		for _, field := range fields {
			if !strings.Contains(reads[i], "field='"+field+"'") {
				t.Fatalf("phase %d missing %s", i, field)
			}
		}
		lock := " FOR SHARE"
		if i == 1 {
			lock = " FOR UPDATE"
		}
		if view.dialect != "sqlite" && !strings.HasSuffix(reads[i], lock) || view.dialect == "sqlite" && strings.Contains(reads[i], " FOR ") {
			t.Fatal("lock mode", reads[i])
		}
	}
}

func TestSettingsFenceJournalGeneration(t *testing.T) {
	_, view, ws, actor, token := settingsFenceFixture(t)
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { return apply() }))
	ctx := settingsSession(t, view, ws, actor, token)
	// Present an older admission without changing the database-wide mode.
	authority := *writeAuthorityFrom(ctx)
	authority.epoch = "previous-" + authority.epoch
	err := view.writeAdmittedSettings(WithWriteAuthority(ctx, &authority), ws, actor.ID, nil, func(*domain.Bootstrap) error {
		t.Fatal("callback ran before renewed admission")
		return nil
	})
	if !errors.Is(err, ErrResourceAccessChanged) || MayHaveCommitted(err) {
		t.Fatalf("expected renewed admission, got %v", err)
	}
}
