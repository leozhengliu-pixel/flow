package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

func TestSearchJournalPoll(t *testing.T) {
	for _, test := range []struct {
		enrolled, progress, failed bool
		delay                      time.Duration
	}{
		{false, false, false, time.Second},
		{true, false, false, 250 * time.Millisecond},
		{true, true, false, 0},
		{true, true, true, 250 * time.Millisecond},
		{false, false, true, 250 * time.Millisecond},
	} {
		if delay := searchJournalPollDelay(test.enrolled, test.progress, test.failed); delay != test.delay {
			t.Fatalf("poll delay %s want %s", delay, test.delay)
		}
	}
	f := journalScaleDatabase(t)
	f.db.SetMaxOpenConns(1)
	ctx := t.Context()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	f.RunSearchJournal(cancelled, func(error) { t.Fatal("reported cancellation") })
	// Keep synthetic certificates in a test-only range. Remove them by
	// exact key on shared integration databases.
	prefix := idgen.New("poll_")
	for i := 0; i <= searchJournalPollSize; i++ {
		id := fmt.Sprintf("%s_%03d", prefix, i)
		seq := 0
		if i == searchJournalPollSize {
			seq = 1
		}
		_, err := f.db.ExecContext(ctx, `INSERT INTO search_journal_checkpoints(workspace_id,bound_key,generation,rules,applied_seq,fence)
			VALUES(?,'test','test','test',?,'test')`, id, seq)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := f.db.ExecContext(ctx, `DELETE FROM search_journal_checkpoints WHERE workspace_id=?`, id); err != nil {
				t.Error(err)
			}
		}()
	}
	calls := 0
	run := WithSQLStatementObserver(ctx, func(query string) {
		calls++
		if strings.Contains(query, "payload") {
			t.Error("poll reads payloads")
		}
	})
	page, err := f.pollSearchJournal(run, prefix)
	if err != nil || calls != 1 || !page.full || page.end != fmt.Sprintf("%s_%03d", prefix, searchJournalPollSize-1) || len(page.due) != 0 {
		t.Fatalf("quiet page calls=%d full=%t due=%d err=%v", calls, page.full, len(page.due), err)
	}
	page, err = f.pollSearchJournal(run, page.end)
	if err != nil || calls != 2 || len(page.due) == 0 || page.due[0].workspaceID != fmt.Sprintf("%s_%03d", prefix, searchJournalPollSize) {
		t.Fatalf("next page calls=%d due=%d err=%v", calls, len(page.due), err)
	}
}
