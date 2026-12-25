package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestBackgroundRepairUnknownCommit(t *testing.T) {
	for _, order := range []string{"unknown first", "unknown last"} {
		t.Run(order, func(t *testing.T) {
			f := newKeptIndexFixture(t)
			run := queuedSaveCatchUp(t, f.view, f.ws)
			unknown := func() {
				t.Helper()
				lost := errors.New("missing commit reply")
				defer f.db.commitHooks.Store(f.db.commitHooks.Swap(&commitHooks{commitAnswer: func(tx *sqlTx) error {
					if tx.metadataCommitStamps[f.ws] != nil {
						return lost
					}
					return nil
				}}))
				if err := f.trySave(t, t.Context(), f.view, "ci-doc-2", 1, false, nil, nil); !errors.Is(err, ErrCommitOutcomeUnknown) {
					t.Fatalf("commit result %v", err)
				}
			}
			miss := func() {
				var unlock func()
				defer SetResidentWriteBeforeCommitForTesting(func() {
					if unlock == nil {
						unlock = f.view.HoldWriteLockForTesting()
						t.Cleanup(unlock)
					}
				})()
				f.save(t, t.Context(), f.view, "ci-doc-1", false)
				if unlock == nil {
					t.Fatal("missed commit hook")
				}
				unlock()
			}
			if order == "unknown first" {
				unknown()
				if !f.view.WorkspaceUnpublished(f.ws) || run(t.Context()) {
					t.Fatal("unknown result must wait for a check")
				}
				miss()
			} else {
				miss()
				unknown()
			}
			unlock := f.view.HoldWriteLockForTesting()
			done := run(t.Context())
			unlock()
			if done || !f.view.WorkspaceUnpublished(f.ws) {
				t.Fatal("the pending install must still need SQL proof")
			}
			if !run(t.Context()) || f.view.WorkspaceUnpublished(f.ws) {
				t.Fatal("worker did not settle both writes")
			}
			coldIncrementalAssertExact(t, f.scaleFixture, f.view, f.ws, order)
		})
	}
}

func TestBackgroundRepairMovedRevision(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	writerPeerChange(t, f, ws, 1)
	run := queuedSaveCatchUp(t, view, ws)
	view.markSaveUnpublished(ws, "", false)
	hook := func() { residentReloadBeforeInstall.Store(nil); writerPeerChange(t, f, ws, 2) }
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	var trace WorkspaceReloadTrace
	done := run(WithWorkspaceReloadTrace(t.Context(), &trace))
	residentReloadBeforeInstall.Store(nil)
	if done || !view.WorkspaceUnpublished(ws) {
		t.Fatal("the moved revision needs another check")
	}
	base, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
	if !ok {
		t.Fatal("no derivation base")
	}
	defer base.source.Release()
	if !trace.RepairAdvanced || !base.buildOnly || view.InstalledWorkspaceCurrent(t.Context(), ws) {
		t.Fatal("expected the completed revision as a private base only")
	}
	if !run(t.Context()) || view.WorkspaceUnpublished(ws) {
		t.Fatal("retry did not settle the newer revision")
	}
	coldIncrementalAssertExact(t, f, view, ws, "newer revision")
}

func TestBackgroundRepairPartialInstall(t *testing.T) {
	for _, path := range []string{"logical", "policy", "missed"} {
		t.Run(path, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			run := queuedSaveCatchUp(t, view, ws)
			writerPeerChange(t, f, ws, 1)
			stamp, err := readMetadataStamp(t.Context(), f.db, ws)
			if err != nil {
				t.Fatal(err)
			}
			if path == "missed" {
				view.markUnpublished(ws)
			} else {
				base, err := view.retainMetadataLogicalSource(t.Context(), ws)
				if err != nil {
					t.Fatal(err)
				}
				defer base.Release()
				candidate, err := base.Transform(t.Context(), func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
					return metadataAggregateStoredNode{node}, false, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				candidate.stampCommitted(stamp, false, false, true)
				if path == "policy" {
					if err := view.swapResidentPolicy(ws, view.workspaces[ws], stamp, 0, view.metadataResidency.policy[ws], false, false, candidate); err != nil {
						t.Fatal(err)
					}
				} else {
					view.installMetadataLogicalSource(ws, candidate)
				}
			}
			if !view.WorkspaceUnpublished(ws) || !run(t.Context()) || view.WorkspaceUnpublished(ws) {
				t.Fatal("worker did not repair the partial installation")
			}
			coldIncrementalAssertExact(t, f, view, ws, path)
		})
	}
}

func TestBackgroundRepairCoverage(t *testing.T) {
	for _, path := range []string{"logical", "policy", "repair"} {
		t.Run(path, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			r := view.metadataResidency
			repair := path == "repair"
			r.requireCoverage = repair
			wakes := 0
			view.SetSaveCatchUpSink(func(string) { wakes++ }, nil)
			writerPeerChange(t, f, ws, 1)
			stamp, err := readMetadataStamp(t.Context(), f.db, ws)
			if err != nil {
				t.Fatal(err)
			}
			if repair {
				view.markUnpublished(ws)
			}
			before, _ := r.unpublished.Load(ws)
			candidate, err := r.logical[ws].Transform(t.Context(), func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
				return metadataAggregateStoredNode{node}, false, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			candidate.stampCommitted(stamp, false, false, true)
			if path == "logical" {
				view.installMetadataLogicalSource(ws, candidate)
			} else if err := view.swapResidentPolicy(ws, view.workspaces[ws], stamp, 0, r.policy[ws], false, repair, candidate); err != nil {
				t.Fatal(err)
			}
			if r.logical[ws] != candidate || candidate.Stamp().revision >= 0 {
				t.Fatal("expected an uncertified installation")
			}
			if after, _ := r.unpublished.Load(ws); after != before || view.WorkspaceNeedsRefresh(ws) != repair {
				t.Fatal("partial installation generated a new repair")
			}
			if repair {
				if wakes != 1 {
					t.Fatalf("wakes before retry %d", wakes)
				}
				if !view.TrySaveCatchUp(t.Context(), ws) || view.WorkspaceUnpublished(ws) || wakes != 1 {
					t.Fatalf("repair wakes %d", wakes)
				}
				coldIncrementalAssertExact(t, f, view, ws, "after partial snapshot")
			} else if wakes != 0 {
				t.Fatalf("unexpected wakes %d", wakes)
			}
		})
	}
}

func removeRepairWorkspace(t *testing.T, f scaleFixture, ws string) {
	t.Helper()
	peer := coldIncrementalReloadedView(t, f, ws)
	if err := peer.removeWorkspaceFromCatalog(t.Context(), WorkspacePurgeTarget{Key: ws, ID: f.data.Workspace.ID}, map[string]int64{}); err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundRepairMissingWorkspace(t *testing.T) {
	for _, path := range []string{"reader", "worker"} {
		t.Run(path, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			view.markUnpublished(ws)
			removeRepairWorkspace(t, f, ws)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if query == "SELECT "+metadataStampColumns+" FROM workspace_states WHERE workspace_key=?" {
					if view.writeMu.TryLock() {
						view.writeMu.Unlock()
					} else {
						cancel()
					}
				}
			})
			if path == "worker" {
				if view.TrySaveCatchUp(ctx, ws) {
					t.Fatal("worker accepted a failed confirmation")
				}
			} else if err := view.RefreshUnpublishedWorkspace(ctx, ws); !errors.Is(err, context.Canceled) {
				t.Fatalf("confirmation returned %v", err)
			}
			if ctx.Err() == nil || !view.WorkspaceUnpublished(ws) || !view.InstalledWorkspaceForTesting(ws) {
				t.Fatal("failed confirmation must retain the copy and its mark")
			}
			if path == "worker" {
				if !view.TrySaveCatchUp(t.Context(), ws) {
					t.Fatal("worker did not confirm removal")
				}
			} else if err := view.RefreshUnpublishedWorkspace(t.Context(), ws); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("removed workspace returned %v", err)
			}
			if view.WorkspaceUnpublished(ws) || view.InstalledWorkspaceForTesting(ws) || view.HasWorkspace(ws) || view.DefaultWorkspaceKey() == ws {
				t.Fatal("removed workspace still present")
			}
		})
	}
}

func TestBackgroundRepairCatalogRemoval(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	r := view.metadataResidency
	view.markUnpublished(ws)
	r.documentDisplay = map[string]*documentDisplayMemo{ws: {}}
	r.journalRepairFailed.Store(ws, time.Now())
	removeRepairWorkspace(t, f, ws)
	if err := view.ReloadAllWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, failed := r.journalRepairFailed.Load(ws)
	_, display := r.documentDisplay[ws]
	if failed || display || view.WorkspaceUnpublished(ws) || view.HasWorkspace(ws) {
		t.Fatalf("removed workspace retained state, failed %t, display %t", failed, display)
	}
}

func TestBackgroundRepairFirstLoad(t *testing.T) {
	for _, path := range []string{"settled", "missed", "removed"} {
		t.Run(path, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			view.writeMu.Lock()
			view.dropResidentWorkspace(ws)
			view.writeMu.Unlock()
			if path == "removed" {
				removeRepairWorkspace(t, f, ws)
			}
			wakes := 0
			view.SetSaveCatchUpSink(func(key string) {
				if key != ws {
					t.Errorf("unexpected wake for %q", key)
				}
				wakes++
			}, nil)
			view.markUnpublished(ws)
			// Commit after the first snapshot has closed, before installation.
			// The retry can install a copy but only settle the original mark.
			hook := func() {
				residentReloadBeforeInstall.Store(nil)
				if path == "missed" {
					writerPeerChange(t, f, ws, 1)
					view.markUnpublished(ws)
				}
				if wakes != 0 {
					t.Error("worker requested before the first installation")
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			err := view.RefreshUnpublishedWorkspace(t.Context(), ws)
			if path == "removed" {
				if !errors.Is(err, sql.ErrNoRows) || wakes != 0 || view.WorkspaceUnpublished(ws) {
					t.Fatalf("removed workspace: wakes %d, err %v", wakes, err)
				}
				return
			}
			if err != nil || !view.InstalledWorkspaceForTesting(ws) {
				t.Fatalf("first installation: %v", err)
			}
			if path == "missed" {
				if wakes != 1 || !view.SaveCatchUpPending(ws) || !view.TrySaveCatchUp(t.Context(), ws) {
					t.Fatalf("later commit: wakes %d, expected one successful repair", wakes)
				}
			} else if wakes != 0 {
				t.Fatalf("refresh requested %d extra repairs", wakes)
			}
			if view.WorkspaceUnpublished(ws) {
				t.Fatal("mark still pending")
			}
			coldIncrementalAssertExact(t, f, view, ws, path)
		})
	}
}
