//go:build loadtest

package store

import (
	"strconv"
	"testing"
)

// Pause writer A at its durable commit. Writer B can then cover both
// writers' pending rows in one batch before A resumes. SQLite already
// numbered A in the original transaction.
func TestSequencingMetricsOverlappingCommits(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	startWrite := func(project string) (*sqlTx, string) {
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		journalScalePut(t, tx, f.data.Workspace.URLKey, "projects", "p09-project", map[string]string{"id": "p09-project", "name": project})
		return tx, scaleEvent(t, f, tx, []byte("{}"))
	}
	head, err := strconv.ParseInt(scaleHead(t, f), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	before := ColdMetricsSnapshot()
	a, first := startWrite("first")
	var second string
	f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
		if tx == a {
			b, event := startWrite("second")
			second = event
			if err := b.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	}})
	defer f.db.commitHooks.Store(nil)
	if err := a.Commit(); err != nil {
		t.Fatal(err)
	}
	assert := sequencingAssertions(t, before, ColdMetricsSnapshot())
	if x, y := f.DomainEventSeq(ctx, first), f.DomainEventSeq(ctx, second); x < 1 || y != x+1 {
		t.Fatalf("overlapping sequences %d then %d", x, y)
	}
	if got := scaleHead(t, f); got != strconv.FormatInt(head+2, 10) {
		t.Fatalf("journal head=%s want=%d", got, head+2)
	}
	if f.dialect == "sqlite" {
		// SQLite commits both via the small journal trigger.
		for i, id := range []string{first, second} {
			want := strconv.FormatInt(head+int64(i)+1, 10)
			if got, err := f.RecordJournalEventSeq(ctx, id); err != nil || got != want {
				t.Fatalf("journal cursor=%s want=%s err=%v", got, want, err)
			}
		}
		assert("journalHeadSQL.count", 0)
		assert("batchCommits", 0)
		return
	}
	assert("postCommit.count", 2)
	assert("batchRows", 4)
	assert("batchSize.bucket3", 1)
	if f.dialect == "postgres" {
		// Writer A takes a second exclusive turn on an empty queue.
		assert("batchSize.bucket0", 1)
		assert("batchCommits", 2)
	} else {
		// MySQL notices the peer's work in its preflight query.
		assert("batchCommits", 1)
		assert("journalHeadSQL.count", 1)
	}
}
