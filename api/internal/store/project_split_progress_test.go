package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func checkProjectSplitProgress(t *testing.T, f scaleFixture, want domain.Project) {
	t.Helper()
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	got, err := f.readProjectSplitProgress(ctx, tx, owner, ws, want.ID)
	if err != nil {
		t.Fatal(err)
	}
	project := domain.Project{ID: want.ID}
	copyProjectProgressHistories(&project, want)
	if !reflect.DeepEqual(*got, project) {
		t.Fatal("progress projection changed a series or returned unrelated fields")
	}
	if err := f.verifyProjectSplitProgress(ctx, tx, ws, &want); err != nil {
		t.Fatal(err)
	}
}

func TestProjectSplitProgressHistory(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	project := strings.Repeat("<", 186) + "&\u2028>"
	key := projectSplitProgressKey(project)
	if key.Kind != "project_progress" || key.ID != `["`+strings.Repeat(`\u003c`, 186)+`\u0026\u2028\u003e","400f903412f921e1ad007ffd0fbeea1c5deb4a658f56018d29e419e271006c14"]` || len(key.ID) > 2304 {
		t.Fatal("unexpected parent-scoped progress key")
	}
	start := "2024-05-01"
	point := domain.ProjectProgressHistoryPoint{Date: time.Unix(100, 123).UTC(), Value: 1.25, CompletedIssueCount: 2, ScopeEstimate: 8}
	p := domain.Project{
		ID: project, StartDate: &start, Summary: "unrelated",
		IssueCountHistory:      []domain.ProjectProgressHistoryPoint{point},
		ScopeHistory:           []domain.ProjectProgressHistoryPoint{},
		CompletedScopeHistory:  nil,
		InProgressScopeHistory: []domain.ProjectProgressHistoryPoint{{Value: 5}},
		ProgressHistory:        []domain.ProjectProgressHistoryPoint{point, {Value: 2}},
		ProgressHistoryCompact: true,
	}
	other := domain.Project{ID: "other"}
	tx := projectSplitTx(t, f)
	for _, target := range []*domain.Project{&p, &other} {
		if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, target); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectSplitProgress(t, f, p)
	checkProjectSplitProgress(t, f, other)

	save := func(before, after *domain.Project) {
		t.Helper()
		head := scaleHead(t, f)
		tx := projectSplitTx(t, f)
		if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, before, after); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		changes, err := f.ReadCommittedChanges(ctx, w.ID, head, 10, 256<<10)
		if err != nil || len(changes.Transactions) != 1 || len(changes.Transactions[0].Records) != 1 {
			t.Fatalf("expected a single progress delta: %v", err)
		}
		delta := changes.Transactions[0].Records[0]
		version, deleted, err := f.RecordVersion(ctx, w.URLKey, key)
		if err != nil || version == "" || deleted != (after == nil) || delta != (RecordDelta{Key: key, Version: version, Deleted: deleted}) {
			t.Fatalf("wrong progress version or deletion: %v", err)
		}
		if after != nil {
			checkProjectSplitProgress(t, f, *after)
		}
	}
	next := p
	next.CompletedScopeHistory = []domain.ProjectProgressHistoryPoint{}
	save(&p, &next)
	regular := next
	regular.ProgressHistoryCompact = false
	save(&next, &regular)
	save(&regular, nil)
	tx = projectSplitTx(t, f)
	owner := &ResourceRead{store: f.SQLiteStore}
	defer owner.Close()
	if got, err := f.readProjectSplitProgress(ctx, tx, owner, w.URLKey, p.ID); got != nil || !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted progress is visible: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	checkProjectSplitProgress(t, f, other)
	save(nil, &p)
}

func TestProjectSplitProgressWork(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	for _, n := range []int{0, 1000} {
		p := domain.Project{ID: "work", ProgressHistory: make([]domain.ProjectProgressHistoryPoint, n)}
		next := domain.Project{ID: p.ID, ProgressHistory: make([]domain.ProjectProgressHistoryPoint, n), Summary: "changed"}
		for i := range n {
			p.ProgressHistory[i].Value = float64(i)
			next.ProgressHistory[i] = p.ProgressHistory[i]
		}
		head := scaleHead(t, f)
		tx := projectSplitTx(t, f)
		seen := 0
		count := WithSQLStatementObserver(ctx, func(string) { seen++ })
		if err := f.writeProjectSplitProgress(count, tx, ws, &p, &next); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil || seen != 0 || head != scaleHead(t, f) {
			t.Fatalf("summary touched progress with %d points, sql=%d err=%v", n, seen, err)
		}
	}
}

func TestProjectSplitProgressBackfill(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	p := domain.Project{ID: "legacy"}
	for i := range 2 {
		head := scaleHead(t, f)
		tx := projectSplitTx(t, f)
		if i == 0 && !errors.Is(f.verifyProjectSplitProgress(ctx, tx, ws, &p), sql.ErrNoRows) {
			t.Fatal("missing mirror treated as empty history")
		}
		written, err := f.backfillProjectSplitProgress(ctx, tx, ws, &p)
		if err != nil || written != (i == 0) {
			t.Fatalf("backfill %d, written=%t err=%v", i, written, err)
		}
		if err := tx.Commit(); err != nil || (head == scaleHead(t, f)) != (i == 1) {
			t.Fatalf("unexpected journal change on backfill %d: %v", i, err)
		}
		checkProjectSplitProgress(t, f, p)
	}
	// The other project changes before the backfill cursor reaches it.
	old := domain.Project{ID: "unmigrated"}
	next := old
	next.ScopeHistory = []domain.ProjectProgressHistoryPoint{{Value: 2}}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, tx, ws, &old, &next); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProjectSplitProgress(t, f, next)
	head := scaleHead(t, f)
	for _, op := range []string{"insert", "delete", "update", "backfill", "cancel", "invalid", "foreign"} {
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, ws, "projects", old.ID, old)
		var err error
		want := ErrConcurrentWrite
		switch op {
		case "insert":
			err = f.writeProjectSplitProgress(ctx, tx, ws, nil, &old)
		case "delete":
			err = f.writeProjectSplitProgress(ctx, tx, ws, &old, nil)
		case "update":
			err = f.writeProjectSplitProgress(ctx, tx, ws, &old, &next)
		case "backfill":
			_, err = f.backfillProjectSplitProgress(ctx, tx, ws, &old)
		case "cancel":
			stopped, cancel := context.WithCancel(ctx)
			cancel()
			err = f.writeProjectSplitProgress(stopped, tx, ws, &next, nil)
			want = context.Canceled
		case "invalid":
			write := next
			write.ProgressHistory = []domain.ProjectProgressHistoryPoint{{Value: math.NaN()}}
			err = f.writeProjectSplitProgress(ctx, tx, ws, &next, &write)
			want = err
		case "foreign":
			err = f.writeProjectSplitProgress(ctx, tx, ws, &p, &next)
			want = errProjectSplitProgress
		}
		if err == nil || !errors.Is(err, want) {
			t.Fatalf("%s accepted or returned wrong error: %v", op, err)
		}
		if err := tx.Commit(); err == nil || head != scaleHead(t, f) {
			t.Fatalf("%s failed to roll back: %v", op, err)
		}
	}
	checkProjectSplitProgress(t, f, next)
}

func TestProjectSplitProgressIdentity(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	p := domain.Project{ID: "MixedCase"}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, tx, ws, nil, &p); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "mixedcase", "MixedCase ", "a\x00", "\xff", strings.Repeat("x", 192)} {
		tx := projectSplitTx(t, f)
		owner := &ResourceRead{store: f.SQLiteStore}
		got, err := f.readProjectSplitProgress(ctx, tx, owner, ws, bad)
		owner.Close()
		if got != nil || err == nil {
			t.Fatal("ambiguous key matched")
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"project", "partial", "extra", "version", "owner"} {
		tx := projectSplitTx(t, f)
		row := projectSplitProgressImage(&p)
		row.ProjectID = "wrong"
		var err error
		switch bad {
		case "project", "extra":
			if bad == "extra" {
				row.ProjectID = p.ID
				row.ID = "extra"
			}
			err = writeContentRecord(ctx, tx, ws, projectProgressKind, p.ID, row)
		case "partial":
			_, err = tx.ExecContext(ctx, "UPDATE workspace_content_records SET data=? WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", []byte(`{"id":"`+row.ID+`","projectId":"MixedCase"}`), ws, projectProgressKind, p.ID, projectProgressRowID(p.ID))
		case "version":
			_, err = tx.ExecContext(ctx, "UPDATE workspace_content_records SET record_version=0 WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", ws, projectProgressKind, p.ID, projectProgressRowID(p.ID))
		case "owner":
			_, err = tx.ExecContext(ctx, "UPDATE workspace_content_records SET owner_id='stale' WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?", ws, projectProgressKind, p.ID, projectProgressRowID(p.ID))
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := f.verifyProjectSplitProgress(ctx, tx, ws, &p); !errors.Is(err, errProjectSplitProgress) {
			t.Fatalf("physical error %s accepted: %v", bad, err)
		}
		if bad != "extra" {
			owner := &ResourceRead{store: f.SQLiteStore}
			got, err := f.readProjectSplitProgress(ctx, tx, owner, ws, p.ID)
			owner.Close()
			if got != nil || !errors.Is(err, errProjectSplitProgress) {
				t.Fatalf("read accepted %s: %v", bad, err)
			}
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	checkProjectSplitProgress(t, f, p)
}

func TestProjectSplitProgressLocks(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f := openJournalScaleDatabase(t, config)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	a, b := domain.Project{ID: "A"}, domain.Project{ID: "B"}
	seed := projectSplitTx(t, f)
	for _, p := range []*domain.Project{&a, &b} {
		if err := f.writeProjectSplitProgress(ctx, seed, ws, nil, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	head := scaleHead(t, f)
	writer := projectSplitTx(t, f)
	next := a
	next.ProgressHistoryCompact = true
	if err := f.writeProjectSplitProgress(ctx, writer, ws, &a, &next); err != nil {
		t.Fatal(err)
	}
	probe := func(project string) error {
		tx := projectSplitTx(t, f)
		defer tx.Rollback()
		where, args := projectSplitProgressFilter(tx, ws, project)
		var value int
		return tx.QueryRowContext(ctx, "SELECT 1 FROM workspace_content_records WHERE "+where+" FOR UPDATE NOWAIT", args...).Scan(&value)
	}
	if err := probe(b.ID); err != nil {
		t.Fatalf("other project blocked: %v", err)
	}
	if err := probe(a.ID); !databaseLockWait(err) && DatabaseErrorCode(err) != "mysql_3572" {
		t.Fatalf("written row not protected: %v", err)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := probe(a.ID); err != nil || scaleHead(t, f) != head {
		t.Fatalf("rollback changed journal or retained lock: %v", err)
	}
	checkProjectSplitProgress(t, f, a)
}
