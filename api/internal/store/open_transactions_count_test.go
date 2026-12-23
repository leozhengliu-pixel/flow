package store

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
)

func TestOpenTransactionsAreCountedPerAsker(t *testing.T) {
	s := journalScaleDatabase(t)
	arrived := time.Now()
	ctx, logged := LogRequest(coordination.WithRoute(t.Context(), "GET /counted"), "GET /counted", arrived)
	reads, writes := openReads.Load(), openWrites.Load()
	read, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		t.Fatal(err)
	}
	write, err := s.db.BeginTx(WithWriteSlotKind(ctx, "PATCH", "/api/projects/x"), s.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	if openReads.Load() != reads+1 || openWrites.Load() != writes+1 {
		t.Fatalf("open %d and %d, want one more than %d and %d", openReads.Load(), openWrites.Load(), reads, writes)
	}
	var one int
	for _, tx := range []*sqlTx{read, write} {
		if err := tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
			t.Fatal(err)
		}
		if err := tx.Tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil { // as the journal does
			t.Fatal(err)
		}
	}
	if err := write.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = write.Rollback()
	_ = read.Rollback()
	_ = read.Rollback()
	if err := s.db.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Fatal(err)
	}
	if openReads.Load() != reads || openWrites.Load() != writes {
		t.Fatalf("open %d and %d, want %d and %d again", openReads.Load(), openWrites.Load(), reads, writes)
	}
	got := SaveCounts()
	for _, mode := range []string{"read", "write"} {
		name := "save.openTx|" + mode + "|GET /counted|TestOpenTransactionsAreCountedPerAsker<testing.tRunner|"
		if got[name+"count"] != 1 || got[name+"statements"] != 2 || got[name+"sql"] <= 0 || got[name+"sinceFirst"] < got[name+"sql"] || got[name+"open"] < got[name+"sinceFirst"] {
			found := []string{}
			for key := range got {
				if strings.HasPrefix(key, "save.openTx|") {
					found = append(found, key)
				}
			}
			t.Fatalf("%s: count %d, statements %d, sql %d, since the first statement %d, open %d; names %v", mode, got[name+"count"], got[name+"statements"], got[name+"sql"], got[name+"sinceFirst"], got[name+"open"], found)
		}
		if OpenTransactionsNow()["now.openTx.longest|"+strings.TrimSuffix(strings.TrimPrefix(name, "save.openTx|"), "|")] < got[name+"open"] {
			t.Fatalf("%s: the longest transaction is shorter than the only one", mode)
		}
	}
	if got["save.openTx|single|GET /counted||count"] != 1 {
		t.Fatal("the single statement was not counted once")
	}
	if s.dialect != "sqlite" && (got["save.writeSlots.project.update.hold.statements"] < 2 || got["save.writeSlots.project.update.hold.sql"] <= 0 || got["save.writeSlots.project.update.hold.end"] <= 0) {
		t.Fatal("the hold of the write slot was not divided")
	}
	logged()
	var log strings.Builder
	WriteOpenLog(&log, arrived.UnixNano())
	kinds := map[string]int{}
	for _, line := range strings.Split(log.String(), "\n") {
		if fields := strings.Fields(line); len(fields) == 12 && fields[2] == strconv.FormatInt(openRequest(ctx), 10) {
			kinds[fields[0]]++
		}
	}
	if kinds["r"] != 1 || kinds["w"] != 1 || kinds["s"] != 1 || kinds["h"] != 1 {
		t.Fatalf("logged %v, want one read, write, single statement and request", kinds)
	}
}

func TestSnapshotMarksTheSharedPart(t *testing.T) {
	f := journalScaleDatabase(t)
	tx, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	read := &IssueReadSnapshot{store: f.SQLiteStore, tx: tx, ctx: t.Context()}
	var one int
	query := func() {
		t.Helper()
		if err := tx.QueryRowContext(t.Context(), `SELECT 1`).Scan(&one); err != nil {
			t.Fatal(err)
		}
	}
	query()
	read.MarkCommonEnd()
	common := tx.common
	query()
	read.MarkCommonEnd() // a second authorization of the same snapshot
	if common <= 0 || tx.common != common || tx.commonStatements != 1 {
		t.Fatalf("shared part %d then %d with %d statements", common, tx.common, tx.commonStatements)
	}
	if _, err := read.WriteAuthority("nobody", "no-session", time.Hour, nil); err == nil {
		t.Fatal("an unknown session has an authority")
	}
	if tx.extra <= 0 || tx.extraStatements != 1 {
		t.Fatalf("repeated part %d with %d statements", tx.extra, tx.extraStatements)
	}
}
