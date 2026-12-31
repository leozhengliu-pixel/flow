package store

import (
	"context"
	"fmt"
	"testing"

	"flow/api/internal/domain"
)

// Keep the target thread fixed. Each additional issue has one unrelated
// subscription, so a traversal of the installed directory is visible even
// when every SQL query selects a constant number of rows.
func TestCommentActionClaimReads(t *testing.T) {
	useProductionAggregateLookups(t)
	measure := func(size int) taskCostSample {
		t.Helper()
		config := journalScaleDatabaseConfig(t)
		f := seedDiscussionThread(t, openJournalScaleDatabase(t, config), true)
		var subscriptions []domain.ThreadSubscription
		for n := len(f.issues); n < size; {
			batch := make([]domain.Issue, min(500, size-n))
			for i := range batch {
				n++
				id := fmt.Sprintf("%s-%04d", f.issues[1].ID, n)
				batch[i] = domain.Issue{ID: id, Number: n, Identifier: fmt.Sprintf("DISC-%d", n),
					Title: "Other", Version: 1, Team: f.issues[1].Team, State: f.issues[1].State,
					Creator: f.actor, CreatedAt: f.at, UpdatedAt: f.at}
				subscriptions = append(subscriptions, domain.ThreadSubscription{ID: id + "-watch",
					IssueID: id, CommentID: id + "-root", UserID: f.watcher, State: "subscribed", CreatedAt: f.at, UpdatedAt: f.at})
			}
			if err := f.ImportIssues(t.Context(), f.ws, batch); err != nil {
				t.Fatal(err)
			}
		}
		repairDiscussionJournal(t, f)
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "discussion fixture"), f.ws, "test.discussion_directory", "", nil, func(data *domain.Bootstrap) error {
			data.ThreadSubscriptions = append(data.ThreadSubscriptions, subscriptions...)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		repairDiscussionJournal(t, f)
		var issues int
		if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=?", f.ws).Scan(&issues); err != nil || issues != size {
			t.Fatalf("fixture issues=%d want=%d: %v", issues, size, err)
		}
		f.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)

		// Only this view uses the counting pools. Preserve the writer's
		// capture mode and prepare SQLite statements on their own pool.
		db := taskCostDatabase(t, config, f.db)
		db.store, db.maxTransactionBytes = f.view, f.db.maxTransactionBytes
		db.captureTriggers.Store(f.db.captureTriggers.Load())
		db.boundedCatalog.Store(f.db.boundedCatalog.Load())
		f.view.db = db
		if f.dialect == "sqlite" {
			if err := f.view.ensureSQLiteRecordJournalCommit(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		var sample taskCostSample
		ctx := context.WithValue(scaleResourceOutputContext(t), taskCostKey{}, &sample)
		ctx = WithSQLStatementObserver(ctx, func(string) { sample.statements++ })
		defer metadataLogicalSpoolCounting.Store(metadataLogicalSpoolCounting.Load())
		count := CountMetadataReadsForTesting()
		before := count()
		err := writeTestCommentAction(ctx, f, false, nil)
		sample.spool = count().SpoolBytes - before.SpoolBytes
		sql := sample.sql()
		t.Logf("issues=%d statements=%d SQL rows=%d result bytes=%d metadata bytes=%d", size, sample.statements, sql.rows, sql.bytes, sample.spool)
		if err != nil || sql.rows == 0 || sample.statements == 0 {
			t.Fatalf("claim with %d issues: %v", size, err)
		}
		return sample
	}
	small, large := measure(50), measure(2000)
	if small.sql().rows != large.sql().rows || small.statements != large.statements || large.spool > small.spool {
		t.Errorf("claim reads changed from 50 to 2000 issues: SQL rows %d to %d, statements %d to %d, metadata bytes %d to %d",
			small.sql().rows, large.sql().rows, small.statements, large.statements, small.spool, large.spool)
	}
}
