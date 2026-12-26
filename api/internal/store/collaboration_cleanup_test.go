package store

import (
	"strings"
	"testing"
	"time"
)

func TestDocumentDiscardAllowsAdjacentAppend(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL range locks")
	}
	f := newAuthzEpochLockFixture(t)
	ctx, ws := t.Context(), f.workspace
	job := PostCommitJob{ID: ws + "-discard", Workspace: ws, Kind: PostCommitDiscard, Token: "claimed", Subject: "document", IDs: []string{f.document + "-retired"}}
	queue := func(job PostCommitJob) {
		t.Helper()
		if _, err := f.writer.db.ExecContext(ctx, `INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,claim_token,data)
			VALUES(?,?,?,0,?,?)`, job.ID, ws, job.Kind, job.Token, []byte("{}")); err != nil {
			t.Fatal(err)
		}
	}
	queue(job)

	// Append to the live document in the same index gap. Commit its
	// receipt and update between discard's delete and receipt scan.
	id, stamp := ws+"-live", formatStoredTime(time.Now())
	appended := false
	discard := WithSQLStatementObserver(ctx, func(q string) {
		if !strings.HasPrefix(q, "UPDATE document_body_delta_receipts ") {
			return
		}
		peer := f.begin(t, f.waiter)
		defer peer.Rollback()
		if _, err := peer.ExecContext(ctx, `INSERT INTO document_body_delta_receipts
			(update_id,workspace_key,record_id,collaboration_id,actor_id,digest,created_at) VALUES(?,?,?,?,?,?,?)`,
			id, ws, f.document, f.document, f.ownerID, make([]byte, 32), stamp); err != nil {
			t.Fatal(err)
		}
		if _, err := peer.ExecContext(ctx, `INSERT INTO document_collaboration_updates
			(update_id,workspace_key,document_id,client_id,update_data,created_at) VALUES(?,?,?,?,?,?)`,
			id, ws, f.document, "client", []byte("edit"), stamp); err != nil {
			t.Fatalf("append beside discarded generation: %v", err)
		}
		if err := peer.Commit(); err != nil {
			t.Fatal(err)
		}
		appended = true
	})
	if err := f.writer.FinishCollaborationJob(discard, job); err != nil || !appended {
		t.Fatalf("discard: appended=%v err=%v", appended, err)
	}
	// Compaction uses the same transaction options and must respect the receipt.
	compact := PostCommitJob{ID: ws + "-compact", Workspace: ws, Kind: PostCommitCompact, Token: "claimed", Subject: f.document, IDs: []string{id}}
	queue(compact)
	if err := f.writer.FinishCollaborationJob(ctx, compact); err != nil {
		t.Fatal(err)
	}
	updates, err := f.writer.DocumentCollaborationUpdates(ctx, ws, f.document)
	if err != nil || len(updates) != 1 || updates[0].ID != id {
		t.Fatalf("live updates after compaction: count=%d err=%v", len(updates), err)
	}
	var pending int
	if err := f.writer.db.QueryRowContext(ctx, "SELECT pending FROM document_body_delta_receipts WHERE update_id=?", id).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("live receipt: pending=%d err=%v", pending, err)
	}
}
