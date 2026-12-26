package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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
			statements := 0
			run(WithSQLStatementObserver(t.Context(), func(string) { statements++ }))
			if statements != 0 || f.view.SaveCatchUpPending(f.ws) || !f.view.WorkspaceNeedsRefresh(f.ws) {
				t.Fatal("only a reader can settle an unknown outcome")
			}
			if err := f.view.RefreshUnpublishedWorkspace(t.Context(), f.ws); err != nil || f.view.WorkspaceUnpublished(f.ws) {
				t.Fatal("reader did not settle both writes", err)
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
					if err := view.swapResidentPolicy(ws, view.workspaces[ws], stamp, 0, view.metadataResidency.policy[ws], false, false, nil, candidate); err != nil {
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
	for _, path := range []string{"logical", "policy", "repair", "peer logical", "peer policy"} {
		t.Run(path, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			r := view.metadataResidency
			repair := path == "repair"
			peer := path == "peer logical" || path == "peer policy"
			r.requireCoverage = repair || peer
			wakes := 0
			view.SetSaveCatchUpSink(func(string) { wakes++ }, func() bool { return peer })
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
			if path == "logical" || path == "peer logical" {
				view.installMetadataLogicalSource(ws, candidate)
			} else if err := view.swapResidentPolicy(ws, view.workspaces[ws], stamp, 0, r.policy[ws], false, repair, nil, candidate); err != nil {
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
				if !view.writeMu.TryLock() {
					t.Error("SQL under the install lock")
				} else {
					view.writeMu.Unlock()
				}
				if query == metadataStampSelectForTest(view.db) {
					cancel()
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

// A writer can commit just before the removal and mark its missed installation
// while the catalog is being replaced. No later write or reader has to come.
func TestBackgroundRepairMarkDuringCatalogRemoval(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	removeRepairWorkspace(t, f, ws)
	err := view.loadResidentWorkspaces(t.Context(), func(ctx context.Context) error {
		if !view.InstalledWorkspaceForTesting(ws) {
			t.Error("the copy is gone already")
		}
		view.markUnpublished(ws)
		return view.writeMu.LockContext(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
	view.workerOwner().workers.Wait()
	if view.WorkspaceUnpublished(ws) || view.InstalledWorkspaceForTesting(ws) {
		t.Fatal("the removed workspace is still marked")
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

func TestBackgroundRepairCatalogSnapshot(t *testing.T) {
	for _, mode := range []string{"first", "replaced", "replaced old mark", "removed"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			r := view.metadataResidency
			replaced := mode == "replaced" || mode == "replaced old mark"
			if replaced {
				// Model an old identity under the same key at catalog admission.
				old := r.logical[ws]
				stamp := old.Stamp()
				stamp.workspaceID = "previous"
				old.stampCommitted(stamp, true, false, true)
				r.stamps[ws] = stamp
			} else {
				view.writeMu.Lock()
				view.dropResidentWorkspace(ws)
				view.writeMu.Unlock()
			}
			view.markUnpublished(ws)
			// Complete any initial absence check while the row still exists.
			view.workerOwner().workers.Wait()
			var failure time.Time
			if replaced {
				r.journalRepairFailed.Store(ws, time.Now().Add(-time.Minute))
			}
			if mode == "removed" {
				r.documentDisplay = map[string]*documentDisplayMemo{ws: {}}
				r.journalRepairFailed.Store(ws, time.Now())
				removeRepairWorkspace(t, f, ws)
			}
			wakes := 0
			view.SetSaveCatchUpSink(func(key string) {
				if key == ws {
					wakes++
				}
			}, nil)
			err := view.loadResidentWorkspaces(t.Context(), func(ctx context.Context) error {
				if replaced {
					// A reader recorded a repair failure after the scan.
					failure = time.Now()
					r.journalRepairFailed.Store(ws, failure)
				}
				if mode != "removed" && mode != "replaced old mark" {
					writerPeerChange(t, f, ws, 1)
					view.markUnpublished(ws)
					wakes = 0
				}
				return view.writeMu.LockContext(ctx)
			})
			if err != nil {
				t.Fatal(err)
			}
			if replaced {
				if got, ok := r.journalRepairFailed.Load(ws); !ok || got != failure {
					t.Error("catalog replacement lost the reader's repair pause")
				}
			}
			if mode == "replaced old mark" {
				if view.WorkspaceUnpublished(ws) {
					t.Fatal("previous owner's mark still present")
				}
				return
			}
			if mode == "removed" {
				if _, ok := r.journalRepairFailed.Load(ws); ok || r.documentDisplay[ws] != nil || view.WorkspaceUnpublished(ws) {
					t.Fatal("removed key retained a memo without a resident source")
				}
				return
			}
			if !view.SaveCatchUpPending(ws) || wakes != 1 || view.InstalledWorkspaceCurrent(t.Context(), ws) {
				t.Fatalf("expected a pending newer write and one catalog wake, got %d", wakes)
			}
			if !view.TrySaveCatchUp(t.Context(), ws) || view.WorkspaceUnpublished(ws) {
				t.Fatal("repair did not settle the new copy")
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}

func TestBackgroundRepairBusyInstall(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	writerPeerChange(t, f, ws, 1)
	view.markUnpublished(ws)
	want, err := readMetadataStamp(t.Context(), f.db, ws)
	if err != nil {
		t.Fatal(err)
	}
	var unlock func()
	hook := func() { unlock = view.HoldWriteLockForTesting(); t.Cleanup(unlock) }
	defer residentReloadBeforeInstall.Store(residentReloadBeforeInstall.Swap(&hook))
	var trace WorkspaceReloadTrace
	done := view.TrySaveCatchUp(WithWorkspaceReloadTrace(t.Context(), &trace), ws)
	residentReloadBeforeInstall.Store(nil)
	if unlock == nil {
		t.Fatal("no prepared installation")
	}
	unlock()
	base, ok := knownColdPublication(coldLabelCacheKey{view.metadataResidency, ws})
	if !ok {
		t.Fatal("lost directory")
	}
	defer base.source.Release()
	if done || !trace.RepairAdvanced || !base.buildOnly || base.state.stamp != want || view.InstalledWorkspaceCurrent(t.Context(), ws) || !view.SaveCatchUpPending(ws) {
		t.Fatal("the completed snapshot must advance only the private directory")
	}
	ctx := WithSQLStatementObserver(t.Context(), func(string) {
		q := &view.writeMu.local
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.held {
			t.Error("repair ran SQL under write lock")
		}
	})
	if !view.TrySaveCatchUp(ctx, ws) || view.WorkspaceUnpublished(ws) {
		t.Fatal("next attempt did not install")
	}
	coldIncrementalAssertExact(t, f, view, ws, "busy install")
}

func TestBackgroundRepairNeedsReader(t *testing.T) {
	for _, mode := range []string{"disabled", "gap", "generation", "directory"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			writerPeerChange(t, f, ws, 1)
			switch mode {
			case "disabled":
				defer coldIncrementalDisabled.Store(coldIncrementalDisabled.Swap(true))
			case "gap":
				if _, err := f.ScheduleRecordJournalResync(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				view.startupLock, view.startupLockTimeout = f.startupLock, f.startupLockTimeout
			case "generation":
				// Model a directory retained from an earlier generation.
				view.metadataResidency.logical[ws].fenceState.Load().generation = "previous"
			case "directory":
				forgetColdPublications(view.metadataResidency, ws)
			}
			view.markUnpublished(ws)
			if view.TrySaveCatchUp(t.Context(), ws) || view.SaveCatchUpPending(ws) || !view.WorkspaceNeedsRefresh(ws) {
				t.Fatal("expected a required reader refresh with no worker pending")
			}
			view.TrySaveCatchUp(WithSQLStatementObserver(t.Context(), func(string) { t.Error("idle worker ran SQL") }), ws)
			if err := view.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil || view.WorkspaceUnpublished(ws) {
				t.Fatal("reader failed to settle", err)
			}
			coldIncrementalAssertExact(t, f, view, ws, mode)
		})
	}
}

func TestBackgroundRepairRemovalRace(t *testing.T) {
	for _, peer := range []bool{false, true} {
		for _, recreate := range []bool{false, true} {
			t.Run(fmt.Sprintf("peer=%t/recreate=%t", peer, recreate), func(t *testing.T) {
				f := journalScaleDatabase(t)
				ctx := ContextWithActor(t.Context(), f.data.Viewer)
				ws := idgen.New("removed-")
				old, err := f.CreateWorkspace(ctx, "Old", ws, "us")
				if err != nil {
					t.Fatal(err)
				}
				view := coldIncrementalReloadedView(t, f, ws)
				view.SetSaveCatchUpSink(func(string) {}, func() bool { return peer })
				view.markUnpublished(ws)
				if err := f.DeleteWorkspace(ctx, ws); err != nil {
					t.Fatal(err)
				}
				if peer {
					ctx = WithPeerInstall(ctx)
				}
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				observed := false
				var release func()
				newID := ""
				probe := WithSQLStatementObserver(ctx, func(q string) {
					if observed || q != metadataStampSelectForTest(view.db) {
						return
					}
					observed = true
					if err := view.writeMu.LockInstall(WithPeerInstall(ctx), reloadInstallKey{workspace: f.data.Workspace.URLKey}); err != nil {
						t.Fatal(err)
					}
					if !recreate {
						view.writeMu.Unlock()
					} else {
						release = sync.OnceFunc(view.writeMu.Unlock)
						t.Cleanup(release)
						data, err := f.CreateWorkspace(ctx, "New", ws, "us")
						if err != nil {
							t.Fatal(err)
						}
						newID = data.Workspace.ID
						t.Cleanup(func() {
							if err := f.DeleteWorkspace(context.Background(), ws); err != nil {
								t.Error(err)
							}
						})
					}
				})
				err = view.RefreshUnpublishedWorkspace(probe, ws)
				if release != nil {
					release()
				}
				if !observed || view.WorkspaceUnpublished(ws) {
					t.Fatalf("confirmation did not settle: %v", err)
				}
				if recreate {
					data, ok := view.BootstrapFor(ws)
					if err != nil || !ok || data.Workspace.ID != newID || newID == old.Workspace.ID {
						t.Fatalf("replacement not served: %v", err)
					}
				} else if !errors.Is(err, sql.ErrNoRows) || view.InstalledWorkspaceForTesting(ws) {
					t.Fatalf("deleted workspace: %v", err)
				}
			})
		}
	}
}

func TestBackgroundRepairLateSave(t *testing.T) {
	f := newKeptIndexFixture(t)
	view, ws := f.view, f.ws
	ctx := t.Context()
	var removed bool
	var sequence uint64
	old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
		if removed || tx.metadataCommitStamps[ws] == nil || tx.context().Value(pausedCommitKey{}) == nil {
			return
		}
		removed = true
		// Complete catalog removal after SQL commit and before the editor
		// tries to publish its candidate on the same server.
		target := WorkspacePurgeTarget{Key: ws, ID: f.data.Workspace.ID}
		if err := view.removeWorkspaceFromCatalog(ctx, target, map[string]int64{}); err != nil {
			t.Fatal(err)
		}
		if view.InstalledWorkspaceForTesting(ws) || view.WorkspaceUnpublished(ws) {
			t.Fatal("catalog removal did not retire the copy")
		}
		sequence = view.metadataResidency.markSequence
	}})
	defer f.db.commitHooks.Store(old)
	f.save(t, context.WithValue(ctx, pausedCommitKey{}, true), view, "ci-doc-2", false)
	f.db.commitHooks.Store(old)
	if !removed || view.metadataResidency.markSequence <= sequence {
		t.Fatal("expected a missed editor publication after removal")
	}
	// This fixture has no credential workers or peer refresh.
	view.workerOwner().workers.Wait()
	if view.WorkspaceUnpublished(ws) || view.HasWorkspace(ws) {
		t.Fatal("late save retained a removed workspace")
	}
}

func TestBackgroundRepairNumbering(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	before, first, ok := view.residentStamp(ws)
	if !ok || !view.InstalledWorkspaceCurrent(ctx, ws) {
		t.Fatal("expected an installed journal boundary")
	}
	tx := projectFixtureTx(t, f)
	if err := writeContentRecord(ctx, tx, ws, "comment", "issue", domain.Comment{ID: "repair-comment", Body: "edit"}); err != nil {
		t.Fatal(err)
	}
	old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) { tx.sequencing = nil }})
	defer f.db.commitHooks.Store(old)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.db.commitHooks.Store(old)
	if f.dialect != "sqlite" {
		pending, err := view.WorkspacePeerState(ctx, ws)
		if err != nil || !pending.Pending || pending.Head != first || pending.MetadataRevision != before.revision ||
			view.InstalledWorkspaceCurrent(ctx, ws) {
			t.Fatalf("pending comment: %+v, err=%v", pending, err)
		}
		if err := f.db.sequenceWorkspaceEvents(ctx, before.workspaceID, nil); err != nil {
			t.Fatal(err)
		}
	}
	numbered, err := view.WorkspacePeerState(ctx, ws)
	if err != nil || numbered.Pending || numbered.Head <= first || numbered.WorkspaceID != before.workspaceID ||
		numbered.MetadataRevision != before.revision || !numbered.Current {
		t.Fatalf("expected only a journal advance: %+v, err=%v", numbered, err)
	}
	// A matching metadata revision can settle a save. Only a snapshot
	// covering the numbered comment can certify the new journal head.
	view.markUnpublished(ws)
	var trace WorkspaceReloadTrace
	if !view.TrySaveCatchUp(WithWorkspaceReloadTrace(ctx, &trace), ws) || view.WorkspaceUnpublished(ws) ||
		trace.FullAttempts != 0 || view.InstalledWorkspaceCurrent(ctx, ws) {
		t.Fatalf("unexpected coverage after a journal-only change: %+v", trace)
	}
	writerPeerChange(t, f, ws, 1)
	view.markUnpublished(ws)
	if !view.TrySaveCatchUp(ctx, ws) || view.WorkspaceUnpublished(ws) || !view.InstalledWorkspaceCurrent(ctx, ws) {
		t.Fatal("the next installed snapshot did not cover the numbered comment")
	}
}
