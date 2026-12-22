package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// See docs/architecture/search-journal.md for the baseline and publication rules.
type searchJournalCheckpoint struct {
	searchJournalCursor
	rules, fence string
}

func (s *SQLiteStore) searchJournalRules() string {
	const issueProjection = "identifier-title-description-1"
	return metadataFingerprint([]byte(s.metadataSearchRules() + "\x00" + searchContentFoldRevision + "\x00" + issueProjection))
}

const searchJournalPollSize = 32

// Read a bounded key range even when thousands of enrolled workspaces
// are idle. Close the result before starting any transaction (single-
// connection pools). A pending marker alone also warrants a rescue.
type searchJournalPoll struct {
	end  string
	full bool
	due  []searchJournalCheckpoint
}

func (s *SQLiteStore) pollSearchJournal(ctx context.Context, after string) (searchJournalPoll, error) {
	id := recordJournalIdentity(s.db, "c.workspace_id")
	rows, err := s.db.QueryContext(ctx, `SELECT c.workspace_id,c.bound_key,c.generation,c.applied_seq,c.rules,c.fence,
		(c.applied_seq<>COALESCE(h.head,0) OR EXISTS(SELECT 1 FROM record_journal j WHERE j.workspace_id=`+id+` AND j.seq IS NULL))
		FROM search_journal_checkpoints c
		LEFT JOIN workspace_record_journal_heads h ON h.workspace_id=`+id+`
		WHERE c.workspace_id>? ORDER BY c.workspace_id LIMIT ?`, after, searchJournalPollSize)
	if err != nil {
		return searchJournalPoll{}, err
	}
	defer rows.Close()
	var page searchJournalPoll
	n := 0
	for rows.Next() {
		var c searchJournalCheckpoint
		var due bool
		if err := rows.Scan(&c.workspaceID, &c.workspace, &c.generation, &c.after, &c.rules, &c.fence, &due); err != nil {
			return searchJournalPoll{}, err
		}
		page.end = c.workspaceID
		n++
		if due {
			page.due = append(page.due, c)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return searchJournalPoll{}, err
	}
	page.full = n == searchJournalPollSize
	return page, nil
}

func searchJournalPollDelay(enrolled, progress, failed bool) time.Duration {
	if !enrolled && !failed {
		return time.Second
	}
	if failed || !progress {
		return 250 * time.Millisecond
	}
	return 0
}

// Revalidate the binding at publication, after all potentially expensive
// processing. Lock just these rows in shared mode and abandon the attempt
// if a rename, reconfiguration or activation already holds one of them.
// A contender that publishes another prefix or replaces the baseline (even
// at the same sequence) invalidates this attempt via the checkpoint CAS.
func (s *SQLiteStore) fenceSearchJournal(ctx context.Context, tx *sqlTx, c searchJournalCheckpoint) error {
	if c.fence == "" || c.rules != s.searchJournalRules() {
		return errSearchJournalRebuild
	}
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR SHARE NOWAIT"
	}
	var workspace, id, generation, capValue string
	err := tx.QueryRowContext(ctx, `SELECT w.workspace_key,w.workspace_id,j.generation,i.value
		FROM workspace_states w CROSS JOIN record_journal_mode j CROSS JOIN search_index_settings i
		WHERE w.workspace_key=? AND j.id=1 AND j.enabled=1 AND j.capturing=1 AND i.name='max_chars'`+lock,
		c.workspace).Scan(&workspace, &id, &generation, &capValue)
	if errors.Is(err, sql.ErrNoRows) {
		return errSearchJournalRebuild
	}
	if err != nil {
		return err
	}
	if workspace != c.workspace || id != c.workspaceID || generation != c.generation || capValue != strconv.Itoa(s.db.searchMaxChars) {
		return errSearchJournalRebuild
	}
	return nil
}

func (s *SQLiteStore) advanceSearchJournal(ctx context.Context, tx *sqlTx, c searchJournalCheckpoint, next int64) error {
	if next <= c.after {
		return errSearchJournalRebuild
	}
	if err := s.fenceSearchJournal(ctx, tx, c); err != nil {
		return err
	}
	return replaceSearchCheckpoint(ctx, tx, c, c.workspace, next, nextSearchFence(c.fence))
}

func (s *SQLiteStore) consumeSearchJournal(ctx context.Context, c searchJournalCheckpoint) (bool, error) {
	if c.fence == "" || c.rules != s.searchJournalRules() {
		return false, errSearchJournalRebuild
	}
	if err := s.rescueStaleSequencing(ctx, c.workspaceID); err != nil {
		return false, err
	}
	opts := metadataReadOptions(s.dialect)
	opts.ReadOnly = false
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	owner := &ResourceRead{store: s}
	defer owner.Close()
	page, err := applySearchJournal(ctx, tx, owner, c.searchJournalCursor)
	if err != nil || page.next == c.after {
		return false, err
	}
	if err := s.advanceSearchJournal(ctx, tx, c, page.next); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// RunSearchJournal rotates at most one bounded page per workspace per
// round. A failed workspace stays eligible on the next round. Back off
// between idle or failed rounds, and rate limit aggregate error notices.
// There is no workspace lease to recover if the process dies mid-page.
func (s *SQLiteStore) RunSearchJournal(ctx context.Context, report func(error)) {
	var lastReport time.Time
	notify := func(err error) {
		if ctx.Err() == nil && report != nil && time.Since(lastReport) >= time.Minute {
			lastReport = time.Now()
			report(err)
		}
	}
	for ctx.Err() == nil {
		progress, failed := false, false
		after := ""
		for ctx.Err() == nil {
			attempt, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			page, err := s.pollSearchJournal(attempt, after)
			cancel()
			if err != nil {
				failed = true
				notify(err)
				break
			}
			if page.end != "" {
				after = page.end
			}
			for _, c := range page.due {
				if ctx.Err() != nil {
					return
				}
				attempt, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
				advanced, err := s.consumeSearchJournal(attempt, c)
				cancel()
				if err != nil {
					notify(err)
					failed = true
				}
				progress = progress || advanced
			}
			if !page.full {
				break
			}
		}
		if sleepContext(ctx, searchJournalPollDelay(after != "", progress, failed)) != nil {
			return
		}
	}
}
