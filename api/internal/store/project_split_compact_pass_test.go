package store

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Fixtures establish phase 4 directly. A pass never performs the transition.
func projectCompactFixture(t *testing.T, projects ...domain.Project) scaleFixture {
	t.Helper()
	f := verifiedProjectFixture(t, projects...)
	if _, err := f.db.ExecContext(t.Context(), "UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitCompact, f.data.Workspace.ID); err != nil {
		t.Fatal(err)
	}
	return f
}

func checkProjectCompactState(t *testing.T, f scaleFixture, checkpoint string) {
	t.Helper()
	state, err := readProjectSplitState(t.Context(), f.db, f.data.Workspace.ID)
	if err != nil || state != (projectSplitState{phase: projectSplitCompact, checkpoint: checkpoint}) {
		t.Fatalf("state %+v want checkpoint %q: %v", state, checkpoint, err)
	}
}

func projectCompactData(t *testing.T, f scaleFixture, id string) []byte {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", f.data.Workspace.URLKey, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestProjectSplitCompactPassResume(t *testing.T) {
	a := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "child"}}, Milestones: []domain.ProjectMilestone{{ID: "mile"}}}
	b := domain.Project{ID: "b"}
	f := projectCompactFixture(t, a, b)
	ctx, w := t.Context(), f.data.Workspace
	head := scaleHead(t, f)
	old := projectCompactData(t, f, "b")
	pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 1, time.Hour)
	if err != nil || pass != (projectSplitPass{batches: 1, completed: 1, written: 1}) {
		t.Fatalf("first %+v: %v", pass, err)
	}
	checkProjectCompactState(t, f, "a")
	if !bytes.Equal(old, projectCompactData(t, f, "b")) || !bytes.Contains(projectCompactData(t, f, "a"), []byte(projectSplitCompactKey)) {
		t.Fatal("wrong parent compacted")
	}
	page, err := f.ReadCommittedChanges(ctx, w.ID, head, 4, MetadataRecordPageMaxBytes)
	if err != nil || page.ResyncRequired || page.HasMore || len(page.Transactions) != 1 {
		t.Fatalf("delta %+v: %v", page, err)
	}
	key := RecordKey{Kind: "projects", ID: "a"}
	version, deleted, err := f.RecordVersion(ctx, w.URLKey, key)
	change := page.Transactions[0]
	if err != nil || version == "" || deleted || len(change.Invalidations) != 0 || len(change.Records) != 1 || change.Records[0] != (RecordDelta{Key: key, Version: version}) {
		t.Fatalf("change %+v: %v", change, err)
	}
	pass, err = f.runProjectCompactPass(ctx, w.URLKey, w.ID, 4, time.Millisecond)
	if err != nil || pass != (projectSplitPass{batches: 2, completed: 1, written: 1, exhausted: true}) {
		t.Fatalf("resume %+v: %v", pass, err)
	}
	checkProjectCompactState(t, f, "b")
	head = scaleHead(t, f)
	// Simulate already converted projects ahead of a background cursor.
	if _, err := f.db.ExecContext(ctx, "UPDATE project_split_state SET checkpoint='' WHERE workspace_id=?", w.ID); err != nil {
		t.Fatal(err)
	}
	pass, err = f.runProjectCompactPass(ctx, w.URLKey, w.ID, 4, time.Millisecond)
	if err != nil || pass != (projectSplitPass{batches: 3, completed: 2, exhausted: true}) || scaleHead(t, f) != head {
		t.Fatalf("rescan %+v: %v", pass, err)
	}
	checkProjectCompactState(t, f, "b")
	// A compact marker alone is not sufficient evidence of completion.
	tx := projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "UPDATE project_split_state SET checkpoint='' WHERE workspace_id=?", w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", w.URLKey, projectCommentKind, "a", "child"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if pass, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 4, time.Millisecond); err == nil || pass != (projectSplitPass{}) {
		t.Fatalf("missing child %+v: %v", pass, err)
	}
	checkProjectCompactState(t, f, "")
}

func TestProjectSplitCompactPassRollback(t *testing.T) {
	f := projectCompactFixture(t, domain.Project{ID: "p"})
	ctx, w := t.Context(), f.data.Workspace
	before, head := projectCompactData(t, f, "p"), scaleHead(t, f)
	b, err := f.prepareProjectCompact(ctx, w.URLKey, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer b.owner.Close()
	stop := errors.New("journal rollback")
	f.setRecordJournalCommitHook(func(context.Context, *sqlTx, string, []RecordDelta) error { return stop })
	err = f.applyProjectCompact(ctx, b)
	f.setRecordJournalCommitHook(nil)
	if !errors.Is(err, stop) {
		t.Fatalf("write did not reach journal: %v", err)
	}
	checkProjectCompactState(t, f, "")
	if !bytes.Equal(before, projectCompactData(t, f, "p")) || head != scaleHead(t, f) {
		t.Fatal("rolled back parent or journal changed")
	}
	stopping, cancel := context.WithCancel(ctx)
	defer cancel()
	probe := WithSQLStatementObserver(stopping, func(q string) {
		if strings.HasPrefix(q, "UPDATE project_split_state SET phase=?,checkpoint=?") {
			cancel()
		}
	})
	if err := f.applyProjectCompact(probe, b); err == nil || stopping.Err() == nil {
		t.Fatalf("cancellation: %v", err)
	}
	checkProjectCompactState(t, f, "")
	if !bytes.Equal(before, projectCompactData(t, f, "p")) || head != scaleHead(t, f) {
		t.Fatal("cancellation leaked data")
	}
	if err := f.applyProjectCompact(ctx, b); err != nil {
		t.Fatal(err)
	}
	checkProjectCompactState(t, f, "p")
}

func TestProjectSplitCompactPassConflict(t *testing.T) {
	p := domain.Project{ID: "p", Summary: "old", Comments: []domain.Comment{{ID: "one"}}}
	f := projectCompactFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	before := projectCompactData(t, f, p.ID)
	prepare := func() *projectCompactAttempt {
		t.Helper()
		b, err := f.prepareProjectCompact(ctx, w.URLKey, w.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.owner.Close)
		return b
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	b := prepare()
	const changeGen = "UPDATE record_journal_mode SET generation=? WHERE id=1"
	exec(changeGen, "different-generation")
	genErr := f.applyProjectCompact(ctx, b)
	exec(changeGen, b.generation)
	if !errors.Is(genErr, ErrRecordJournalCoverage) {
		t.Fatalf("generation: %v", genErr)
	}
	exec("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", w.URLKey)
	gapErr := f.applyProjectCompact(ctx, b)
	exec("DELETE FROM record_journal_coverage WHERE workspace_key=?", w.URLKey)
	if !errors.Is(gapErr, ErrRecordJournalCoverage) {
		t.Fatalf("coverage: %v", gapErr)
	}
	exec("UPDATE project_split_state SET checkpoint='a' WHERE workspace_id=?", w.ID)
	if err := f.applyProjectCompact(ctx, b); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("cursor: %v", err)
	}
	checkProjectCompactState(t, f, "a")
	exec("UPDATE project_split_state SET phase=?,checkpoint='' WHERE workspace_id=?", projectSplitComplete, w.ID)
	if err := f.applyProjectCompact(ctx, b); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("phase: %v", err)
	}
	exec("UPDATE project_split_state SET phase=? WHERE workspace_id=?", projectSplitCompact, w.ID)
	if !bytes.Equal(before, projectCompactData(t, f, p.ID)) {
		t.Fatal("stale preparation applied")
	}
	tx := projectSplitTx(t, f)
	p.Summary = "new"
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.applyProjectCompact(ctx, b); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("same length replacement: %v", err)
	}
	b = prepare()
	tx = projectSplitTx(t, f)
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", w.URLKey, projectCommentKind, p.ID, "one"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.applyProjectCompact(ctx, b); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("late child: %v", err)
	}
	checkProjectCompactState(t, f, "")
}

func TestProjectSplitCompactPassPending(t *testing.T) {
	f := projectCompactFixture(t, domain.Project{ID: "p"})
	ctx, w := t.Context(), f.data.Workspace
	before, head := projectCompactData(t, f, "p"), scaleHead(t, f)
	b, err := f.prepareProjectCompact(ctx, w.URLKey, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer b.owner.Close()
	// Both forms of pending work leave the numbered head unchanged.
	// Refuse a fresh snapshot and one prepared before the gap appeared.
	for _, tc := range []struct {
		name, insert, remove string
		args                 []any
	}{
		{"unnumbered", "INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,NULL,?,?,?)",
			"DELETE FROM record_journal WHERE id=? AND workspace_id=?", []any{"fixture", []byte("{}"), formatStoredTime(time.Now())}},
		{"pending event", "INSERT INTO record_journal_event_pending(event_id,workspace_id,tx_id) VALUES(?,?,'fixture')",
			"DELETE FROM record_journal_event_pending WHERE event_id=? AND workspace_id=?", nil},
	} {
		id := idgen.New("compact-gap-")
		if _, err := f.db.ExecContext(ctx, tc.insert, append([]any{id, w.ID}, tc.args...)...); err != nil {
			t.Fatal(err)
		}
		applyErr := f.applyProjectCompact(ctx, b)
		pass, freshErr := f.runProjectCompactPass(ctx, w.URLKey, w.ID, 1, time.Millisecond)
		if _, err := f.db.ExecContext(ctx, tc.remove, id, w.ID); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(applyErr, ErrRecordJournalCoverage) || !errors.Is(freshErr, ErrRecordJournalCoverage) || pass != (projectSplitPass{}) {
			t.Fatalf("%s: apply=%v fresh=%v pass=%+v", tc.name, applyErr, freshErr, pass)
		}
		checkProjectCompactState(t, f, "")
		if !bytes.Equal(before, projectCompactData(t, f, "p")) || scaleHead(t, f) != head {
			t.Fatalf("%s changed the parent or head", tc.name)
		}
	}
	if err := f.applyProjectCompact(ctx, b); err != nil {
		t.Fatal(err)
	}
	checkProjectCompactState(t, f, "p")
}

func TestProjectSplitCompactPassHeld(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f := projectCompactFixture(t, domain.Project{ID: "p"})
	ctx, w := t.Context(), f.data.Workspace
	before, head := projectCompactData(t, f, "p"), scaleHead(t, f)
	b, err := f.prepareProjectCompact(ctx, w.URLKey, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer b.owner.Close()
	progress := projectSplitProgressKey(b.project)
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"parent", "SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=? FOR SHARE NOWAIT", []any{w.URLKey, b.project}},
		{"progress", "SELECT 1 FROM record_versions WHERE workspace_key=? AND field=? AND record_key=? FOR UPDATE NOWAIT", []any{w.URLKey, progress.Kind, progress.ID}},
		{"phase", "SELECT 1 FROM project_split_state WHERE workspace_id=? FOR SHARE NOWAIT", []any{w.ID}},
	} {
		holder := projectSplitTx(t, f)
		var one int
		if err := holder.QueryRowContext(ctx, tc.query, tc.args...).Scan(&one); err != nil {
			t.Fatal(err)
		}
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := f.applyProjectCompact(probe, b)
		cancel()
		if rollbackErr := holder.Rollback(); rollbackErr != nil {
			t.Fatal(rollbackErr)
		}
		if !errors.Is(err, ErrConcurrentWrite) || !databaseLockWait(err) && DatabaseErrorCode(err) != "mysql_3572" {
			t.Fatalf("%s did not reject the lock conflict: %v", tc.name, err)
		}
		checkProjectCompactState(t, f, "")
		if !bytes.Equal(before, projectCompactData(t, f, "p")) || scaleHead(t, f) != head {
			t.Fatalf("%s conflict changed parent or head", tc.name)
		}
	}
	if err := f.applyProjectCompact(ctx, b); err != nil {
		t.Fatal(err)
	}
	checkProjectCompactState(t, f, "p")
}

func TestProjectSplitCompactPassLimits(t *testing.T) {
	f := projectCompactFixture(t, domain.Project{ID: "p"})
	ctx, w := t.Context(), f.data.Workspace
	for _, tc := range []struct {
		n     int
		pause time.Duration
	}{{0, time.Hour}, {1, 0}, {1, -1}} {
		if _, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID, tc.n, tc.pause); !errors.Is(err, ErrMetadataRecordQuery) {
			t.Fatal(err)
		}
	}
	if _, err := f.runProjectCompactPass(ctx, w.URLKey, w.ID+"-other", 1, time.Millisecond); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatal(err)
	}
	stop, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.runProjectCompactPass(stop, w.URLKey, w.ID, 1, time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := (projectCompactOutput{&RecordSpool{bytes: projectSplitBatchBytes}}).Write([]byte("x")); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatal(err)
	}
	checkProjectCompactState(t, f, "")
}
