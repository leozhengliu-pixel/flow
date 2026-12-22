package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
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

func TestSearchJournalStatus(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	workspace, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	if got, err := f.SearchJournalStatus(ctx, workspace, id); !errors.Is(err, ErrRecordJournalUnavailable) || got != (SearchJournalStatus{}) {
		t.Fatal("unenrolled workspace returned a position", err)
	}
	c := seedSearchJournalCheckpoint(t, f)
	f.db.SetMaxOpenConns(1)
	sample := func() SearchJournalStatus {
		t.Helper()
		calls := 0
		run := WithSQLStatementObserver(ctx, func(query string) {
			calls++
			if strings.Contains(query, "payload") {
				t.Error("sample reads payloads")
			}
		})
		got, err := f.SearchJournalStatus(run, workspace, id)
		if err != nil || got.Generation != c.generation || calls != 1 {
			t.Fatalf("sample calls=%d err=%v", calls, err)
		}
		return got
	}
	if got := sample(); got.Applied != c.after || got.Head != c.after || got.Numbered != 0 || got.Pending || !got.NextCreated.IsZero() {
		t.Fatal("idle sample indicates work")
	}
	const key = "status-project"
	putSearchFixture(t, f, "projects", key, domain.Project{ID: key, Name: "Kestrel"})
	head := issueSearchCursor(t, f)
	if got := sample(); got.Head != head.after || got.Applied != c.after || got.Numbered != 1 || got.Pending || got.NextCreated.IsZero() {
		t.Fatal("wrong numbered backlog")
	}
	for _, mode := range []string{"generation", "rules", "fence", "binding", "coverage", "pruned", "missing", "duplicate", "pending"} {
		t.Run(mode, func(t *testing.T) {
			tx := issueSearchApplyTx(t, f)
			defer tx.Rollback()
			exec := func(statement string, args ...any) {
				t.Helper()
				if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
					t.Fatal(err)
				}
			}
			want := errSearchJournalRebuild
			switch mode {
			case "generation", "rules", "fence":
				exec("UPDATE search_journal_checkpoints SET "+mode+"='' WHERE workspace_id=?", id)
			case "binding":
				exec("UPDATE search_journal_checkpoints SET bound_key='moved' WHERE workspace_id=?", id)
				want = ErrRecordJournalUnavailable
			case "coverage":
				exec("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", workspace)
				want = ErrRecordJournalCoverage
			case "pruned":
				exec("UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?", id)
			case "missing":
				exec("DELETE FROM record_journal WHERE workspace_id=? AND seq=?", id, head.after)
				want = ErrRecordJournalCoverage
			case "duplicate", "pending":
				var seq any = head.after
				if mode == "pending" {
					seq = nil
				}
				exec(`INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,?,?,?,?)`,
					idgen.New("status_"), id, seq, c.generation+":1", []byte("{}"), formatStoredTime(time.Now()))
				want = ErrRecordJournalCoverage
			}
			got, err := f.searchJournalStatus(ctx, tx, workspace, id)
			if mode == "pending" && f.dialect != "sqlite" {
				if err != nil || !got.Pending || got.Numbered != 1 {
					t.Fatalf("missing unnumbered warning, err=%v", err)
				}
				return
			}
			if !errors.Is(err, want) || got != (SearchJournalStatus{}) {
				t.Fatalf("invalid sample got err=%v want=%v", err, want)
			}
		})
	}
	readSearchCopyFixture(t, f, "projects", key).install(t, f, "projects", key)
	if ok, err := f.consumeSearchJournal(ctx, c); err != nil || !ok {
		t.Fatalf("failed to consume backlog: %v", err)
	}
	if got := sample(); got.Applied != head.after || got.Numbered != 0 || got.Pending || !got.NextCreated.IsZero() {
		t.Fatal("backlog did not drain")
	}
}
