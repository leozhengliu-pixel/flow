package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestPeerInstallLastBuildOffLock(t *testing.T) {
	testLastBuildOffLock(t, true)
}

func TestOrdinaryLastBuildOffLock(t *testing.T) {
	testLastBuildOffLock(t, false)
}

func testLastBuildOffLock(t *testing.T, peerInstall bool) {
	modes := []string{"stable", "conflict", "cancel", "full-stable", "full-conflict", "full-cancel", "generation"}
	if peerInstall {
		modes = append(modes, "key-new-conflict", "key-move-conflict", "key-clear-conflict")
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			peer, view, ws := coldIncrementalFixture(t)
			start, head, _ := view.residentStamp(ws)
			full := strings.HasPrefix(mode, "full-")
			if full {
				forgetColdPublications(view.metadataResidency, ws)
			}
			change := func(n int) {
				t.Helper()
				raw := fmt.Appendf(nil, `{"id":"ci-key-1","name":"Peer %d","prefix":"flw_1","scopes":["read"],"teamIds":[]}`, n)
				if _, err := peer.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-1'", raw, ws); err != nil {
					t.Fatal(err)
				}
			}
			change(0)
			if mode == "key-move-conflict" || mode == "key-clear-conflict" {
				view.markSaveUnpublished(ws, start.workspaceID, false)
			}
			var newest *unpublishedWrite
			if mode == "generation" {
				var initial string
				if err := peer.db.QueryRowContext(t.Context(), "SELECT generation FROM record_journal_mode WHERE id=1").Scan(&initial); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := peer.db.ExecContext(t.Context(), "UPDATE record_journal_mode SET generation=? WHERE id=1", initial); err != nil {
						t.Fatal(err)
					}
				}()
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var scans, locked, builds int
			hook := func() {
				builds++
				if !view.writeMu.TryLock() {
					t.Fatal("prepared while holding the local write lock")
				}
				view.writeMu.Unlock()
				if builds <= 2 || strings.HasSuffix(mode, "conflict") && builds == 3 {
					change(builds)
					if builds == 3 && strings.HasPrefix(mode, "key-") {
						if mode == "key-clear-conflict" {
							view.metadataResidency.unpublished.Delete(ws)
						} else {
							view.markSaveUnpublished(ws, start.workspaceID, false)
							newest = view.metadataResidency.pending(ws)
							if !newest.optional() {
								t.Fatal("expected optional activity")
							}
						}
					}
				} else if strings.HasSuffix(mode, "cancel") {
					cancel()
				} else if mode == "generation" {
					if _, err := peer.db.ExecContext(t.Context(), "UPDATE record_journal_mode SET generation='rjg-third-race' WHERE id=1"); err != nil {
						t.Fatal(err)
					}
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			ctx = WithSQLStatementObserver(ctx, func(query string) {
				if !strings.Contains(query, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
					return
				}
				scans++
				if !view.writeMu.TryLock() {
					locked++
					return
				}
				view.writeMu.Unlock()
			})
			var trace WorkspaceReloadTrace
			if peerInstall {
				ctx = WithPeerInstall(ctx)
			}
			err := view.ReloadWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws)
			residentReloadBeforeInstall.Store(nil)
			t.Logf("builds=%d scans=%d locked=%d deltas=%d full=%d err=%v", builds, scans, locked, trace.DeltaAttempts, trace.FullAttempts, err)
			if builds != 3 || locked != 0 || trace.LockedReload != 0 {
				t.Fatal("last attempt must prepare off lock")
			}
			if !full && (scans != 3 || trace.FullAttempts != 0 || trace.DeltaAttempts != 3) {
				t.Fatal("unexpected incremental work")
			}
			if full && (trace.DeltaAttempts != 0 || trace.FullAttempts < 2 || trace.FullAttempts > 3) {
				t.Fatal("last attempt must prepare off lock")
			}
			if strings.HasSuffix(mode, "stable") {
				if err != nil {
					t.Fatal(err)
				}
				coldIncrementalAssertExact(t, peer, view, ws, "last optimistic attempt")
				return
			}
			if peerInstall && strings.HasSuffix(mode, "conflict") {
				// The last build keeps its progress at the revision it read,
				// and is not taken for current.
				if err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(mode, "key-") && view.metadataResidency.pending(ws) != newest {
					t.Fatal("install changed the newer activity mark")
				}
				state, err := view.WorkspacePeerState(t.Context(), ws)
				if now, _, _ := view.residentStamp(ws); err != nil || state.Current || !metadataStampPrecedes(start, now) || now.revision >= state.MetadataRevision {
					t.Fatalf("installed %+v from %+v, SQL %+v: %v", now, start, state, err)
				}
				if err := view.ReloadWorkspace(WithPeerInstall(t.Context()), ws); err != nil {
					t.Fatal(err)
				}
				coldIncrementalAssertExact(t, peer, view, ws, "refresh after the last build")
				return
			}
			if (strings.HasSuffix(mode, "conflict") || mode == "generation") && !errors.Is(err, errResidentReloadRace) || strings.HasSuffix(mode, "cancel") && !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected result: %v", err)
			}
			if now, applied, _ := view.residentStamp(ws); now != start || applied != head {
				t.Fatal("failed reload advanced the local generation")
			}
			if !peerInstall && !strings.HasSuffix(mode, "cancel") && (!errors.Is(err, ErrConcurrentWrite) || !errors.Is(err, ErrDatabaseWriteBusy)) {
				t.Fatalf("ordinary conflict not retryable: %v", err)
			}
			if mode == "generation" {
				return
			}
			if err := view.ReloadWorkspace(WithPeerInstall(t.Context()), ws); err != nil {
				t.Fatal(err)
			}
			coldIncrementalAssertExact(t, peer, view, ws, "recovery after rejected install")
		})
	}
}

// appendCommentEvent advances only the journal. Project, label and team
// events also move the metadata revision (hotCacheTouch).
func appendCommentEvent(t *testing.T, f scaleFixture, tx *sqlTx) {
	t.Helper()
	if _, err := insertDomainEvent(t.Context(), tx, domainEventRow{ID: idgen.New("comment-event-"), Type: "comment.created",
		WorkspaceKey: f.data.Workspace.URLKey, WorkspaceID: f.data.Workspace.ID, AggregateID: "journal-comment",
		Payload: []byte("{}"), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Error(err)
	}
}

// A comment or an event advances the journal without changing the metadata
// revision. A full reload of an image already at that revision must finish.
func TestFullReloadAdvancesJournalAtSameRevision(t *testing.T) {
	for _, mode := range []string{"ordinary", "peer"} {
		t.Run(mode, func(t *testing.T) {
			peer, view, ws := coldIncrementalFixture(t)
			start, applied, _ := view.residentStamp(ws)
			tx, err := peer.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			appendCommentEvent(t, peer, tx)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			head := scaleHead(t, peer)
			if stamp, err := readMetadataStamp(t.Context(), peer.db, ws); err != nil || stamp != start || head == strconv.FormatInt(applied, 10) {
				t.Fatalf("the event must advance only the journal: %v", err)
			}
			// Without a derivable publication the reload reads the full image.
			forgetColdPublications(view.metadataResidency, ws)
			ctx := t.Context()
			if mode == "peer" {
				ctx = WithPeerInstall(ctx)
			}
			var trace WorkspaceReloadTrace
			if err := view.ReloadWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws); err != nil {
				t.Fatalf("reload of a current image failed after %d full builds: %v", trace.FullAttempts, err)
			}
			if stamp, applied, _ := view.residentStamp(ws); stamp != start || strconv.FormatInt(applied, 10) != head || trace.FullAttempts != 1 {
				t.Fatalf("applied %d after %d full builds, want head %s after one", applied, trace.FullAttempts, head)
			}
			coldIncrementalAssertExact(t, peer, view, ws, "journal-only reload")
		})
	}
}

// Comments can keep arriving while a full reload builds its image. They do
// not change the image, so the first build must be installed at the journal
// head it read. A metadata change in the same window still needs a rebuild.
func TestFullReloadInstallsWhileJournalAdvances(t *testing.T) {
	for _, mode := range []string{"ordinary", "peer"} {
		t.Run(mode, func(t *testing.T) {
			peer, view, ws := coldIncrementalFixture(t)
			start, _, _ := view.residentStamp(ws)
			appendEvent := func() {
				tx, err := peer.db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer tx.Rollback()
				appendCommentEvent(t, peer, tx)
				if err := tx.Commit(); err != nil {
					t.Error(err)
				}
			}
			ctx := t.Context()
			if mode == "peer" {
				ctx = WithPeerInstall(ctx)
			}
			reload := func(hook func()) (WorkspaceReloadTrace, string) {
				t.Helper()
				appendEvent()
				read := scaleHead(t, peer)
				forgetColdPublications(view.metadataResidency, ws)
				old := residentReloadBeforeInstall.Swap(&hook)
				defer residentReloadBeforeInstall.Store(old)
				var trace WorkspaceReloadTrace
				if err := view.ReloadWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws); err != nil {
					t.Fatalf("reload failed after %d full builds: %v", trace.FullAttempts, err)
				}
				return trace, read
			}
			trace, read := reload(appendEvent)
			if stamp, applied, _ := view.residentStamp(ws); stamp != start || strconv.FormatInt(applied, 10) != read || trace.FullAttempts != 1 {
				t.Fatalf("applied %d after %d full builds, want the head it read, %s, after one", applied, trace.FullAttempts, read)
			}
			if scaleHead(t, peer) == read {
				t.Fatal("no event arrived during the build")
			}
			// The copy does not claim the records after that head. A refresh
			// at the same revision keeps it, and one after a metadata change
			// behind the unread event brings that change in.
			if err := view.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
			if stamp, applied, _ := view.residentStamp(ws); stamp != start || strconv.FormatInt(applied, 10) != read && strconv.FormatInt(applied, 10) != scaleHead(t, peer) {
				t.Fatalf("a refresh without a metadata change installed %+v at %d", stamp, applied)
			}
			tx := beginFenceTx(t, peer.SQLiteStore)
			journalScalePut(t, tx, ws, "workspaceSettings", "requireTwoFactor", true)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := view.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
			coldIncrementalAssertExact(t, peer, view, ws, "change behind the unread event")
			start, _, _ = view.residentStamp(ws)

			changed := false
			reload(func() {
				appendEvent()
				if !changed {
					changed = true
					tx := beginFenceTx(t, peer.SQLiteStore)
					journalScalePut(t, tx, ws, "workspaceSettings", "requireTwoFactor", false)
					if err := tx.Commit(); err != nil {
						t.Error(err)
					}
				}
			})
			if stamp, _, _ := view.residentStamp(ws); stamp == start {
				t.Fatal("installed an image older than the committed metadata")
			}
			coldIncrementalAssertExact(t, peer, view, ws, "reload during metadata and journal writes")
		})
	}
}

func TestSubscriptionGapLastBuild(t *testing.T) {
	for _, mode := range []string{"delta", "full", "key before", "key after", "later gap", "local write", "local before", "full-local after", "failed repair", "failed repair merged", "delta rebuild", "local access", "unknown before", "unknown after", "access", "exact", "full-exact"} {
		t.Run(mode, func(t *testing.T) {
			peer, view, ws := coldIncrementalFixture(t)
			exact := strings.HasSuffix(mode, "exact")
			if strings.HasPrefix(mode, "full") {
				forgetColdPublications(view.metadataResidency, ws)
			}
			change := func(n int) {
				raw := fmt.Appendf(nil, `{"id":"ci-view-0","name":"Peer %d","resource":"issues","scope":"workspace"}`, n)
				if _, err := peer.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='savedViews' AND record_key='ci-view-0'", raw, ws); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(mode, "failed repair") {
				view.markUnpublished(ws)
				forgetColdPublications(view.metadataResidency, ws)
				if view.TrySaveCatchUp(t.Context(), ws) || view.SaveCatchUpPending(ws) {
					t.Fatal("expected suspended repair")
				}
			}
			change(0)
			if mode == "local before" || mode == "local access" || mode == "local write" {
				view.markUnpublished(ws)
			}
			if mode == "unknown before" {
				view.markSaveUnpublished(ws, "", true)
			}
			if mode == "key before" {
				view.markSaveUnpublished(ws, peer.data.Workspace.ID, false)
			}
			view.MarkSubscriptionGap()
			if mode == "full-local after" {
				view.recordMiss(ws, "", true, false)
			}
			if mode == "unknown after" {
				view.markSaveUnpublished(ws, "", true)
			}
			if mode == "key after" {
				view.markSaveUnpublished(ws, peer.data.Workspace.ID, false)
			}
			first, err := view.WorkspacePeerState(t.Context(), ws)
			if err != nil || first.Current {
				t.Fatalf("before reload: %+v %v", first, err)
			}
			builds := 0
			hook := func() {
				builds++
				if exact && builds == 3 {
					return
				}
				change(builds)
				if mode == "local write" && builds == 3 {
					view.markUnpublished(ws)
				}
				if strings.HasSuffix(mode, "access") && builds == 3 || exact && builds == 1 {
					if _, err := peer.db.ExecContext(t.Context(), "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", first.WorkspaceID); err != nil {
						t.Fatal(err)
					}
				}
				if builds == 2 && mode == "delta rebuild" {
					r := view.metadataResidency
					r.mu.Lock()
					r.markUnpublishedLocked(ws, unpublishedWrite{rebuild: true})
					r.mu.Unlock()
				}
				if mode == "later gap" || mode == "failed repair merged" && builds == 2 {
					view.MarkSubscriptionGap()
				}
			}
			residentReloadBeforeInstall.Store(&hook)
			defer residentReloadBeforeInstall.Store(nil)
			err = view.RefreshUnpublishedWorkspace(WithPeerInstall(t.Context()), ws)
			if mode == "later gap" || mode == "delta rebuild" || mode == "local write" || strings.HasSuffix(mode, "access") || strings.HasPrefix(mode, "unknown") {
				if !errors.Is(err, errResidentReloadRace) || !view.WorkspaceNeedsRefresh(ws) {
					t.Fatalf("expected outstanding refresh, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			mixed := mode == "local before" || mode == "full-local after" || strings.HasPrefix(mode, "failed repair")
			now, err := view.WorkspacePeerState(t.Context(), ws)
			if err != nil || builds != 3 || now.Current != exact || exact && first.SameAccess(now) || !exact && !view.WorkspaceCovers(ws, first, now) || view.WorkspaceNeedsRefresh(ws) != mixed || view.SaveCatchUpPending(ws) != mixed {
				t.Fatalf("builds=%d first=%+v now=%+v err=%v", builds, first, now, err)
			}
			if mixed {
				view.MarkSubscriptionGap()
				if !view.WorkspaceNeedsRefresh(ws) {
					t.Fatal("previous progress covered a later gap")
				}
				if err := view.RefreshUnpublishedWorkspace(WithPeerInstall(t.Context()), ws); err != nil || !view.SaveCatchUpPending(ws) || builds != 6 {
					t.Fatalf("second gap builds=%d err=%v", builds, err)
				}
				residentReloadBeforeInstall.Store(nil)
				if err := view.RefreshUnpublishedWorkspace(WithPeerInstall(t.Context()), ws); err != nil || view.WorkspaceUnpublished(ws) {
					t.Fatalf("quiet refresh: %v", err)
				}
			}
		})
	}
}

func TestSubscriptionCatalogSettlement(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	if err := view.RefreshWorkspaceCatalog(ctx); err != nil {
		t.Fatal(err)
	}
	var queries []string
	read := WithSQLStatementObserver(ctx, func(q string) { queries = append(queries, q) })
	if err := view.RefreshWorkspaceCatalog(read); err != nil || len(queries) != 1 || strings.Contains(queries[0], "revision") || strings.Contains(queries[0], "journal") {
		t.Fatalf("idle catalog statements %v, err=%v", queries, err)
	}
	view.MarkSubscriptionGap()
	queries = nil
	if err := view.RefreshWorkspaceCatalog(read); err != nil || view.WorkspaceNeedsRefresh(ws) || len(queries) != 7 || !strings.Contains(queries[0], "workspace_cache_revisions") {
		t.Fatalf("unchanged catalog statements=%d pending=%t err=%v", len(queries), view.WorkspaceNeedsRefresh(ws), err)
	}
	for _, mode := range []string{"during scan", "local", "unknown", "peer"} {
		view.MarkSubscriptionGap()
		switch mode {
		case "local":
			view.markUnpublished(ws)
		case "unknown":
			view.markSaveUnpublished(ws, "", true)
		case "peer":
			writerPeerChange(t, peer, ws, 1)
		}
		scan := WithSQLStatementObserver(ctx, func(string) {
			if mode == "during scan" {
				view.MarkSubscriptionGap()
			}
		})
		if err := view.RefreshWorkspaceCatalog(scan); err != nil || !view.WorkspaceNeedsRefresh(ws) {
			t.Fatalf("%s: %v", mode, err)
		}
		if err := view.RefreshUnpublishedWorkspace(ctx, ws); err != nil || view.WorkspaceUnpublished(ws) {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	renameMetadataRecord(t, ctx, view, ws, "savedViews", "ci-view-4", true)
	if view.metadataResidency.logical[ws].fenceState.Load() != nil || view.WorkspaceUnpublished(ws) {
		t.Fatal("expected a locally installed edit without a journal snapshot")
	}
	view.MarkSubscriptionGap()
	queries = nil
	if err := view.RefreshWorkspaceCatalog(read); err != nil || view.WorkspaceUnpublished(ws) || len(queries) != 7 {
		t.Fatalf("local edit: statements=%d pending=%t err=%v", len(queries), view.WorkspaceUnpublished(ws), err)
	}
}

func TestSubscriptionCatalogUncertain(t *testing.T) {
	for _, mode := range []string{"pending", "dirty", "unnumbered", "queued", "epoch"} {
		t.Run(mode, func(t *testing.T) {
			peer, view, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			id := peer.data.Workspace.ID
			event := idgen.New("catalog-")
			before := view.metadataResidency.logical[ws].Stamp()
			view.MarkSubscriptionGap()
			if err := view.RefreshWorkspaceCatalog(ctx); err != nil || view.WorkspaceNeedsRefresh(ws) {
				t.Fatalf("unchanged catalog must settle the mark: %v", err)
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := peer.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "pending":
				exec("INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES('',?,?)", event, id)
				defer exec("DELETE FROM record_journal_event_pending WHERE event_id=?", event)
			case "dirty":
				exec("INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES('',?,'projects',?,'workspace_metadata_records')", ws, event)
				defer exec("DELETE FROM record_journal_dirty WHERE workspace_key=? AND record_key=?", ws, event)
			case "unnumbered", "queued":
				exec("INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,NULL,'0',?,?)", event, id, []byte("{}"), formatStoredTime(time.Now()))
				defer exec("DELETE FROM record_journal WHERE id=?", event)
				if mode == "queued" {
					exec("INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", id, event, time.Now().UnixMilli())
					defer exec("DELETE FROM domain_event_sequencing WHERE event_id=?", event)
				}
			case "epoch":
				exec("UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", id)
			}
			if got, err := readMetadataStamp(ctx, peer.db, ws); err != nil || got != before {
				t.Fatalf("stamp changed: %v -> %v, err=%v", before, got, err)
			}
			view.MarkSubscriptionGap()
			if err := view.RefreshWorkspaceCatalog(ctx); err != nil || !view.WorkspaceNeedsRefresh(ws) {
				t.Fatalf("catalog must retain the mark: %v", err)
			}
		})
	}
}

func TestFailedRepairResumesAfterProgress(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	ctx := WithPeerInstall(t.Context())
	view.markUnpublished(ws)
	func() {
		defer coldIncrementalDisabled.Store(coldIncrementalDisabled.Swap(true))
		if view.TrySaveCatchUp(ctx, ws) || view.SaveCatchUpPending(ws) {
			t.Fatal("expected reader repair")
		}
	}()
	wakes := 0
	view.SetSaveCatchUpSink(func(string) { wakes++ }, nil)
	builds := 0
	hook := func() { builds++; writerPeerChange(t, peer, ws, builds) }
	old := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(old)
	var progress RefreshProgress
	var trace WorkspaceReloadTrace
	if err := progress.Refresh(WithWorkspaceReloadTrace(ctx, &trace), view, ws); err != nil || trace.FullAttempts != 3 || trace.DeltaAttempts != 0 || builds != 3 || wakes != 1 || !progress.Covers(view, ws) {
		t.Fatalf("builds=%d wakes=%d err=%v", builds, wakes, err)
	}
	residentReloadBeforeInstall.Store(old)
	if !view.SaveCatchUpPending(ws) || !view.TrySaveCatchUp(t.Context(), ws) || view.WorkspaceNeedsRefresh(ws) || progress.Covers(view, ws) {
		t.Fatal("worker did not finish the repair")
	}
	coldIncrementalAssertExact(t, peer, view, ws, "resumed repair")
}

func TestSubscriptionReplacementProgress(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	r := view.metadataResidency
	forgetColdPublications(r, ws)
	// The old owner had a higher revision than its successor.
	r.mu.Lock()
	previous := copyStamp{"previous", r.logical[ws].Stamp().revision + 100}
	r.logical[ws].stampCommitted(previous, true, false, true)
	r.stamps[ws] = previous
	r.mu.Unlock()
	view.markUnpublished(ws)
	view.MarkSubscriptionGap()
	builds := 0
	hook := func() {
		builds++
		raw := fmt.Appendf(nil, `{"id":"ci-view-0","name":"Peer %d","resource":"issues","scope":"workspace"}`, builds)
		if _, err := peer.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='savedViews' AND record_key='ci-view-0'", raw, ws); err != nil {
			t.Fatal(err)
		}
	}
	old := residentReloadBeforeInstall.Swap(&hook)
	defer residentReloadBeforeInstall.Store(old)
	first, err := view.WorkspacePeerState(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := view.ReloadPeerWorkspace(WithPeerInstall(t.Context()), ws); err != nil {
		t.Fatal(err)
	}
	now, err := view.WorkspacePeerState(t.Context(), ws)
	if err != nil || builds != 3 || now.Current || !view.WorkspaceCovers(ws, first, now) {
		t.Fatalf("builds %d, state %+v, err %v", builds, now, err)
	}
	residentReloadBeforeInstall.Store(old)
	if err := view.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil || view.WorkspaceNeedsRefresh(ws) {
		t.Fatalf("quiet refresh: %v", err)
	}
}

func TestRebuildRequiresFullPolicy(t *testing.T) {
	_, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	r := view.metadataResidency
	stamp := r.logical[ws].Stamp()
	check := func(want bool) {
		t.Helper()
		src, err := view.retainInstalledSourceAt(ctx, ws, stamp)
		if src != nil {
			src.Release()
		}
		if err != nil || (src != nil) != want {
			t.Fatalf("installed policy available=%t, want %t, err %v", src != nil, want, err)
		}
	}
	check(true)
	view.markUnpublished(ws)
	func() {
		defer coldIncrementalDisabled.Store(coldIncrementalDisabled.Swap(true))
		if view.TrySaveCatchUp(ctx, ws) {
			t.Fatal("expected failed incremental repair")
		}
	}()
	check(false)
	var trace WorkspaceReloadTrace
	if err := view.RefreshUnpublishedWorkspace(WithWorkspaceReloadTrace(ctx, &trace), ws); err != nil || trace.DeltaAttempts != 0 || trace.FullAttempts != 1 || view.WorkspaceUnpublished(ws) {
		t.Fatalf("expected a complete rebuild at the same revision, trace %+v, err %v", trace, err)
	}
	check(true)
}
