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
		if view.withLastPeerBuild(pinned, ws).Value(lastPeerBuildKey{}) != nil {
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
			case "later miss", "unknown first", "unknown last", "revoked":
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
					if want.ID == second.ID && mode != "two misses" {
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
	kinds := map[string]unpublishedWrite{
		"local": {required: copyStamp{"id", 7}, access: "generation:1"}, "unknown": {unknown: true, passive: true}, "gap": {gap: true, passive: true},
		"key": {keyOnly: true}, "repair": {reload: true, passive: true},
	}
	for left, a := range kinds {
		for right, b := range kinds {
			t.Run(left+"-"+right, func(t *testing.T) {
				r := newMetadataResidency()
				r.logical = map[string]*metadataLogicalSource{"ws": {stamp: copyStamp{"id", 8}}}
				s := &SQLiteStore{metadataResidency: r}
				r.mu.Lock()
				first := r.markUnpublishedLocked("ws", a)
				incoming := b
				incoming.required, incoming.access = copyStamp{}, ""
				next := r.markUnpublishedLocked("ws", incoming)
				r.mu.Unlock()
				has := func(k string) bool { return left == k || right == k }
				if next.sequence <= first.sequence || next.required != first.required || next.access != "" || next.keyOnly != (left == "key" && right == "key") ||
					next.gap != has("gap") || next.unknown != has("unknown") || next.reload != has("repair") ||
					next.local != (has("local") || has("repair") || has("unknown")) ||
					s.SaveCatchUpPending("ws") != (!a.passive && !b.passive) || s.InstalledMissedWrites("ws") {
					t.Fatalf("merged mark %+v", next)
				}
			})
		}
	}
}
