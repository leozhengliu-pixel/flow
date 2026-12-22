package store

import (
	"testing"
)

func TestFailedCommitRecoveryDoesNotCertifyPolicy(t *testing.T) {
	ctx := t.Context()
	peer, view, ws := coldIncrementalFixture(t)
	// The caller has derived a private image when a peer changes another row.
	before, _, _ := view.residentStamp(ws)
	native := scaleColdTeamNative(t, view, ws)
	candidate, err := captureMetadataLogicalSource(ctx, collectionMetadata(native), before)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if candidate != nil {
			candidate.Release()
		}
	}()
	writerPeerChange(t, peer, ws, 1)
	view.writeMu.Lock()
	func() {
		defer view.writeMu.Unlock()
		tx, err := view.db.BeginTx(ctx, view.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		base, err := readMetadataStamp(ctx, tx, ws)
		if err != nil || !metadataStampPrecedes(before, base) {
			t.Fatalf("peer did not advance: %v", err)
		}
		stageDiscussionRows(t, peer, tx)
		pub, err := view.prepareLegacyResidentPublication(ctx, tx, ws, candidate, base, false, false)
		if err != nil {
			t.Fatal(err)
		}
		candidate = nil
		defer pub.Close()
		if !pub.publication.reload {
			t.Fatal("missed peer did not require recovery")
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		// Only recovery is cancelled. SQL is committed and Install must not
		// invite callback replay by returning a retriable write error.
		previous := view.lifecycle
		view.lifecycle = cancelledContext(t)
		defer func() { view.lifecycle = previous }()
		if err := pub.Install(); err != nil {
			t.Fatal(err)
		}
	}()
	current, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	final, err := readMetadataStamp(ctx, view.db, ws)
	if err != nil || !current.behind.Load() || current.committedStamp() != final || current.Stamp().revision >= 0 {
		t.Fatalf("expected an uncertified committed source: %v", err)
	}
	policy, _, ok := view.residentStamp(ws)
	state, err := view.WorkspacePeerState(ctx, ws)
	if err != nil || !ok || state.Current || policy == final {
		t.Fatalf("stale policy certified as current=%v stamp=%v err=%v", state.Current, policy == final, err)
	}
	if err := view.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	state, err = view.WorkspacePeerState(ctx, ws)
	if err != nil || !state.Current {
		t.Fatalf("recovery failed to certify the current generation: %v", err)
	}
	coldIncrementalAssertExact(t, peer, view, ws, "recovery after commit")
}
