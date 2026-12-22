package store

import (
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestPointDocumentRestoreJournalBaseline(t *testing.T) {
	peer, view, workspace := pointRestoreFixture(t)
	ctx := t.Context()
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	owner := &ResourceRead{store: view, source: source}
	defer owner.Close()
	state := source.fenceState.Load()
	if state == nil || state.journal == nil {
		t.Fatal("missing original journal snapshot")
	}
	renameDeletePeerKey(t, peer, workspace, "new display name")
	tx := beginFenceTx(t, view)
	defer tx.Rollback()
	stamp, err := readMetadataStampWithCoverage(ctx, tx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	a := newSmallRecordAttempt(view, tx, owner, workspace, stamp, source)
	f := documentDeleteFence{key: RecordKey{"trash", restorePeerEntryID}, stamp: stamp, generation: state.generation}
	if f.epoch, err = a.authorizationEpoch(ctx, ""); err != nil {
		t.Fatal(err)
	}
	check := func(label string, want bool) {
		t.Helper()
		if err := f.readJournalStart(ctx, tx); err != nil {
			t.Fatal(err)
		}
		ok, err := f.canReuseDeleteInputs(ctx, a)
		if err != nil || ok != want {
			t.Fatalf("%s reuse=%t want=%t err=%v", label, ok, want, err)
		}
	}
	check("rename", true)
	f.epoch.Int64++
	check("authorization changed", false)
	f.epoch.Int64--
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	pending := idgen.New("rj")
	exec("INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,?,?,?,?)", pending, stamp.workspaceID, nil, "0", []byte("{}"), formatStoredTime(time.Now()))
	check("pending commit", false)
	exec("DELETE FROM record_journal WHERE id=?", pending)
	check("settled", true)
	// A replacement under the same trash ID must invalidate reuse even if
	// the other journal evidence appears complete.
	exec("UPDATE record_versions SET version=version+1 WHERE workspace_key=? AND field='trash' AND record_key=?", workspace, restorePeerEntryID)
	check("trash version changed", false)
}
