package store

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

// The same write commits two domain events and one record-journal marker.
// Only the network databases run a separate numbering transaction.
func TestSequencingMetricsCommit(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	head, err := strconv.ParseInt(scaleHead(t, f), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	before := ColdMetricsSnapshot()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	journalScalePut(t, tx, f.data.Workspace.URLKey, "projects", "p09-project", map[string]string{"id": "p09-project", "name": "Sequencing"})
	first := scaleEvent(t, f, tx, []byte("{}"))
	second := scaleEvent(t, f, tx, []byte("{}"))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after := ColdMetricsSnapshot()
	if a, b := f.DomainEventSeq(ctx, first), f.DomainEventSeq(ctx, second); a < 1 || b != a+1 {
		t.Fatalf("event sequence %d then %d", a, b)
	}
	// Both events must share exactly one new journal marker, including
	// when SQLite advances its head inside the small commit trigger.
	want := strconv.FormatInt(head+1, 10)
	if got := scaleHead(t, f); got != want {
		t.Fatalf("journal head=%s want=%s", got, want)
	}
	for _, id := range []string{first, second} {
		if got, err := f.RecordJournalEventSeq(ctx, id); err != nil || got != want {
			t.Fatalf("journal cursor=%s want=%s err=%v", got, want, err)
		}
	}
	assert := sequencingAssertions(t, before, after)
	if f.dialect == "sqlite" {
		assert("journalHeadSQL.count", 0)
		assert("postCommit.count", 0)
		assert("lockCall.count", 0)
		return
	}
	assert("postCommit.count", 1)
	assert("lockCall.count", 1)
	assert("exclusive.count", 1)
	assert("batchRows", 3)
	assert("batchCommits", 1)
	if f.dialect == "postgres" {
		assert("postgresBatchSQL.count", 1)
		assert("journalHeadSQL.count", 0)
	} else {
		assert("journalHeadSQL.count", 1)
		assert("postgresBatchSQL.count", 0)
	}
}

func sequencingAssertions(t *testing.T, before, after map[string]int64) func(string, int64) {
	return func(key string, want int64) {
		t.Helper()
		key = "sequencing." + key
		value, present := after[key]
		if !present || value-before[key] != want {
			t.Errorf("%s present=%v delta=%d, want %d", key, present, value-before[key], want)
		}
	}
}

func TestSequencingMetricsPercentiles(t *testing.T) {
	var h sequencingLatency
	before, delta := map[string]int64{}, map[string]int64{}
	h.observe(time.Minute)
	h.snapshot(before, "lockCall")
	check := func(percentile int, want time.Duration) {
		t.Helper()
		got, ok := SequencingPercentile(delta, "lockCall", percentile)
		if got != want || ok != (want != 0) {
			t.Fatalf("p%d = %v, %t, want %v", percentile, got, ok, want)
		}
	}
	snapshot := func() {
		h.snapshot(delta, "lockCall")
		for key, n := range before {
			delta[key] -= n
		}
	}
	snapshot()
	check(99, 0)
	for range 95 {
		h.observe(time.Microsecond)
	}
	for range 4 {
		h.observe(time.Microsecond + 1)
	}
	h.observe(70 * time.Second)
	snapshot()
	check(95, time.Microsecond)
	check(99, 2*time.Microsecond)
	check(100, 0)
	delta["sequencing.lockCall.count"]--
	check(95, 0)
	snapshot()
	delta["sequencing.lockCall.bucket27"] = -1
	check(95, 0)
	snapshot()
	delete(delta, "sequencing.lockCall.bucket22")
	check(95, 0)
}

func TestSequencingMetricsContention(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect == "sqlite" {
		t.Skip("no post-commit numbering transaction")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	workspace := f.data.Workspace.ID
	if f.dialect == "mysql" {
		// Make sure the row is durable before the holder takes its lock.
		if _, err := f.db.ExecContext(ctx, `INSERT INTO workspace_event_seq(workspace_id,head,pruned) VALUES(?,0,0) ON CONFLICT DO NOTHING`, workspace); err != nil {
			t.Fatal(err)
		}
	}
	holder, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	holder.numbering = true
	if ok, _, err := holder.lockNumbering(ctx, workspace, numberingWait); err != nil || !ok {
		t.Fatalf("holder acquired=%t err=%v", ok, err)
	}
	// The competing transaction must first fail to acquire the exclusive
	// lock. Release the peer just before the shared request, without sleeps.
	released := false
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "FOR SHARE") || strings.Contains(query, "pg_advisory_xact_lock_shared") {
			if err := holder.Rollback(); err != nil {
				t.Error(err)
			}
			released = true
		}
	})
	before := ColdMetricsSnapshot()
	rows, covered, err := f.db.sequenceWorkspaceBatch(ctx, workspace, []string{idgen.New("evt_")}, numberingTry)
	if err != nil || !released || !covered || rows != 0 {
		t.Fatalf("released=%t covered=%t rows=%d err=%v", released, covered, rows, err)
	}
	assert := sequencingAssertions(t, before, ColdMetricsSnapshot())
	assert("lockMisses", 1)
	assert("lockCall.count", 1)
	assert("exclusive.count", 0)
	assert("batchCommits", 0)
	assert("batchErrors", 0)
}

func TestSequencingMetricsFailedBatchAndRescue(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect == "sqlite" {
		t.Skip("no post-commit numbering transaction")
	}
	ctx := t.Context()
	workspace, orphan := f.data.Workspace.ID, idgen.New("evt_")
	if _, err := f.db.ExecContext(ctx, `INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id) VALUES(?,?,?,?,?,?)`, orphan, "issue.updated", "orphan", []byte("{}"), time.Now().UTC().Format(time.RFC3339Nano), workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)`, workspace, orphan, 0); err != nil {
		t.Fatal(err)
	}
	// Cancel at the first queue read, after taking the exclusive lock.
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupted = WithSQLStatementObserver(interrupted, func(query string) {
		if strings.Contains(query, "WITH queued AS MATERIALIZED") || strings.Contains(query, "SELECT q.order_id") {
			cancel()
		}
	})
	before := ColdMetricsSnapshot()
	if err := f.rescueStaleSequencing(interrupted, workspace); err == nil {
		t.Fatal("expected canceled rescue")
	}
	failed := ColdMetricsSnapshot()
	assert := sequencingAssertions(t, before, failed)
	assert("batchErrors", 1)
	assert("lockErrors", 0)
	assert("exclusive.count", 1)
	assert("batchCommits", 0)
	assert("batchRows", 0)
	assert("rescues", 1)
	assert("rescueErrors", 1)
	for range 2 {
		if err := f.rescueStaleSequencing(ctx, workspace); err != nil {
			t.Fatal(err)
		}
	}
	assert = sequencingAssertions(t, failed, ColdMetricsSnapshot())
	assert("rescues", 1)
	assert("rescueErrors", 0)
	assert("batchRows", 1)
	assert("batchSize.bucket1", 1)
	assert("batchCommits", 1)
	assert("postCommit.count", 0)
	if f.DomainEventSeq(ctx, orphan) < 1 {
		t.Fatal("orphan still unnumbered")
	}
}

// A missing row needs creation and a new locking read. Once present, the
// numbering transaction must use the head from its first exclusive read.
func TestSequencingLockedHead(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "mysql" {
		t.Skip("MySQL row lock")
	}
	ctx := t.Context()
	ws := idgen.New("numbering_")
	defer f.db.ExecContext(ctx, "DELETE FROM domain_event_sequencing WHERE workspace_id=?", ws)
	defer f.db.ExecContext(ctx, "DELETE FROM domain_events WHERE workspace_id=?", ws)
	defer f.db.ExecContext(ctx, "DELETE FROM workspace_event_seq WHERE workspace_id=?", ws)
	for i, mode := range []numberingMode{numberingTry, numberingTry, numberingWait} {
		id := idgen.New("evt_")
		if _, err := f.db.ExecContext(ctx, "INSERT INTO domain_events(id,event_type,aggregate_id,payload,created_at,workspace_id) VALUES(?,?,?,?,?,?)", id, "issue.updated", "counter", []byte("{}"), time.Now().UTC().Format(time.RFC3339Nano), ws); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, "INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", ws, id, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		reads := 0
		probe := WithSQLStatementObserver(ctx, func(q string) {
			if strings.HasPrefix(q, "SELECT head FROM workspace_event_seq WHERE workspace_id=? FOR UPDATE") {
				reads++
			}
		})
		rows, covered, err := f.db.sequenceWorkspaceBatch(probe, ws, []string{id}, mode)
		if err != nil || covered || rows != 1 {
			t.Fatalf("batch %d rows=%d covered=%t err=%v", i, rows, covered, err)
		}
		got := f.DomainEventSeq(ctx, id)
		t.Logf("batch %d seq=%d exclusive reads=%d", i, got, reads)
		want := 1
		if i == 0 {
			want = 3 // skipped row, absent row, then newly created row
		}
		if got != int64(i+1) || reads != want {
			t.Errorf("want seq=%d and %d exclusive reads", i+1, want)
		}
	}
}
