package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/idgen"
)

func TestEventsNumbered(t *testing.T) {
	f := journalScaleDatabase(t)
	if !f.RecordJournalReady() {
		t.Fatal("test requires journal numbering")
	}
	check := func(db domainEventExecer, ids []string, ready, want bool, statements int) {
		t.Helper()
		calls := 0
		ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
			calls++
			if !strings.Contains(query, "FROM domain_events WHERE seq IS NULL") ||
				strings.Contains(query, "FROM record_journal WHERE seq IS NULL") != ready {
				t.Errorf("wrong numbering check: %s", query)
			}
			if len(args) > 2*sequencingBatch || (ready && (len(args)%2 != 0 || !slices.Equal(args[:len(args)/2], args[len(args)/2:]))) {
				t.Errorf("unbounded or mismatched numbering keys: %d", len(args))
			}
		})
		got, err := eventsNumbered(ctx, db, ids)
		if err != nil || got != want || calls != statements {
			t.Fatalf("numbered=%t want=%t statements=%d want=%d err=%v", got, want, calls, statements, err)
		}
	}

	event, journal, retired := idgen.New("evt_"), idgen.New("rj_"), idgen.New("gone_")
	check(f.db, []string{retired}, true, true, 1)
	check(f.db, nil, true, true, 0)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Only this transaction sees these holes. A probe escaping to the pool
	// would incorrectly report that the events had already been covered.
	workspace := idgen.New("numbering_")
	exec("INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id) VALUES(?,'test.numbering','batch',?,'',?)", event, []byte("{}"), workspace)
	exec("INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,NULL,'0',?,'')", journal, workspace, []byte("{}"))
	check(tx, []string{retired, event}, true, false, 1)
	check(tx, []string{journal, retired}, true, false, 1)
	check(tx, []string{retired}, true, true, 1)
	legacy := &sqlTx{Tx: tx.Tx, dialect: tx.dialect}
	check(legacy, []string{journal}, false, true, 1)
	check(legacy, []string{event}, false, false, 1)
	ids := append(slices.Repeat([]string{retired}, sequencingBatch), journal)
	check(tx, ids, true, false, 2)
	exec("UPDATE record_journal SET seq=1 WHERE id=?", journal)
	check(tx, ids, true, true, 2)
	check(tx, []string{journal, event}, true, false, 1)
	exec("UPDATE domain_events SET seq=1 WHERE id=?", event)
	check(tx, []string{event, retired, journal}, true, true, 1)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if ok, err := eventsNumbered(canceled, tx, []string{event}); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled preflight returned covered=%t err=%v", ok, err)
	}
}
