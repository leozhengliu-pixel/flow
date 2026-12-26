package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func TestSmallRecordSnapshotBase(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	for _, opt := range []*sql.TxOptions{nil, metadataReadOptions(f.dialect)} {
		func() {
			tx, err := f.db.BeginTx(ctx, opt)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var calls int
			counted := WithSQLStatementObserver(ctx, func(string) { calls++ })
			got, err := tx.smallRecordBase(counted, ws, true)
			want, other := readMetadataStamp(ctx, tx, ws)
			n := 2
			if tx.repeatableRead || tx.dialect == "sqlite" {
				n = 1
			}
			if err != nil || other != nil || got != want || calls != n {
				t.Fatalf("base mismatch or query count=%d want=%d err=%v %v", calls, n, err, other)
			}
			if _, err = tx.smallRecordBase(ctx, ws+"-absent", true); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("absent key: %v", err)
			}
			source, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			owner := &ResourceRead{store: view}
			defer owner.Close()
			a := newSmallRecordAttempt(view, tx, owner, ws, got, source)
			for _, summary := range []bool{false, true} {
				if !summary || !tx.repeatableRead {
					a.base.revision = -1
				} else {
					a.base = got
				}
				sum := false
				observe := WithSQLStatementObserver(ctx, func(s string) { sum = sum || strings.Contains(s, "workspace_cache_revisions") })
				fence, err := a.readProjectResourceFence(observe, summaryProjectID, summary)
				if err != nil || fence == nil || fence.revision != want.revision || sum == (summary && tx.repeatableRead) {
					t.Fatalf("summary=%v fixed=%v sum=%v err=%v", summary, tx.repeatableRead, sum, err)
				}
			}
		}()
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, key := range []string{ws, ws + "-absent"} {
		if _, err := tx.ExecContext(ctx, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", key); err != nil {
			t.Fatal(err)
		}
		// Exercise both query shapes on the same private, rolled-back fixture.
		for _, fixed := range []bool{false, true} {
			tx.repeatableRead = fixed
			if _, err := tx.smallRecordBase(ctx, key, true); !errors.Is(err, ErrRecordJournalCoverage) {
				t.Fatalf("fixed=%v coverage: %v", fixed, err)
			}
			tx.repeatableRead = false
		}
	}
}
