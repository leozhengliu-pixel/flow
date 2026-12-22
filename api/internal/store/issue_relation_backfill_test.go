package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Only pass the proposed cursor to another page after the transaction
// returns success. No test needs a schema migration or a startup lock.
type relationPageProbe struct {
	current, proposed issueRelationCursor
	locked            *sqlTx
	fail              error
	onLock            func(*sqlTx) error
}

func (p *relationPageProbe) lockRelationProgress(_ context.Context, tx *sqlTx, _ string) (string, issueRelationCursor, error) {
	p.locked = tx
	var err error
	if p.onLock != nil {
		err = p.onLock(tx)
	}
	return "active", p.current, err
}

func (p *relationPageProbe) saveRelationProgress(_ context.Context, tx *sqlTx, next issueRelationCursor) error {
	if p.locked != tx {
		return errors.New("progress was locked in another transaction")
	}
	p.proposed = next
	return p.fail
}

func TestIssueRelationBackfill(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	ctx := t.Context()
	now := time.Now().UTC()
	a := domain.Issue{ID: "source-01", Identifier: "REL-1", Number: 1, Title: "Hidden", Team: f.data.Teams[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now, ArchivedAt: &now}
	b := a
	b.ID, b.Identifier, b.Number, b.Title, b.ArchivedAt = "source-02", "REL-2", 2, "No relations", nil
	a.Team.Private = true
	a.Relations = []domain.IssueRelation{
		{ID: "r1", IssueID: a.ID, Type: "blocks", RelatedIssueID: "target"},
		{ID: "r2", IssueID: a.ID, Type: "unknown", RelatedIssueID: "target"},
		{ID: "r3", IssueID: a.ID, RelatedIssueID: "other"},
	}
	if err := f.ImportIssues(ctx, ws, []domain.Issue{b, a}); err != nil {
		t.Fatal(err)
	}
	before := attributeMigrationOutcomeFor(t, f)
	sourceHash := attributeMigrationSourceHash(t, f)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	field := issueRelationTargetField("target")
	other := issueRelationTargetField("other")
	outside := ws + "-other"
	const insert = "INSERT INTO issue_attribute_records(workspace_key,issue_id,field,value) VALUES (?,?,?,'true')"
	exec(insert, outside, b.ID, field)
	t.Cleanup(func() {
		if _, err := f.db.ExecContext(context.Background(), "DELETE FROM issue_attribute_records WHERE workspace_key=?", outside); err != nil {
			t.Error(err)
		}
	})
	exec("DELETE FROM issue_attribute_records WHERE workspace_key=? AND issue_id=? AND field=?", ws, a.ID, field)
	exec("UPDATE issue_attribute_records SET value='false' WHERE workspace_key=? AND issue_id=? AND field=?", ws, a.ID, other)
	exec(insert, ws, b.ID, field)
	exec(insert, ws, b.ID, other)
	damaged := attributeMigrationOutcomeFor(t, f)
	var size int64
	if err := f.db.QueryRowContext(ctx, "SELECT "+f.attributeColumnLength("data")+" FROM issue_records WHERE workspace_key=? AND id=?", ws, a.ID).Scan(&size); err != nil {
		t.Fatal(err)
	}
	current := issueRelationCursor{Workspace: ws, WorkspaceID: f.data.Workspace.ID, Protocol: issueRelationProtocol, Generation: "active", LastID: b.ID, Done: true}
	stale := current
	stale.Protocol = "7"
	probe := &relationPageProbe{current: stale}
	if done, err := f.backfillIssueRelationPage(ctx, ws, probe, 2, size-1, issueRelationTargetLimit); !errors.Is(err, ErrMetadataWorkBudget) || done || probe.proposed.Protocol != "" {
		t.Fatalf("oversize done=%t proposed=%+v err=%v", done, probe.proposed, err)
	}
	if done, err := f.backfillIssueRelationPage(ctx, ws, probe, 3, issueRelationPageBytes, 1); !errors.Is(err, ErrMetadataWorkBudget) || done || probe.proposed.Protocol != "" {
		t.Fatalf("oversize target set done=%t proposed=%+v err=%v", done, probe.proposed, err)
	}
	interrupted := errors.New("save interrupted")
	probe.fail = interrupted
	if done, err := f.backfillIssueRelationPage(ctx, ws, probe, 2, size, issueRelationTargetLimit); !errors.Is(err, interrupted) || done || probe.proposed.LastID != a.ID {
		t.Fatalf("rollback done=%t proposed=%+v err=%v", done, probe.proposed, err)
	}
	if !reflect.DeepEqual(damaged, attributeMigrationOutcomeFor(t, f)) {
		t.Fatal("aborted page left a partial repair")
	}
	// The first source costs two distinct desired targets. The second has
	// two stale fields, more than the remaining slot, so defer it in full.
	probe = &relationPageProbe{current: stale}
	if done, err := f.backfillIssueRelationPage(ctx, ws, probe, 3, issueRelationPageBytes, 3); err != nil || done || probe.proposed.LastID != a.ID || probe.proposed.Done {
		t.Fatalf("first page done=%t proposed=%+v err=%v", done, probe.proposed, err)
	}
	check := func(workspace, source, key string, want int) {
		t.Helper()
		var n int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issue_attribute_records WHERE workspace_key=? AND issue_id=? AND field=? AND value='true'", workspace, source, key).Scan(&n); err != nil || n != want {
			t.Fatalf("workspace=%s source=%s field=%s count=%d want=%d err=%v", workspace, source, key, n, want, err)
		}
	}
	check(ws, a.ID, field, 1)
	check(ws, a.ID, other, 1)
	check(ws, b.ID, field, 1)
	check(ws, b.ID, other, 1)

	// Simulate a restart with only the last committed cursor.
	resumed := &relationPageProbe{current: probe.proposed}
	if done, err := f.backfillIssueRelationPage(ctx, ws, resumed, 2, issueRelationPageBytes, issueRelationTargetLimit); err != nil || !done || resumed.proposed != current {
		t.Fatalf("resume done=%t proposed=%+v err=%v", done, resumed.proposed, err)
	}
	check(ws, b.ID, field, 0)
	check(ws, b.ID, other, 0)
	check(outside, b.ID, field, 1)
	if !reflect.DeepEqual(before, attributeMigrationOutcomeFor(t, f)) || sourceHash != attributeMigrationSourceHash(t, f) {
		t.Fatal("repair changed another attribute, migration checkpoint or source")
	}

	for _, bad := range []string{"workspace", "identity", "generation"} {
		cursor := current
		switch bad {
		case "workspace":
			cursor.Workspace = outside
		case "identity":
			cursor.WorkspaceID = "old-id"
		case "generation":
			cursor.Generation = "obsolete"
		}
		p := &relationPageProbe{current: cursor}
		observed := WithSQLStatementObserver(ctx, func(q string) {
			if !strings.HasPrefix(q, "SELECT") && strings.Contains(q, "issue_attribute_records") {
				t.Errorf("idempotent scan wrote %s", q)
			}
		})
		if done, err := f.backfillIssueRelationPage(observed, ws, p, 1, issueRelationPageBytes, issueRelationTargetLimit); err != nil || done || p.proposed.LastID != a.ID {
			t.Fatalf("stale %s done=%t proposed=%+v err=%v", bad, done, p.proposed, err)
		}
	}
}

func TestIssueRelationBackfillEmpty(t *testing.T) {
	f := journalScaleDatabase(t)
	p := &relationPageProbe{}
	if done, err := f.backfillIssueRelationPage(t.Context(), f.data.Workspace.URLKey, p, 1, issueRelationPageBytes, issueRelationTargetLimit); err != nil || !done || !p.proposed.Done || p.proposed.LastID != "" {
		t.Fatalf("empty page done=%t proposed=%+v err=%v", done, p.proposed, err)
	}
}

func TestIssueRelationBackfillPeer(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires independent row locks")
	}
	f := journalScaleDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	source := domain.Issue{ID: "source", Identifier: "REL-1", Number: 1, Title: "Source", Team: f.data.Teams[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
	if err := f.ImportIssues(ctx, ws, []domain.Issue{source}); err != nil {
		t.Fatal(err)
	}
	source.Relations = []domain.IssueRelation{{ID: "r1", IssueID: source.ID, Type: "blocks", RelatedIssueID: "target"}}
	// Establish a snapshot, then let another connection rewrite the source
	// before the page takes its row lock. A stale diff would erase the edge.
	p := &relationPageProbe{onLock: func(tx *sqlTx) error {
		var raw []byte
		if err := tx.QueryRowContext(ctx, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", ws, source.ID).Scan(&raw); err != nil {
			return err
		}
		peer, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			return err
		}
		defer peer.Rollback()
		if err := f.importIssueRecordBatch(ctx, peer, ws, []domain.Issue{source}); err != nil {
			return err
		}
		return peer.Commit()
	}}
	locked := false
	observed := WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, " FROM issue_records ") && strings.Contains(query, " ORDER BY id LIMIT ? FOR UPDATE") {
			locked = true
		}
	})
	if done, err := f.backfillIssueRelationPage(observed, ws, p, 2, issueRelationPageBytes, issueRelationTargetLimit); err != nil || !done || !locked {
		t.Fatalf("peer done=%t locked=%t err=%v", done, locked, err)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if ok, err := hasIndexedIssueRelationTarget(ctx, tx, ws, "target"); err != nil || !ok {
		t.Fatalf("lost concurrent edge found=%t err=%v", ok, err)
	}
}
