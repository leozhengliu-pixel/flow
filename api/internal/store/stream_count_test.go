package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestStreamSQLSeparatesPoolWaitFromTheStatement(t *testing.T) {
	for driver, repo := range textLimitStores(t) {
		t.Run(driver+" main", func(t *testing.T) { testStreamSQLWait(t, repo.db, t.Context(), false) })
		if repo.db.critical != nil {
			t.Run(driver+" critical", func(t *testing.T) { testStreamSQLWait(t, repo.db, repo.db.withCriticalReads(t.Context()), true) })
		}
	}
}

func testStreamSQLWait(t *testing.T, db *sqlDatabase, base context.Context, critical bool) {
	var counts StreamSQL
	ctx := WithStreamSQL(base, &counts)
	got, other := &counts.Main, &counts.Critical
	if critical {
		got, other = other, got
	}
	read := func(ctx context.Context) error {
		var key string
		err := db.QueryRowContext(ctx, `SELECT ? WHERE 1=?`, "same text", 1).Scan(&key)
		if err == nil && key != "same text" {
			t.Errorf("argument became %q", key)
		}
		return err
	}
	if err := read(ctx); err != nil {
		t.Fatal(err)
	}
	if got.Statements.Load() != 1 || got.Wait.Load() >= got.Nanos.Load() || got.Nanos.Load() == 0 {
		t.Fatalf("free pool: statements %d wait %d of %d", got.Statements.Load(), got.Wait.Load(), got.Nanos.Load())
	}
	pool := db.queryPool(base, "SELECT 1")
	previous := pool.Stats().MaxOpenConnections
	pool.SetMaxOpenConns(1)
	defer pool.SetMaxOpenConns(previous)
	held, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	before := got.Wait.Load()
	time.AfterFunc(150*time.Millisecond, func() { _ = held.Close() })
	if err := read(ctx); err != nil {
		t.Fatal(err)
	}
	if wait := time.Duration(got.Wait.Load() - before); wait < 120*time.Millisecond {
		t.Fatalf("busy pool: waited %v", wait)
	}
	if held, err = pool.Conn(t.Context()); err != nil {
		t.Fatal(err)
	}
	before, total := got.Wait.Load(), got.Nanos.Load()
	short, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	err = read(short)
	cancel()
	_ = held.Close()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("the statement got a held connection", err)
	}
	if wait := got.Wait.Load() - before; wait < int64(60*time.Millisecond) || wait != got.Nanos.Load()-total {
		t.Fatalf("a statement without a connection waited %d of %d", wait, got.Nanos.Load()-total)
	}
	if other.Statements.Load() != 0 || counts.Blind.Load() != 0 {
		t.Fatal("the statement was counted for the wrong pool")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var one int
	if err := tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil || counts.Begins.Load() != 1 || counts.Tx.Load() == 0 {
		t.Fatal("the transaction was not counted", err)
	}
}

// Every attempt is prepared once, and every attempt after the first follows a
// counted retry. A test calls the attempt loop only through the store.
func checkSaveCounts(t *testing.T, before map[string]int64) {
	got := SaveCounts()
	for name, value := range before {
		got[name] -= value
	}
	t.Logf("saves %v", got)
	total := func(prefix string) (n int64) {
		for name, value := range got {
			if strings.HasPrefix(name, prefix) && !strings.HasSuffix(name, ".nanos") {
				n += value
			}
		}
		return n
	}
	if total("save.requests.") == 0 || total("save.attempts.") > total("save.requests.")+total("save.retry.") || total("save.prepare.") != total("save.attempts.") {
		t.Errorf("requests %d, retries %d, attempts %d, prepared %d", total("save.requests."), total("save.retry."), total("save.attempts."), total("save.prepare."))
	}
	if total("save.commit.") != got["save.prepare.ok"] {
		t.Errorf("prepared %d, committed or failed %d", got["save.prepare.ok"], total("save.commit."))
	}
	var ended int64
	for name, value := range got {
		if strings.HasPrefix(name, "save.stage.") && strings.Contains(name, ".ended.") && !strings.HasSuffix(name, ".nanos") {
			ended += value
		}
	}
	if ended == 0 || ended != got["save.stage.begin.entered"] || got["save.stage.catalog.entered"] == 0 || got["save.stage.install.ended.ok"] == 0 {
		t.Errorf("transactions %d, ended %d, at the catalog %d, committed %d", got["save.stage.begin.entered"], ended, got["save.stage.catalog.entered"], got["save.stage.install.ended.ok"])
	}
}

// Every transaction ends in one stage, and one that fails in the journal is
// not counted for the stage around it.
func TestStreamSaveStagesKeepWhereTheyEnded(t *testing.T) {
	before := SaveCounts()
	diff := func(name string) int64 { return SaveCounts()[name] - before[name] }
	stages := newSaveStages(true)
	stages.enter("finish")
	if left := stages.enter("journal"); left != "finish" {
		t.Fatalf("left %q", left)
	}
	stages.enter("catalog")
	stages.end(residentFallback(residentSaveBeforeCommitDeadline))
	if diff("save.stage.catalog.ended.document-transaction-deadline") != 1 || diff("save.stage.finish.ended.document-transaction-deadline") != 0 ||
		diff("save.stage.begin.entered") != 1 || diff("save.stage.finish.entered") != 1 {
		t.Errorf("stages %v", SaveCounts())
	}
	var none *saveStages
	none.enter(none.enter("rows"))
	none.end(nil)
	if newSaveStages(false) != nil {
		t.Error("another writer was counted")
	}
}

func TestStreamSaveCountersBalance(t *testing.T) {
	before := SaveCounts()
	t.Run("TestDocumentPointFallbackReasons", TestDocumentPointFallbackReasons)
	t.Run("TestDocumentSaveRejectsRevokedSessionBeforeCommit", TestDocumentSaveRejectsRevokedSessionBeforeCommit)
	t.Run("TestDocumentPointStoredRowFallbackReasons", TestDocumentPointStoredRowFallbackReasons)
	t.Run("TestDocumentPointConcurrentFallbackReasons", TestDocumentPointConcurrentFallbackReasons)
	t.Run("TestDocumentSaveRechecksCollaborationLookupsBeforeCommit", TestDocumentSaveRechecksCollaborationLookupsBeforeCommit)
	t.Run("TestDocumentSaveIgnoresOtherDocumentRevision", TestDocumentSaveIgnoresOtherDocumentRevision)
	t.Run("TestDocumentSaveMySQLCommitAllowsJournalLatency", TestDocumentSaveMySQLCommitAllowsJournalLatency)
	t.Run("TestDocumentSaveStaleInstalledSourceRefusesScopedWriter", TestDocumentSaveStaleInstalledSourceRefusesScopedWriter)
	t.Run("TestDocumentSaveRechecksMembershipBeforeCommit", TestDocumentSaveRechecksMembershipBeforeCommit)
	t.Run("TestDocumentSaveAuthorizationDeadline", TestDocumentSaveAuthorizationDeadline)
	t.Run("TestDocumentSaveAccessPools", TestDocumentSaveAccessPools)
	t.Run("TestDocumentSaveAcrossProjectSummary", TestDocumentSaveAcrossProjectSummary)
	t.Run("TestDocumentSaveConcurrentRecords", TestDocumentSaveConcurrentRecords)
	checkSaveCounts(t, before)
	if SaveCounts()["save.scan-prepare.ok"] == before["save.scan-prepare.ok"] {
		t.Error("no project scan was counted")
	}
}
