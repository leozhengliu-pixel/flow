package store

import (
	"encoding/json"
	"errors"
	"fmt"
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

func TestDocumentDiscardBatchesPendingReceipts(t *testing.T) {
	ctx := t.Context()
	for _, repo := range resourceAccessScaleStores(t) {
		ws := repo.data.Workspace.URLKey
		job := PostCommitJob{ID: ws + "-discard", Workspace: ws, Kind: PostCommitDiscard, Token: "claimed", Subject: "document"}
		for i := range 200 {
			id := fmt.Sprintf("%s-doc-%d", ws, i)
			job.IDs = append(job.IDs, id, id+"-generation")
		}
		if _, err := repo.db.ExecContext(ctx, `INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,claim_token,data)
			VALUES(?,?,?,0,?,?)`, job.ID, ws, job.Kind, job.Token, []byte("{}")); err != nil {
			t.Fatal(err)
		}
		live := ws + "-live"
		receipts := []string{job.IDs[0], job.IDs[len(job.IDs)-1], live}
		for i, id := range receipts {
			if _, err := repo.db.ExecContext(ctx, `INSERT INTO document_body_delta_receipts
				(update_id,workspace_key,record_id,collaboration_id,actor_id,digest,created_at,pending) VALUES(?,?,?,?,?,?,?,?)`,
				id, ws, strings.TrimSuffix(id, "-generation"), id, repo.data.Viewer.ID, make([]byte, 32), formatStoredTime(time.Now()), 1+i%2); err != nil {
				t.Fatal(err)
			}
		}
		deletes, updates, beforeUpdate := 0, 0, 0
		discard := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			switch {
			case strings.HasPrefix(q, "DELETE FROM document_collaboration_updates "):
				deletes++
			case strings.HasPrefix(q, "UPDATE document_body_delta_receipts "):
				updates++
				beforeUpdate = deletes
				if len(args) > 401 {
					t.Fatalf("receipt update has %d parameters", len(args))
				}
			}
		})
		if err := repo.FinishCollaborationJob(discard, job); err != nil {
			t.Fatal(err)
		}
		if deletes != len(job.IDs) || updates != 1 || beforeUpdate != deletes {
			t.Errorf("got %d deletes and %d receipt updates, want one update after all %d deletes", deletes, updates, len(job.IDs))
		}
		for i, want := range []int{0, 0, 1} {
			var pending int
			if err := repo.db.QueryRowContext(ctx, "SELECT pending FROM document_body_delta_receipts WHERE update_id=?", receipts[i]).Scan(&pending); err != nil || pending != want {
				t.Errorf("receipt %s: pending=%d, want %d, err=%v", receipts[i], pending, want, err)
			}
		}
	}
}

func TestDocumentDiscardLegacyReceipts(t *testing.T) {
	ctx := t.Context()
	for _, repo := range resourceAccessScaleStores(t) {
		ws := repo.data.Workspace.URLKey
		id := ws + "-retired"
		for i, pending := range []int{1, 2} {
			if _, err := repo.db.ExecContext(ctx, `INSERT INTO document_body_delta_receipts
				(update_id,workspace_key,record_id,collaboration_id,actor_id,digest,created_at,pending) VALUES(?,?,?,?,?,?,?,?)`,
				fmt.Sprintf("%s-%d", id, i), ws, id, id, repo.data.Viewer.ID, make([]byte, 32), formatStoredTime(time.Now()), pending); err != nil {
				t.Fatal(err)
			}
		}
		for _, before := range []time.Time{time.Now().Add(-time.Hour), {}} {
			job := PostCommitJob{ID: ws + "-discard", Workspace: ws, Kind: PostCommitDiscard, Token: "claimed", IDs: []string{id}, Before: before}
			if _, err := repo.db.ExecContext(ctx, `INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,claim_token,data)
				VALUES(?,?,?,0,?,?)`, job.ID, ws, job.Kind, job.Token, []byte("{}")); err != nil {
				t.Fatal(err)
			}
			if err := repo.FinishCollaborationJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			var count int
			want := 2
			if before.IsZero() {
				want = 0
			}
			if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM document_body_delta_receipts WHERE workspace_key=? AND collaboration_id=? AND pending IN (1,2)`, ws, id).Scan(&count); err != nil || count != want {
				t.Fatalf("remaining receipts = %d, want %d: %v", count, want, err)
			}
		}
	}
}

func TestDocumentDiscardResumesPurge(t *testing.T) {
	ctx := t.Context()
	for _, repo := range resourceAccessScaleStores(t) {
		ws := repo.data.Workspace.URLKey
		payload := []byte(`{"subject":"document","ids":["doc","doc_v3"],"purgedDocuments":["doc"]}`)
		job := PostCommitJob{ID: ws + "-purge", Workspace: ws, Kind: PostCommitDiscard, Token: "first"}
		if err := json.Unmarshal(payload, &job); err != nil {
			t.Fatal(err)
		}
		tx, err := repo.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,claim_token,data)
			VALUES(?,?,?,0,?,?)`, job.ID, ws, job.Kind, job.Token, payload); err != nil {
			t.Fatal(err)
		}
		// A previous generation may already have lost its update log.
		for _, id := range []string{"doc_v2", "doc_v3"} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO document_body_generations(workspace_key,record_id,collaboration_id,seed)
				VALUES(?,?,?,?)`, ws, "doc", id, []byte("seed")); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 251 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO document_body_delta_receipts
				(update_id,workspace_key,record_id,collaboration_id,actor_id,digest,created_at,pending) VALUES(?,?,?,?,?,?,?,0)`,
				fmt.Sprintf("%s-edit-%d", ws, i), ws, "doc", "doc_v2", repo.data.Viewer.ID, make([]byte, 32), formatStoredTime(time.Now())); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		check := func(table string, want int) {
			t.Helper()
			var got int
			if err := repo.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE workspace_key=? AND record_id=?", ws, "doc").Scan(&got); err != nil || got != want {
				t.Fatalf("%s: got %d, want %d: %v", table, got, want, err)
			}
		}
		if err := repo.FinishCollaborationJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		check("document_body_delta_receipts", 1)
		if err := repo.FinishCollaborationJob(ctx, job); !errors.Is(err, ErrPostCommitLeaseLost) {
			t.Fatalf("expired claim: %v", err)
		}
		check("document_body_delta_receipts", 1)
		job.Token = "second"
		if _, err := repo.db.ExecContext(ctx, "UPDATE post_commit_jobs SET claim_token=? WHERE id=? AND claim_token='' AND due_at<=?", job.Token, job.ID, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if err := repo.FinishCollaborationJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		check("document_body_delta_receipts", 0)
		check("document_body_generations", 0)
		var count int
		if err := repo.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_commit_jobs WHERE id=?", job.ID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("remaining purge jobs: %d, %v", count, err)
		}
	}
}
