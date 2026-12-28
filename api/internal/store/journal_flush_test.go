package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func journalFlushIssues(f scaleFixture, n int) []domain.Issue {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	issues := make([]domain.Issue, n)
	for i := range issues {
		id := fmt.Sprintf("jf%04d", 2*i)
		issues[i] = domain.Issue{ID: id, Number: i + 1, Identifier: fmt.Sprintf("%s-%d", f.data.Teams[0].Key, i+1), Title: id, Version: 1,
			Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at}
	}
	return issues
}

func TestJournalFlushStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	// ImportIssues writes an issue and its field history, without either
	// special journal batch flag. Both fields end on a page boundary.
	issues := journalFlushIssues(f, 10+128+512)
	for _, n := range []int{10, 128, 512} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			var reads, points, prefixes int
			ranges := map[string]int{}
			ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if strings.HasPrefix(q, "SELECT d.workspace_key,d.field,d.record_key,d.source") && strings.Contains(q, "FROM record_journal_dirty d") {
					reads++
					if !strings.HasSuffix(q, "LIMIT 128") {
						t.Fatalf("page size changed: %s", q)
					}
				}
				if !strings.HasPrefix(q, "DELETE") || !strings.Contains(q, "FROM record_journal_dirty") {
					return
				}
				switch {
				case q == deleteJournalDirtySQL:
					points++
				case strings.HasSuffix(q, "WHERE tx_id=? AND workspace_key=? AND field=? AND record_key>=? AND record_key<=?"):
					if len(args) != 5 || args[1] != ws || f.dialect == "mysql" && !strings.Contains(q, "FORCE INDEX (PRIMARY)") {
						t.Fatalf("unexpected range: %s", q)
					}
					ranges[args[2].(string)]++
				case len(args) == 1 && strings.HasSuffix(q, "tx_id=?"):
					prefixes++
				default:
					t.Fatalf("unexpected dirty delete: %s", q)
				}
			})
			if err := f.ImportIssues(ctx, ws, issues[:n]); err != nil {
				t.Fatal(err)
			}
			var dirty int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=?", ws).Scan(&dirty); err != nil || dirty != 0 {
				t.Fatalf("remaining marks=%d: %v", dirty, err)
			}
			pages := n / 128
			wantRanges := map[string]int{}
			wantPrefixes := 1
			if pages > 0 {
				wantRanges = map[string]int{"issues": pages, issueFieldHistoryKind: pages}
				wantPrefixes = 0
			}
			if reads != 2*pages+1 || points != 0 || prefixes != wantPrefixes || !reflect.DeepEqual(ranges, wantRanges) {
				t.Fatalf("%d issues: reads=%d points=%d prefixes=%d ranges=%v", n, reads, points, prefixes, ranges)
			}
		})
		issues = issues[n:]
	}
}

type journalFlushState struct {
	issues, history, versions, counts, revisions, dirty, events, links [][]string
	change                                                             CommittedChange
	bytes                                                              int
}

func journalFlushSnapshot(t *testing.T, tx *sqlTx, ws domain.Workspace, first string) journalFlushState {
	t.Helper()
	rows := func(query string) [][]string { return noticeResultRows(t, tx, ws.URLKey, query) }
	state := journalFlushState{
		issues:    rows("SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id"),
		history:   rows("SELECT resource_id,id,data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' ORDER BY resource_id,id"),
		versions:  rows("SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key"),
		counts:    rows("SELECT scope_type,scope_id,state_id,state_type,priority,archived,total FROM issue_scope_counts WHERE workspace_key=? ORDER BY scope_type,scope_id,state_id,state_type,priority,archived"),
		revisions: rows("SELECT kind,SUM(revision) FROM workspace_cache_revisions WHERE workspace_key=? GROUP BY kind ORDER BY kind"),
		dirty:     noticeResultRows(t, tx, tx.journalToken, "SELECT field,record_key FROM record_journal_dirty WHERE tx_id=? ORDER BY field,record_key"),
		bytes:     tx.writtenBytes,
	}
	var raw []byte
	if err := tx.QueryRowContext(t.Context(), "SELECT j.payload FROM record_journal j JOIN record_journal_events e ON e.journal_id=j.id WHERE e.event_id=?", first).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &state.change); err != nil {
		t.Fatal(err)
	}
	id := state.change.TxID
	state.links = noticeResultRows(t, tx, id, "SELECT event_id FROM record_journal_events WHERE journal_id=? ORDER BY event_id")
	if tx.dialect == "sqlite" {
		state.events = noticeResultRows(t, tx, id, "SELECT d.id FROM domain_events d JOIN record_journal_events e ON e.event_id=d.id WHERE e.journal_id=? ORDER BY d.seq")
	} else {
		state.events = noticeResultRows(t, tx, ws.ID, "SELECT event_id FROM domain_event_sequencing WHERE workspace_id=? ORDER BY order_id")
		if len(state.events) != 3 || state.events[2][0] != id {
			t.Fatal("journal marker must follow both events")
		}
		state.events = state.events[:2]
	}
	state.change.TxID = ""
	return state
}

// Write durable repair marks from another pool after the issue page read.
// The second key sorts between two selected IDs. SQLite serializes writers,
// so its peer must get busy here and succeed after the transaction ends.
func journalPeerMarks(t *testing.T, peer *SQLiteStore, workspace string) (func(), func()) {
	t.Helper()
	ctx := t.Context()
	var token string
	mark := func() error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		conn, err := peer.db.DB.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		if peer.dialect == "sqlite" {
			var timeout int
			if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
				return err
			}
			defer conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", timeout))
		}
		query := `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES
			(?,?,'issues','jf0002','issue_records'),(?,?,'issues','jf0003','issue_records')`
		_, err = conn.ExecContext(ctx, rewriteSQL(query, peer.dialect), token, workspace, token, workspace)
		return err
	}
	during := func() {
		if token != "" {
			return
		}
		token = idgen.New("rjt")
		err := mark()
		if peer.dialect == "sqlite" && sqliteBusy(err) {
			return
		}
		if err != nil || peer.dialect == "sqlite" {
			t.Fatalf("peer mark while flushing: %v", err)
		}
	}
	after := func() {
		if token == "" {
			t.Fatal("missing issue delete")
		}
		if peer.dialect == "sqlite" {
			if err := mark(); err != nil {
				t.Fatal(err)
			}
		}
		keys, err := queryStrings(ctx, peer.db, "SELECT record_key FROM record_journal_dirty WHERE workspace_key=? AND tx_id=? ORDER BY record_key", workspace, token)
		if err != nil || !slices.Equal(keys, []string{"jf0002", "jf0003"}) {
			t.Fatalf("peer marks=%v: %v", keys, err)
		}
		if _, err := peer.db.ExecContext(ctx, "DELETE FROM record_journal_dirty WHERE workspace_key=? AND tx_id=?", workspace, token); err != nil {
			t.Fatal(err)
		}
	}
	return during, after
}

func compareJournalFlush(t *testing.T, config DatabaseConfig, kept bool) {
	t.Helper()
	f := openJournalScaleDatabase(t, config)
	peer := openCaptureStore(t, config, config.RecordJournalCapture)
	t.Cleanup(func() { _ = peer.Close() })
	if f.dialect == "mysql" && (f.RecordJournalCapture() != config.RecordJournalCapture || f.db.appCapture.Load() && f.db.captureTriggers.Load() != kept) {
		t.Fatal("unexpected capture mode")
	}
	t.Run("writes", func(t *testing.T) {
		compareJournalFlushWrites(t, f, peer)
	})
	if f.dialect == "mysql" {
		t.Run("full-page-repeatable-read", func(t *testing.T) {
			checkJournalFlushPeer(t, f, peer, sql.LevelRepeatableRead)
		})
		t.Run("full-page-read-committed", func(t *testing.T) {
			checkJournalFlushPeer(t, f, peer, sql.LevelReadCommitted)
		})
	}
}

func compareJournalFlushWrites(t *testing.T, f scaleFixture, peer *SQLiteStore) {
	t.Helper()
	ws := f.data.Workspace
	issues := journalFlushIssues(f, 140)
	events := []string{"z-" + ws.URLKey, "a-" + ws.URLKey}
	head := scaleHead(t, f)
	before, err := f.cacheRevision(t.Context(), f.db, ws.URLKey, cacheKindIssues)
	if err != nil {
		t.Fatal(err)
	}
	run := func(points, commit, repeatable bool) journalFlushState {
		t.Helper()
		mark, checkPeer := journalPeerMarks(t, peer, ws.URLKey)
		ctx := t.Context()
		// Retryable epoch reads retain the ordinary point deletes, with
		// the same version join, savepoint, short tail and no commit hook.
		if points {
			ctx = WithRetryableEpochRead(ctx)
		}
		var ranges, singles int
		ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if !strings.HasPrefix(q, "DELETE") || !strings.Contains(q, "FROM record_journal_dirty") {
				return
			}
			if len(args) >= 4 && args[2] == "issues" {
				mark()
			}
			if q == deleteJournalDirtySQL {
				singles++
			}
			if strings.Contains(q, "record_key>=?") {
				ranges++
			}
		})
		opts := f.recordTxOptions()
		if repeatable {
			opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
		}
		tx, err := f.db.BeginTx(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// Establish the snapshot before capture creates any marks.
		var initial int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=?", ws.URLKey).Scan(&initial); err != nil || initial != 0 {
			t.Fatalf("initial marks=%d: %v", initial, err)
		}
		if written, err := f.writeIssueRecordBatch(ctx, tx, ws.URLKey, issues, f.data, nil); err != nil || len(written) != len(issues) {
			t.Fatalf("written=%d: %v", len(written), err)
		}
		for i, id := range events {
			row := domainEventRow{ID: id, Type: "issue.updated", AggregateID: issues[i].ID, WorkspaceID: ws.ID, WorkspaceKey: ws.URLKey, Payload: []byte("{}"), CreatedAt: formatStoredTime(issues[i].CreatedAt)}
			if _, err := insertDomainEvent(ctx, tx, row); err != nil {
				t.Fatal(err)
			}
		}
		var result journalFlushState
		rollback := errors.New("rollback after journal and counters")
		err = tx.commitChecked(nil, func() error {
			result = journalFlushSnapshot(t, tx, ws, events[0])
			if !commit {
				return rollback
			}
			return nil
		})
		if commit && err != nil || !commit && !errors.Is(err, rollback) {
			t.Fatalf("commit=%t: %v", commit, err)
		}
		checkPeer()
		// One history page, then 12 histories and 116 issues, then 24 issues.
		wantRanges, wantSingles := 3, 0
		if points {
			wantRanges, wantSingles = 0, 256
		}
		if repeatable && f.dialect == "mysql" {
			wantRanges, wantSingles = 0, 280
		}
		if ranges != wantRanges || singles != wantSingles {
			t.Fatalf("point path=%t: ranges=%d singles=%d", points, ranges, singles)
		}
		if len(result.dirty) != 0 || len(result.issues) != len(issues) || len(result.history) != len(issues) || len(result.change.Records) != 2*len(issues) || len(result.counts) == 0 ||
			!reflect.DeepEqual(result.events, [][]string{{events[0]}, {events[1]}}) || !reflect.DeepEqual(result.links, [][]string{{events[1]}, {events[0]}}) {
			t.Fatal("incomplete journal or incorrect event order")
		}
		if !commit {
			revision, err := f.cacheRevision(t.Context(), f.db, ws.URLKey, cacheKindIssues)
			if err != nil || revision != before || scaleHead(t, f) != head {
				t.Fatalf("rollback changed revision or journal head: %v", err)
			}
			var left int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=?", ws.URLKey).Scan(&left); err != nil || left != 0 {
				t.Fatalf("rollback left %d issues: %v", left, err)
			}
		}
		return result
	}
	if f.dialect != "sqlite" {
		if want, got := run(true, false, true), run(false, false, true); !reflect.DeepEqual(want, got) {
			t.Fatal("repeatable read differs from point flush")
		}
	}
	want := run(true, false, false)
	if got := run(false, false, false); !reflect.DeepEqual(want, got) {
		t.Fatal("rollback state differs from point flush")
	}
	if got := run(false, true, false); !reflect.DeepEqual(want, got) {
		t.Fatal("commit state differs from point flush")
	}
	if revision, err := f.cacheRevision(t.Context(), f.db, ws.URLKey, cacheKindIssues); err != nil || revision != before+1 {
		t.Fatalf("issue revision %d -> %d: %v", before, revision, err)
	}
	changes, _ := readAllChanges(t, f.SQLiteStore, ws.ID, head)
	if len(changes) != 1 {
		t.Fatalf("committed changes=%d", len(changes))
	}
	changes[0].TxID, changes[0].Seq = "", ""
	if !reflect.DeepEqual(changes[0], want.change) {
		t.Fatal("committed payload differs from point flush")
	}
}

func checkJournalFlushPeer(t *testing.T, f scaleFixture, peer *SQLiteStore, isolation sql.IsolationLevel) {
	t.Helper()
	// Reproduce the content index migration's upgrade from version 0 to 1.
	ws := f.data.Workspace.URLKey
	records := make([]contentRecordRow, 128)
	var args []any
	for i := range records {
		comment := domain.Comment{ID: fmt.Sprintf("jf-%d-%03d", isolation, i), CreatedAt: time.Unix(1, 0).UTC()}
		row, err := contentRecordRowFor(ws, "comment", "jf0000", comment)
		if err != nil {
			t.Fatal(err)
		}
		records[i] = row
		args = append(args, row.args()...)
	}
	values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?,?,0),", len(records)), ",")
	if _, err := f.db.ExecContext(t.Context(), contentRecordUpsertPrefix+values, args...); err != nil {
		t.Fatal(err)
	}
	var initial int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM record_journal_dirty").Scan(&initial); err != nil || initial != 0 {
		t.Fatalf("initial marks=%d: %v", initial, err)
	}

	var reads, points, ranges int
	var token string
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if q == deleteJournalDirtySQL {
			points++
		}
		if strings.Contains(q, "FROM record_journal_dirty") && strings.Contains(q, "record_key>=?") {
			ranges++
		}
		if !strings.HasPrefix(q, "SELECT d.workspace_key,d.field,d.record_key,d.source") || !strings.Contains(q, "FROM record_journal_dirty d") {
			return
		}
		reads++
		if reads != 2 {
			return
		}
		if points != 128 && ranges != 1 {
			t.Fatalf("incomplete page before peer insert: points=%d ranges=%d", points, ranges)
		}
		// The page delete has completed. The writer cannot commit until
		// this synchronous insert on the peer connection returns.
		token = args[0].(string) + "z"
		probe, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := peer.db.DB.ExecContext(probe, `INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source)
			VALUES(?,?,'issues','jf0000','issue_records')`, token, ws); err != nil {
			t.Fatalf("peer insert after full page: %v", err)
		}
	})
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: isolation})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := writeContentRecordRows(ctx, tx, records); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if reads != 2 {
		t.Fatalf("expected two dirty reads, got %d", reads)
	}
	result, err := peer.db.ExecContext(t.Context(), "DELETE FROM record_journal_dirty WHERE tx_id=? AND workspace_key=?", token, ws)
	if err != nil || rowsAffected(result) != 1 {
		t.Fatalf("expected one surviving peer mark: %v", err)
	}
	wantPoints, wantRanges := 0, 1
	if isolation == sql.LevelRepeatableRead {
		wantPoints, wantRanges = 128, 0
	}
	if points != wantPoints || ranges != wantRanges {
		t.Fatalf("points=%d ranges=%d", points, ranges)
	}
}

// A mark added while processing the first field invalidates the page.
// The newly marked key must appear in the next read, even inside the
// interval of issue IDs already selected.
func checkJournalPageFallbacks(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	issues := journalFlushIssues(f, 64)
	modes := []string{"changed", "missing", "hook", "repair", "budget"}
	if f.dialect == "sqlite" {
		modes = append(modes, "promotion")
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			if mode == "promotion" {
				ctx = context.WithValue(ctx, sqlitePromotionRetryKey{}, true)
			}
			var tx *sqlTx
			var ranges, hooks int
			added := false
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if !strings.HasPrefix(q, "DELETE") || !strings.Contains(q, "FROM record_journal_dirty") {
					return
				}
				if strings.Contains(q, "record_key>=?") {
					ranges++
				}
				if mode == "changed" && !added && len(args) >= 4 && args[2] == issueFieldHistoryKind {
					added = true
					if _, err := tx.ExecContext(t.Context(), "INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES(?,'issues','jf0003',2,1)", ws); err != nil {
						t.Fatal(err)
					}
					if _, err := tx.ExecContext(t.Context(), "INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES(?,?,'issues','jf0003','issue_records')", tx.journalToken, ws); err != nil {
						t.Fatal(err)
					}
				}
			})
			var err error
			tx, err = f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := f.writeIssueRecordBatch(ctx, tx, ws, issues, f.data, nil); err != nil {
				t.Fatal(err)
			}
			var event string
			switch mode {
			case "changed":
				event = scaleEvent(t, f, tx, []byte("{}"))
			case "missing":
				if _, err := tx.ExecContext(ctx, "DELETE FROM record_versions WHERE workspace_key=? AND field='issues' AND record_key=?", ws, issues[63].ID); err != nil {
					t.Fatal(err)
				}
			case "hook":
				f.setRecordJournalCommitHook(func(_ context.Context, _ *sqlTx, _ string, d []RecordDelta) error { hooks += len(d); return nil })
				defer f.setRecordJournalCommitHook(nil)
			case "repair":
				tx.journalRepair = true
			case "budget":
				// Admit the payload and range statements alone, but less
				// than the point deletes charged for this page.
				tx.maxTransactionBytes = tx.writtenBytes + 128*(len(deleteJournalDirtySQL)+len(ws))
			}
			err = tx.flushRecordJournal()
			if mode == "missing" {
				if !errors.Is(err, sql.ErrNoRows) || ranges != 0 {
					t.Fatalf("missing version: ranges=%d err=%v", ranges, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "budget" {
				if left := noticeResultRows(t, tx, tx.journalToken, "SELECT record_key FROM record_journal_dirty WHERE tx_id=?"); len(left) != 128 {
					t.Fatalf("deferred marks=%d", len(left))
				}
				return
			}
			if mode == "changed" {
				if !added || ranges != 1 {
					t.Fatalf("added=%v ranges=%d", added, ranges)
				}
				var raw []byte
				if err := tx.QueryRowContext(ctx, "SELECT j.payload FROM record_journal j JOIN record_journal_events e ON e.journal_id=j.id WHERE e.event_id=?", event).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var change CommittedChange
				if err := json.Unmarshal(raw, &change); err != nil || len(change.Records) != 129 || change.Records[128] != (RecordDelta{Key: RecordKey{"issues", "jf0003"}, Version: "2", Deleted: true}) {
					t.Fatal("late tombstone missing")
				}
			} else if ranges != 0 || mode == "hook" && hooks != 128 {
				t.Fatalf("ranges=%d hook records=%d", ranges, hooks)
			}
		})
	}
}

func TestJournalFlushDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	t.Run("fallbacks", checkJournalPageFallbacks)
	config := journalScaleDatabaseConfig(t)
	if config.Driver != "mysql" {
		compareJournalFlush(t, config, false)
		return
	}
	for _, mode := range []string{"triggers", "application", "overlap"} {
		t.Run(mode, func(t *testing.T) {
			config := preparationDatabase(t)
			if mode == "overlap" {
				prior := openCaptureStore(t, config, RecordJournalCaptureTriggers)
				if err := prior.Close(); err != nil {
					t.Fatal(err)
				}
			}
			config.RecordJournalCapture = RecordJournalCaptureApplication
			if mode == "triggers" {
				config.RecordJournalCapture = RecordJournalCaptureTriggers
			}
			compareJournalFlush(t, config, mode == "overlap")
		})
	}
}
