package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestUnpublishedRefreshProgress(t *testing.T) {
	t.Run("pinned", func(t *testing.T) {
		_, view, ws := coldIncrementalFixture(t)
		view.markUnpublished(ws)
		ctx := WithPeerInstall(t.Context())
		tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: view.db, workspace: ws, reader: tx})
		if view.withLastPeerBuild(pinned, ws, true).Value(lastPeerBuildKey{}) != nil {
			t.Fatal("pinned reader certified a live build")
		}
		if err := view.RefreshUnpublishedWorkspace(pinned, ws); !errors.Is(err, ErrPeerSnapshotRequired) || !view.WorkspaceUnpublished(ws) {
			t.Fatal("pinned refresh", err)
		}
	})
	for _, mode := range []string{"delta", "full", "two misses", "later miss", "unknown first", "unknown last", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			ctx := WithPeerInstall(t.Context())
			start, _, _ := view.residentStamp(ws)
			if mode == "full" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			put := func(key domain.APIKey, outcome string) {
				t.Helper()
				tx := beginFenceTx(t, f.SQLiteStore)
				journalScalePut(t, tx, ws, "apiKeys", key.ID, key)
				if key.RevokedAt != nil {
					journalScalePut(t, tx, ws, "workspaceSettings", "requireTwoFactor", true)
				}
				if outcome == "peer" || outcome == "behind" {
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
					if outcome == "behind" {
						view.noteMissedInstall(ctx, ws, errors.New("installation failed"))
					}
					return
				}
				tx.captureMetadataCommitStamp(ws).saveCatchUp = view
				if outcome == "unknown" {
					defer f.db.commitHooks.Store(f.db.commitHooks.Swap(&commitHooks{
						commitAnswer: func(*sqlTx) error { return errors.New("missing commit reply") },
					}))
					if err := tx.Commit(); !errors.Is(err, ErrCommitOutcomeUnknown) {
						t.Fatal("expected an unknown outcome", err)
					}
					return
				}
				if err := tx.commit(func() error { return errors.New("installation failed") }); err != nil {
					t.Fatal(err)
				}
			}
			first := domain.APIKey{ID: "ci-key-1", Name: "First", CreatorID: f.data.Viewer.ID, SecretHash: tokenHash(ws), Scopes: []string{"read"}}
			var second domain.APIKey
			if err := json.Unmarshal(storedRecord(t, view, ws, "apiKeys", "ci-key-2"), &second); err != nil {
				t.Fatal(err)
			}
			second.Name = "Second"
			switch mode {
			case "unknown first":
				put(first, "unknown")
				put(second, "miss")
			case "unknown last":
				put(first, "miss")
				put(second, "unknown")
			case "two misses":
				put(first, "miss")
			default:
				put(first, "behind")
			}
			if !view.WorkspaceNeedsRefresh(ws) {
				t.Fatal("missing initial mark")
			}
			if mode == "revoked" {
				if _, err := view.APIKeyAuthenticationByID(ctx, ws, first.ID, nil); err != nil {
					t.Fatal(err)
				}
			}
			builds := 0
			var built copyStamp
			hook := func() {
				builds++
				var err error
				built, err = readMetadataStamp(ctx, view.db, ws)
				if err != nil {
					t.Fatal(err)
				}
				if builds == 2 && mode == "two misses" {
					put(second, "miss")
					return
				}
				if builds == 3 {
					before, err := view.AuthzEpoch(ctx, f.data.Workspace.ID)
					if err != nil {
						t.Fatal(err)
					}
					switch mode {
					case "later miss":
						put(second, "miss")
						if after, err := view.AuthzEpoch(ctx, f.data.Workspace.ID); err != nil || before != after {
							t.Fatal("a name change must preserve access", err)
						}
						return
					case "revoked":
						now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
						first.RevokedAt = &now
						put(first, "peer")
						if after, err := view.AuthzEpoch(ctx, f.data.Workspace.ID); err != nil || before == after {
							t.Fatal("revocation must change access", err)
						}
						return
					}
				}
				put(domain.APIKey{ID: "ci-key-3", Name: fmt.Sprintf("Peer %d", builds)}, "peer")
			}
			old := residentReloadBeforeInstall.Swap(&hook)
			defer residentReloadBeforeInstall.Store(old)
			err := view.RefreshUnpublishedWorkspace(ctx, ws)
			residentReloadBeforeInstall.Store(old)
			got, _, _ := view.residentStamp(ws)
			if builds != 3 || !view.WorkspaceNeedsRefresh(ws) || !view.needsWriterRefresh(ws) {
				t.Fatalf("builds=%d stamp=%+v pending=%t err=%v", builds, got, view.WorkspaceNeedsRefresh(ws), err)
			}
			switch mode {
			case "later miss", "revoked":
				if !errors.Is(err, errResidentReloadRace) || got != start {
					t.Fatalf("uncertified build installed at %+v: %v", got, err)
				}
				if mode == "revoked" {
					if _, err := view.APIKeyAuthenticationByID(ctx, ws, first.ID, nil); !errors.Is(err, ErrAuthForbidden) {
						t.Fatal("expected revoked access to be refused", err)
					}
				}
			default:
				if err != nil || got != built || !metadataStampPrecedes(start, got) {
					t.Fatalf("installed %+v, want %+v: %v", got, built, err)
				}
				state, err := view.WorkspacePeerState(ctx, ws)
				if err != nil || state.Current || state.MetadataRevision <= got.revision || !errors.Is(view.checkResidentMutationCopy(ctx, ws), errMutationCopyStale) {
					t.Fatalf("prefix accepted as current: %+v, %v", state, err)
				}
				keys := scaleColdTeamNative(t, view, ws).APIKeys
				for _, want := range []domain.APIKey{first, second} {
					if want.ID == second.ID && mode != "two misses" && mode != "unknown first" && mode != "unknown last" {
						continue
					}
					if !slices.ContainsFunc(keys, func(k domain.APIKey) bool { return k.ID == want.ID && k.Name == want.Name }) {
						t.Fatalf("installed copy lacks %s", want.ID)
					}
				}
			}
			if err := view.RefreshUnpublishedWorkspace(ctx, ws); err != nil || view.WorkspaceUnpublished(ws) {
				t.Fatal("quiet refresh did not settle the mark", err)
			}
			if mode == "revoked" {
				policy, ok := view.WorkspaceSettingsMetadata(ws)
				if !ok || !policy.WorkspaceSettings.RequireTwoFactor {
					t.Fatal("installed policy missing the new sign-in requirement")
				}
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}

func TestUnpublishedRefreshReadBudget(t *testing.T) {
	for _, mode := range []string{"delta", "full"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			writerPeerChange(t, f, ws, 1)
			view.markUnpublished(ws)
			if mode == "full" {
				forgetColdPublications(view.metadataResidency, ws)
			}
			defer SetMetadataWorkRetryWaitForTesting(0)()
			room := view.MetadataWorkReadRoomForTesting()
			release, err := view.HoldMetadataReadWorkForTesting(room)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if view.MetadataWorkReadRoomForTesting() != 0 || view.MetadataWriteReserveForTesting() == 0 {
				t.Fatal("expected only the write reserve to remain")
			}
			unblock, err := view.HoldMetadataWorkForTesting(view.MetadataWriteReserveForTesting())
			if err != nil {
				t.Fatal(err)
			}
			defer unblock()
			if err := view.RefreshUnpublishedWorkspace(WithPeerInstall(t.Context()), ws); !errors.Is(err, ErrMetadataWorkBudget) || !view.WorkspaceNeedsRefresh(ws) {
				t.Fatal("expected refusal at the hard limit with the mark intact", err)
			}
			unblock()
			if err := view.RefreshUnpublishedWorkspace(WithPeerInstall(t.Context()), ws); err != nil || view.WorkspaceUnpublished(ws) {
				t.Fatal("refresh with readers holding their share", err)
			}
			if view.MetadataWorkPeakForTesting() > view.MetadataWorkLimitForTesting() {
				t.Fatal("work exceeded the limit")
			}
			release()
			if view.MetadataWorkReadRoomForTesting() != room {
				t.Fatal("refresh retained work")
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}

func TestUnpublishedMarkPairs(t *testing.T) {
	t.Run("reader locks", func(t *testing.T) {
		r := newMetadataResidency()
		r.logical = map[string]*metadataLogicalSource{"ws": {stamp: copyStamp{"id", 8}}}
		s := &SQLiteStore{metadataResidency: r}
		s.markSaveUnpublished("ws", "id", false)
		woke := false
		s.SetSaveCatchUpSink(func(string) {
			if !r.mu.TryLock() {
				t.Error("reader woke repair under the residency lock")
				return
			}
			r.mu.Unlock()
			woke = true
		}, nil)
		if s.WorkspaceNeedsRefresh("ws") || !woke {
			t.Error("expected deferred key activity")
		}
		s.MarkSubscriptionGap()
		r.mu.Lock()
		defer r.mu.Unlock()
		done := make(chan bool, 1)
		go func() { done <- s.WorkspaceNeedsRefresh("ws") }()
		select {
		case required := <-done:
			if !required {
				t.Fatal("expected a required refresh")
			}
		case <-time.After(time.Second):
			t.Fatal("required mark waited for the residency lock")
		}
	})
	events := []string{"miss", "unknown", "gap", "repair", "key", "removed", "recreated", "renamed", "unbumped", "absent"}
	for _, left := range events {
		for _, right := range events {
			t.Run(left+"-"+right, func(t *testing.T) {
				r := newMetadataResidency()
				r.logical = map[string]*metadataLogicalSource{"ws": {stamp: copyStamp{"id", 8}}}
				s := &SQLiteStore{metadataResidency: r}
				wakes := 0
				s.SetSaveCatchUpSink(func(string) { wakes++ }, nil)
				var required, key, urgent, open, rebuild bool
				apply := func(event string) {
					src := r.logical["ws"]
					switch event {
					case "removed", "renamed", "recreated":
						r.mu.Lock()
						r.forgetWorkspaceMemos("ws", src != nil)
						delete(r.logical, "ws")
						if event == "recreated" {
							r.logical["ws"] = &metadataLogicalSource{stamp: copyStamp{"new", 1}}
						}
						r.mu.Unlock()
						required, key, urgent, open, rebuild = false, false, false, false, false
					case "absent":
						delete(r.logical, "ws")
					case "key":
						s.markSaveUnpublished("ws", "id", false)
						key = key || src != nil && src.Stamp().workspaceID == "id"
					case "gap":
						s.MarkSubscriptionGap()
						required = required || src != nil
					case "miss", "unknown":
						s.markSaveUnpublished("ws", "", event == "unknown")
						required, urgent, open = true, true, open || event == "unknown"
					case "repair", "unbumped":
						r.mu.Lock()
						r.markUnpublishedLocked("ws", unpublishedWrite{rebuild: true})
						r.mu.Unlock()
						required, urgent, rebuild = true, true, true
					}
				}
				apply(left)
				first := r.pending("ws")
				wakes = 0
				apply(right)
				next := r.pending("ws")
				if first != nil && next != nil && next != first && (next.sequence <= first.sequence || r.unpublished.CompareAndDelete("ws", first)) {
					t.Fatal("an earlier attempt could retire a later mark")
				}
				worker := (urgent || key && !required) && !open && !rebuild
				if s.WorkspaceUnpublished("ws") != (required || key) || s.OnlyKeyUsePending("ws") != (key && !required) ||
					s.WorkspaceNeedsRefresh("ws") != (required || key && r.logical["ws"] == nil) || s.SaveCatchUpPending("ws") != worker ||
					(next != nil && (next.open != open || next.rebuild != rebuild)) {
					t.Fatalf("pending %+v, wakes %d", next, wakes)
				}
				if next != nil && next != first && (wakes != 0) != (worker && r.logical["ws"] != nil) {
					t.Fatalf("unexpected wake count %d", wakes)
				}
			})
		}
	}
}
