package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
)

func scaleColdWriteFixture(t *testing.T) (scaleFixture, *SQLiteStore, string) {
	t.Helper()
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "COLD writer fixture"), workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
		data.Settings["cold-write-native"] = map[string]any{
			"wide": int64(9007199254740993), "text": "warm\x00value",
			"nil": []string(nil), "empty": []string{},
		}
		data.Settings["cold-write-target"] = map[string]any{"value": "before"}
		data.Webhooks = []domain.Webhook{{ID: "cold-write-webhook", Enabled: true, URL: "https://example.test/cold"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.releaseMetadataLogicalSources)
	return f, view, workspace
}

func scaleColdWriteRow(t *testing.T, f scaleFixture, workspace string) []byte {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='settings' AND record_key='cold-write-target'`, workspace).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestScaleColdFullWriteNativePublication(t *testing.T) {
	f, view, workspace := scaleColdWriteFixture(t)
	wantInput := scaleColdTeamNative(t, f.SQLiteStore, workspace).Settings["cold-write-native"]
	coldQueries := 0
	var events int
	var webhooks int
	view.SetWebhookSink(func(key string, event domain.DomainEvent) {
		webhooks++
		source, err := view.retainMetadataLogicalSource(t.Context(), key)
		if err != nil {
			t.Error(err)
			return
		}
		defer source.Release()
		data, err := source.Select(t.Context(), MetadataRecordScope{Read: []RecordKey{{Kind: "settings", ID: "cold-write-target"}}}, 2<<20)
		if err != nil || !reflect.DeepEqual(data.Settings["cold-write-target"], map[string]any{"value": "after"}) {
			t.Error("webhook observed stale parent", err, data.Settings)
		}
	})
	// The sink's queue probe must be cancellable, not an unbounded wait.
	view.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
		events++
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		if err := view.withColdMetadataRead(ctx, func(context.Context, *SQLiteStore) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
			t.Error("sink did not retain cold gate", err)
		}
		source, err := view.retainMetadataLogicalSource(t.Context(), key)
		if err != nil {
			t.Error(err)
			return
		}
		defer source.Release()
		data, err := source.Select(t.Context(), MetadataRecordScope{Read: []RecordKey{{Kind: "settings", ID: "cold-write-target"}}}, 2<<20)
		if err != nil || !reflect.DeepEqual(data.Settings["cold-write-target"], map[string]any{"value": "after"}) {
			t.Error("sink observed stale parent", err, data.Settings)
		}
	})
	coldContext := WithSQLStatementObserver(t.Context(), func(string) { coldQueries++ })
	if err := view.withColdFullMutation(coldContext, workspace, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
		if view.writeMu.TryLock() {
			view.writeMu.Unlock()
			t.Error("cold callback did not hold parent write lock")
		}
		if !reflect.DeepEqual(data.Settings["cold-write-native"], wantInput) {
			t.Error("cold callback changed native preimage")
		}
		data.Settings["cold-write-target"] = map[string]any{"value": "after"}
		return "", nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := scaleColdWriteRow(t, f, workspace); string(got) != `{"value":"after"}` || events != 1 || webhooks != 1 {
		t.Fatalf("stored row %s, realtime events %d, webhooks %d", got, events, webhooks)
	}
	t.Logf("COLD publication used %d SQL statements", coldQueries)
	maxQueries := 20
	if f.dialect != "sqlite" {
		// External databases use the unfused bounded commit path.
		maxQueries = 48
	}
	if coldQueries == 0 || coldQueries > maxQueries {
		t.Fatalf("COLD publication used %d SQL statements, want 1 to %d", coldQueries, maxQueries)
	}
	view.mu.RLock()
	policy := view.workspaces[workspace]
	view.mu.RUnlock()
	if policy.Settings != nil || policy.Users != nil || policy.Documents != nil {
		t.Fatal("parent retained full cold graph")
	}
	if len(view.metadataResidency.coldSlot) != 0 || !view.writeMu.TryLock() {
		t.Fatal("cold gate or shared write lock leaked")
	}
	view.writeMu.Unlock()
}

func TestScaleColdFullWriteRollbackAndRejectedDispatch(t *testing.T) {
	f, view, workspace := scaleColdWriteFixture(t)
	want := scaleColdWriteRow(t, f, workspace)
	var eventCount int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM domain_events WHERE workspace_id=?`, f.data.Workspace.ID).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	prior, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer prior.Release()
	for _, mode := range []string{"callback", "policy", "unavailable", "external", "commit"} {
		t.Run(mode, func(t *testing.T) {
			limit := view.metadataResidency.policyLimit
			prepared := false
			previousHooks := f.db.commitHooks.Load()
			if mode == "policy" {
				view.metadataResidency.policyLimit = 1
			}
			if mode == "commit" {
				f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
					if tx.metadataCommitStamps[workspace] != nil {
						read := tx.ctx.Value(coldMetadataReadKey{}).(*coldMetadataRead)
						prepared = read.facade.coldWrite.prepared != nil
						tx.writeErr = errors.New("cold prepared commit rejected")
					}
				}})
			}
			defer func() {
				view.metadataResidency.policyLimit = limit
				f.db.commitHooks.Store(previousHooks)
			}()
			err := view.withColdFullMutation(t.Context(), workspace, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
				data.Settings["cold-write-target"] = map[string]any{"value": mode}
				if mode == "callback" {
					return "", errors.New("callback rollback")
				}
				if mode == "unavailable" {
					data.Settings["cold-write-native"] = time.Now().In(time.FixedZone("unaudited", 123))
				}
				if mode == "external" {
					data.Notifications = []domain.Notification{{ID: "must-roll-back", RecipientID: f.data.Viewer.ID}}
				}
				return "", nil
			})
			if err == nil {
				t.Fatal("invalid candidate committed")
			}
			if mode == "commit" && !prepared {
				t.Fatal("commit rejection did not exercise prepared publication")
			}
			if !bytes.Equal(want, scaleColdWriteRow(t, f, workspace)) {
				t.Fatal("rollback changed target row")
			}
			var count int
			if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM domain_events WHERE workspace_id=?`, f.data.Workspace.ID).Scan(&count); err != nil || count != eventCount {
				t.Fatal("rollback published domain event", err, count)
			}
			current, err := view.retainMetadataLogicalSource(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			same := current == prior
			current.Release()
			if !same || len(view.metadataResidency.coldSlot) != 0 {
				t.Fatal("failed publication replaced source or leaked gate")
			}
		})
	}
	for _, input := range []struct {
		event   string
		payload any
	}{
		{"workspace_preferences.updated", map[string]any{"featureFlags": map[string]bool{"issues": true}}},
		{"user_settings.updated", map[string]any{"language": "en"}},
		{"issue.updated", nil},
		{"loop.output_contract", nil},
	} {
		if err := view.withColdFullMutation(t.Context(), workspace, input.event, input.payload, func(*domain.Bootstrap) (string, error) {
			t.Fatal("unsupported dispatch callback ran")
			return "", nil
		}); !errors.Is(err, ErrBoundedMetadataCoverage) {
			t.Fatal("unsupported dispatch accepted", input.event, err)
		}
	}
}

func TestScaleColdFullWriteRefreshAndStamps(t *testing.T) {
	f, view, workspace := scaleColdWriteFixture(t)
	scaleInstallNativeSource(t, view, workspace, scaleColdTeamNative(t, view, workspace))
	checkStamp := func(exact bool) {
		t.Helper()
		source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Release()
		stored, err := readMetadataStamp(t.Context(), f.db, workspace)
		if err != nil {
			t.Fatal(err)
		}
		want := stored
		if !exact {
			want.revision = -1
		}
		resident, _, ok := view.residentStamp(workspace)
		if !ok || resident != want || source.Stamp() != want || source.committedStamp() != stored || source.behind.Load() == exact {
			t.Fatalf("want %v at commit %v, got source %v policy %v commit %v behind=%t", want, stored, source.Stamp(), resident, source.committedStamp(), source.behind.Load())
		}
	}
	err := view.withColdMetadataRead(t.Context(), func(ctx context.Context, facade *SQLiteStore) error {
		for index := 1; index <= 2; index++ {
			var trace WorkspaceReloadTrace
			if err := view.MutateWorkspaceScoped(WithWorkspaceReloadTrace(ctx, &trace), workspace, "application_policy.updated", "", nil, MetadataRecordScope{
				Write: []RecordKey{{Kind: "settings", ID: "cold-write-target"}},
			}, func(data *domain.Bootstrap) error {
				data.Settings["cold-write-target"] = map[string]any{"hot": index}
				return nil
			}); err != nil {
				return err
			}
			// The first full write can order its own commit but cannot
			// certify its unknown base. Its mark makes the next scoped
			// writer recover a SQL snapshot before the next full write.
			if trace.DeltaAttempts+trace.FullAttempts != index-1 {
				t.Fatalf("scoped write %d reloads: %+v", index, trace)
			}
			if err := view.withColdFullMutation(ctx, workspace, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
				raw, _ := json.Marshal(data.Settings["cold-write-target"])
				want, _ := json.Marshal(map[string]any{"hot": index})
				if !bytes.Equal(raw, want) {
					t.Errorf("cold writer ignored latest HOT postimage: %s", raw)
				}
				data.Settings["cold-write-target"] = map[string]any{"cold": index}
				return "", nil
			}); err != nil {
				return err
			}
			checkStamp(index == 2)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	if err := view.withColdFullMutation(t.Context(), workspace, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
		data.Settings["cold-write-target"] = map[string]any{"exact": true}
		return "", nil
	}); err != nil {
		t.Fatal(err)
	}
	checkStamp(true)
	if !view.writeMu.TryLock() {
		t.Fatal("shared mutex leaked")
	}
	view.writeMu.Unlock()
}

func TestScaleColdFullWriteRefreshAcrossCommits(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	view.startupLock, view.startupLockTimeout = f.startupLock, f.startupLockTimeout
	scaleInstallNativeSource(t, view, ws, scaleColdTeamNative(t, view, ws))
	if err := view.withColdFullMutation(ctx, ws, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
		data.Settings["own"] = "first"
		return "", nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := view.checkResidentMutationCopy(ctx, ws); err != errMutationCopyStale {
		t.Fatalf("unknown base after own commit: %v", err)
	}
	writerPeerChange(t, f, ws, 1)
	if _, err := f.db.DB.ExecContext(ctx, rewriteSQL(`UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='settings' AND record_key='ci-setting'`, f.dialect), []byte(`"direct"`), ws); err != nil {
		t.Fatal(err)
	}
	if f.RecordJournalCapture() == RecordJournalCaptureApplication {
		if _, err := f.ScheduleRecordJournalResync(ctx, ws); err != nil {
			t.Fatal(err)
		}
	}
	scope := MetadataRecordScope{
		Read:  []RecordKey{{"settings", "ci-setting"}, {"apiKeys", "ci-key-0"}},
		Write: []RecordKey{{"settings", "own"}},
	}
	if err := view.MutateWorkspaceScoped(ctx, ws, "application_policy.updated", "", nil, scope, func(data *domain.Bootstrap) error {
		if data.Settings["own"] != "first" || data.Settings["ci-setting"] != "direct" || len(data.APIKeys) != 1 || data.APIKeys[0].Name != "Peer 1" {
			t.Fatal("scoped callback did not see all three commits")
		}
		data.Settings["own"] = "second"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := view.checkResidentMutationCopy(ctx, ws); err != nil {
		t.Fatal(err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "after own, peer and direct commits")
}

func TestColdFullWritePreservesCallbackErrorAndSharesMutex(t *testing.T) {
	f, view, workspace := scaleColdWriteFixture(t)
	before := scaleColdWriteRow(t, f, workspace)
	called := false
	want := errors.New("refused COLD callback")
	if err := view.withColdFullMutation(t.Context(), workspace, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
		called = true
		data.Settings["cold-write-target"] = map[string]any{"value": "refused"}
		return "", want
	}); !called || err != want {
		t.Fatal("COLD writer changed callback error", err)
	}
	if after := scaleColdWriteRow(t, f, workspace); !bytes.Equal(before, after) {
		t.Fatal("refused COLD write changed the persisted row")
	}
	var owner coldWriteMutex
	facade := coldWriteMutex{shared: &owner}
	if !owner.TryLock() || facade.TryLock() {
		t.Fatal("delegating mutex does not share owner")
	}
	owner.Unlock()
	if !facade.TryLock() || owner.TryLock() {
		t.Fatal("facade lock did not exclude owner")
	}
	facade.Unlock()
}

func TestScaleColdFullWriteConflictRefresh(t *testing.T) {
	f, view, workspace := scaleColdWriteFixture(t)
	// A same-version writer commits after this view captured its native base.
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "conflicting writer fixture"), workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
		data.Settings["cold-write-target"] = map[string]any{"value": "peer"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var inputs []string
	if err := view.withColdFullMutation(t.Context(), workspace, "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
		inputs = append(inputs, data.Settings["cold-write-target"].(map[string]any)["value"].(string))
		data.Settings["cold-write-target"] = map[string]any{"value": "mine"}
		return "", nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inputs, []string{"before", "peer"}) {
		t.Fatal("retry discarded the original partial conflict refresh", inputs)
	}
	source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	data, err := source.Select(t.Context(), MetadataRecordScope{Read: []RecordKey{{Kind: "settings", ID: "cold-write-target"}}}, 2<<20)
	if err != nil || !reflect.DeepEqual(data.Settings["cold-write-target"], map[string]any{"value": "mine"}) {
		t.Fatal("retry installed wrong postimage", err, data.Settings)
	}
	if got := scaleColdWriteRow(t, f, workspace); string(got) != `{"value":"mine"}` {
		t.Fatalf("retry persisted %s, want mine", got)
	}
}

type scaleColdWriteCoordinator func(context.Context, string, func() error) error

func (run scaleColdWriteCoordinator) WithWorkspaceLock(ctx context.Context, workspace string, apply func() error) error {
	return run(ctx, workspace, apply)
}

func TestScaleColdFullWriteDefaultCoordinatorBinding(t *testing.T) {
	f, view, workspace := scaleColdWriteFixture(t)
	second := selectedExtraWorkspace(t, f, workspace+"-cold-default").Workspace.URLKey
	if err := view.RefreshInstalledMetadataViewForTesting(t.Context(), f.SQLiteStore, second); err != nil {
		t.Fatal(err)
	}
	view.mu.Lock()
	view.lastWorkspaceKey = workspace
	view.mu.Unlock()
	var locked, mutated string
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(ctx context.Context, key string, apply func() error) error {
		locked = key
		// Default switches after original selection but before acquiring its
		// workspace lock. The protected mutation must stay bound to that key.
		view.mu.Lock()
		view.lastWorkspaceKey = second
		view.mu.Unlock()
		return apply()
	}))
	if err := view.withColdFullMutation(t.Context(), "", "application_policy.updated", nil, func(data *domain.Bootstrap) (string, error) {
		mutated = data.Workspace.URLKey
		data.Settings["cold-write-target"] = map[string]any{"value": "locked-default"}
		return "", nil
	}); err != nil {
		t.Fatal(err)
	}
	if locked != workspace || mutated != locked {
		t.Fatal("default refresh changed the coordinator-protected key", locked, mutated)
	}
	var target map[string]any
	if err := json.Unmarshal(scaleColdWriteRow(t, f, workspace), &target); err != nil || target["value"] != "locked-default" {
		t.Fatal("mutation escaped original default workspace", err, target)
	}
	var rows int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='settings' AND record_key='cold-write-target'`, second).Scan(&rows); err != nil || rows != 0 {
		t.Fatal("new default was changed under old coordinator key", err, rows)
	}
}

func TestScaleColdLegacyWriteRetriesBusyWorkspaceLock(t *testing.T) {
	_, view, workspace := scaleColdWriteFixture(t)
	var attempts atomic.Int64
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(ctx context.Context, key string, apply func() error) error {
		if attempts.Add(1) == 1 {
			return fmt.Errorf("busy: %w", coordination.ErrWorkspaceLockBusy)
		}
		return apply()
	}))
	before := coldWorkspaceLockRetries.Load()
	err := view.coldLegacyWrite(WithColdWork(t.Context(), "cold-lock-retry"), workspace, func(ctx context.Context, facade *SQLiteStore) error {
		return facade.coordinator.WithWorkspaceLock(ctx, workspace, func() error { return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("workspace lock attempts = %d, want 2", got)
	}
	if got := coldWorkspaceLockRetries.Load() - before; got != 1 {
		t.Fatalf("cold workspace lock retries = %d, want 1", got)
	}
	if got := ColdSlotsHeldForTesting(); got != 0 {
		t.Fatalf("%d COLD slots leaked", got)
	}
}

func TestColdFavoriteReleaseAfterCommit(t *testing.T) {
	_, view, workspace := scaleColdWriteFixture(t)
	locks := 0
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks++
		if err := apply(); err != nil {
			return err
		}
		return coordination.ErrWorkspaceLockBusy
	}))
	defer view.SetWorkspaceCoordinator(nil)
	ctx := WithColdWork(t.Context(), "favorite write")
	err := view.MutateWorkspace(ctx, workspace, "favorite.removed", "pipeline", map[string]string{"type": "release_pipeline"}, func(*domain.Bootstrap) error {
		return nil
	})
	if locks != 1 || !MayHaveCommitted(err) || !errors.Is(err, coordination.ErrWorkspaceLockBusy) {
		t.Fatalf("workspace locks=%d err=%v", locks, err)
	}
}
