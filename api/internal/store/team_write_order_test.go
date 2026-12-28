package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueSequenceAfterBatchRows(t *testing.T) {
	f, view, src, _ := issueBatchTargetFixture(t)
	ctx := WithIssueRenumbering(ContextWithActor(t.Context(), f.data.Viewer))
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
	team := f.data.Teams[0].ID
	update := domain.IssueUpdateInput{TeamID: &team}
	ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, src.ID), update)
	rows, sequence := false, false
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "END,collection_order,") && strings.Contains(q, "FROM issue_records") && (f.dialect == "sqlite" || strings.HasSuffix(q, " FOR UPDATE")) {
			rows = true
		}
		if strings.Contains(q, "INTO issue_number_sequences") {
			if !rows {
				t.Error("number reserved before batch rows")
			}
			sequence = true
		}
	})
	stop := errors.New("end batch")
	err := view.mutateBoundedIssueBatch(ctx, f.data.Workspace.URLKey, "issue.batch_updated", domain.BatchIssueUpdateInput{IssueIDs: []string{src.ID}, Update: update}, func(*domain.Bootstrap) (string, error) { return "", stop })
	if !errors.Is(err, stop) || !sequence {
		t.Fatalf("sequence %v, error %v", sequence, err)
	}
}

func TestTeamPurgeLocksBeforePolicy(t *testing.T) {
	f, src := scaleIssuePersistenceFixture(t, nil, nil)
	issues, policy := false, false
	ctx := WithSQLStatementObserver(WithColdWork(t.Context(), "team fixture"), func(q string) {
		if strings.Contains(q, "SELECT id,project_id,assignee_id,state_id,state_type,priority,archived FROM issue_records") {
			issues = true
		}
		if strings.Contains(q, "DELETE FROM workspace_metadata_records") {
			if !issues {
				t.Error("policy write before team issue selection")
			}
			policy = true
		}
	})
	if err := f.MutateWorkspace(ctx, f.data.Workspace.URLKey, "team.deleted", src.Team.ID, nil, func(data *domain.Bootstrap) error { return ApplyTeamDeletion(data, src.Team.ID) }); err != nil {
		t.Fatal(err)
	}
	if !issues || !policy {
		t.Fatalf("issue scan %v, policy change %v", issues, policy)
	}
}

func TestTeamPurgeWorkAdmission(t *testing.T) {
	f, src := scaleIssuePersistenceFixture(t, nil, nil)
	ws := f.data.Workspace.URLKey
	view := coldIncrementalReloadedView(t, f, ws)
	before := view.MetadataWorkUsedForTesting()
	// Leave room for fixed scratch, but not the first issue. No metadata
	// changes are needed to exercise the scan in this rollback-only call.
	defer view.SetMetadataWorkLimitForTesting(before + (1 << 20))()
	event := domain.DomainEvent{Type: "team.deleted", AggregateID: src.Team.ID}
	_, err := view.persistTeamMetadata(t.Context(), nil, ws, f.data.TeamSettings, f.data, &event, nil, false, false,
		func(*sqlTx) error { return errors.New("unexpected prepare") }, nil, nil, nil)
	if !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("purge over budget: %v", err)
	}
	if after := view.MetadataWorkUsedForTesting(); after != before {
		t.Fatalf("work after refusal = %d, was %d", after, before)
	}
}

// The issue scan has more distinct counter keys than the available work.
func TestTeamPurgePagedStatistics(t *testing.T) {
	f, src := scaleIssuePersistenceFixture(t, nil, nil)
	ws := f.data.Workspace.URLKey
	view := coldIncrementalReloadedView(t, f, ws)
	tx, err := view.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for start := 0; start < 5400; start += 30 {
		var tuples []string
		var args []any
		for i := start; i < start+30; i++ {
			id := fmt.Sprintf("purge-%04d", 5399-i)
			tuples = append(tuples, "(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
			args = append(args, ws, id, id, src.Team.ID, id, "started", 0, "", "", src.Creator.ID, "", "", 0, "owned", 0, 1, "", "", i+2, []byte(`{}`))
		}
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO issue_records(workspace_key,id,identifier,team_id,state_id,state_type,priority,assignee_id,project_id,creator_id,cycle_id,parent_id,sort_order,title,archived,version,created_at,updated_at,collection_order,data) VALUES "+strings.Join(tuples, ","), args...); err != nil {
			t.Fatal(err)
		}
	}
	before := view.MetadataWorkUsedForTesting()
	defer view.SetMetadataWorkLimitForTesting(before + (6 << 20))()
	stop := errors.New("checked counts")
	event := domain.DomainEvent{ID: "purge-event", Type: "team.deleted", AggregateID: src.Team.ID, Payload: []byte(`{}`)}
	deletes := 0
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.HasPrefix(q, "DELETE FROM issue_records WHERE workspace_key=? AND team_id=?") {
			deletes++
			if f.dialect == "mysql" && !tx.captureApplication() && deletes == 1 {
				if !strings.HasSuffix(q, " ORDER BY id LIMIT 500") {
					t.Error("unordered trigger delete")
				}
				var plan string
				if err := tx.QueryRowContext(t.Context(), "EXPLAIN FORMAT=JSON "+q, ws, src.Team.ID).Scan(&plan); err != nil {
					t.Fatal(err)
				}
				t.Log(plan)
				if !strings.Contains(strings.Join(strings.Fields(plan), ""), `"access_type":"range"`) {
					t.Error("expected indexed range for team deletion")
				}
			}
			if f.dialect == "mysql" && !strings.HasSuffix(q, " LIMIT 500") {
				t.Error("unbounded issue delete during journal capture")
			}
		}
	})
	_, err = view.persistTeamMetadata(ctx, tx, ws, f.data.TeamSettings, f.data, &event, nil, false, false, func(tx *sqlTx) error {
		if err := tx.flushIssueCounts(); err != nil {
			return err
		}
		var remaining int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND team_id=?", ws, src.Team.ID).Scan(&remaining); err != nil {
			return err
		}
		want := 1
		if f.dialect == "mysql" {
			want = 11
		}
		if remaining != 0 || deletes != want {
			t.Fatalf("%d issues left after %d deletes, want %d deletes", remaining, deletes, want)
		}
		var total int
		if err := tx.QueryRowContext(t.Context(), "SELECT SUM(total) FROM issue_scope_counts WHERE workspace_key=? AND scope_type='team' AND scope_id=? AND state_id LIKE 'purge-%'", ws, src.Team.ID).Scan(&total); err != nil {
			return err
		}
		if total != -5400 {
			t.Fatalf("delta %d", total)
		}
		return stop
	}, nil, nil, nil)
	if !errors.Is(err, stop) || view.MetadataWorkUsedForTesting() != before {
		t.Fatalf("paged purge: %v, work %d", err, view.MetadataWorkUsedForTesting())
	}
}

// The install hook is after COMMIT and before the facade returns the lock.
func TestTeamPurgePublicationUnderReadLoad(t *testing.T) {
	checkTeamPurgePublication(t, 1, 0)
}

func TestTeamPurgeFullPublicationUnderReadLoad(t *testing.T) {
	SetColdIncrementalPublicationForTesting(false)
	defer SetColdIncrementalPublicationForTesting(true)
	checkTeamPurgePublication(t, 0, 1)
}

func checkTeamPurgePublication(t *testing.T, wantIncremental, wantFull int64) {
	t.Helper()
	f, _, workspace, team := scaleColdTeamFixture(t)
	at := time.Now().UTC().Truncate(time.Second)
	ctx := WithColdWork(t.Context(), "team fixture")
	if err := f.MutateWorkspace(ctx, workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
		data.Teams[domain.TeamIndex(data, team)].ArchivedAt = &at
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	read, ok, err := view.BeginExpiredTeamPolicyRead(ctx, workspace, at.Add(time.Hour), time.Hour)
	if err != nil || !ok || !slices.Contains(read.IDs(), team) {
		t.Fatal("team selection", err)
	}
	defer read.Close()
	var release func()
	SetColdInstallHookForTesting(func() {
		hold, err := view.HoldMetadataReadWorkForTesting(view.MetadataWorkReadRoomForTesting())
		if err != nil {
			t.Fatal(err)
		}
		release = hold
	})
	defer SetColdInstallHookForTesting(nil)
	before, full, _ := ColdPublishCountsForTesting()
	err = view.MutateWorkspace(read.Context(), workspace, "team.deleted", team, nil, func(data *domain.Bootstrap) error {
		return ApplyTeamDeletion(data, team)
	})
	SetColdInstallHookForTesting(nil)
	if release == nil {
		t.Fatalf("no install: %v", err)
	}
	release()
	after, reloaded, _ := ColdPublishCountsForTesting()
	if err != nil || after-before != wantIncremental || reloaded-full != wantFull || view.WorkspaceNeedsRefresh(workspace) {
		t.Fatalf("publication: %v, incremental %d full %d", err, after-before, reloaded-full)
	}
	if data := coldIncrementalAssertExact(t, f, view, workspace, "published purge"); domain.TeamIndex(&data, team) >= 0 {
		t.Fatal("published team after deletion")
	}
}

func TestTeamPurgeSQLiteSpillKeyOrder(t *testing.T) {
	repo, err := OpenSQLite(filepath.Join(t.TempDir(), "purge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	var a, b string
	if err := repo.db.QueryRowContext(t.Context(), "SELECT CAST(X'80' AS TEXT), CAST(X'C3A9' AS TEXT)").Scan(&a, &b); err != nil || a != "\x80" || b != "\xc3\xa9" {
		t.Fatal("SQLite key bytes", err)
	}
	rows := teamPurgeRows[string]{ctx: t.Context(), compare: strings.Compare}
	rows.owner.store = repo
	defer rows.close()
	// Two keys per run, enough runs for an intermediate merge.
	var want []string
	for range 19 {
		for _, key := range []string{b, a} {
			if err := rows.add(key, MetadataRecordPageMaxBytes/2); err != nil {
				t.Fatal(err)
			}
			want = append(want, key)
		}
	}
	slices.Sort(want)
	for range 2 {
		var got []string
		if err := rows.batches(3, func(keys []string) error {
			got = append(got, keys...)
			return nil
		}); err != nil || !slices.Equal(got, want) {
			t.Fatalf("merged keys %q: %v", got, err)
		}
	}
}

func TestTeamPurgeCounterOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	first := issueStatsKey{Scope: "project", ID: "a", State: "c"}
	second := issueStatsKey{Scope: "project", ID: "a\x00b", State: "z"}
	if compareIssueStatsKeys(first, second) >= 0 {
		t.Fatal("tuple comparator placed NUL-containing key before shorter ID")
	}
	if f.dialect == "postgres" {
		// PostgreSQL VARCHAR rejects NUL bytes; keep SQL execution on valid UTF-8.
		second.ID = "ab"
	}
	var order []string
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if strings.HasPrefix(q, "INSERT INTO issue_scope_counts(") {
			for i := 2; i < len(args); i += 8 {
				order = append(order, args[i].(string))
			}
		}
	})
	if err := applyIssueStats(ctx, tx, f.data.Workspace.URLKey, map[issueStatsKey]int64{second: 1, first: 1}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{first.ID, second.ID}) {
		t.Fatalf("counter lock order %q", order)
	}
}

// Simulate an issue becoming visible between the scan and DELETE, in
// the same transaction so SQLite exercises the count check too.
func TestTeamPurgeChangedIssueCount(t *testing.T) {
	f, src := scaleIssuePersistenceFixture(t, nil, nil)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	attempts := 0
	err := mutationAttempts(ctx, 2, func(ctx context.Context) error {
		attempts++
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		d, err := readTeamIssueDeletion(ctx, tx, f.SQLiteStore, ws, src.Team.ID)
		if err != nil {
			return err
		}
		defer d.close()
		if d.count != 1 {
			t.Fatalf("selected %d issues", d.count)
		}
		if attempts == 1 {
			_, err = tx.ExecContext(ctx, "INSERT INTO issue_records(workspace_key,id,identifier,team_id,state_id,state_type,priority,assignee_id,project_id,creator_id,cycle_id,parent_id,sort_order,title,archived,version,created_at,updated_at,collection_order,data) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", ws, "late", "late", src.Team.ID, src.State.ID, "started", 0, "", "", src.Creator.ID, "", "", 0, "late", 0, 1, "", "", 2, []byte(`{}`))
			if err != nil {
				return err
			}
		}
		_, err = deleteTeamOwnedIssueRecords(ctx, tx, ws, src.Team.ID, d)
		return err
	}, nil)
	if err != nil || attempts != 2 {
		t.Fatalf("purge attempts %d, error %v", attempts, err)
	}
}
