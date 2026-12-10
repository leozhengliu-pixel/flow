package store

import (
	"context"
	"strconv"
)

// IssueBootstrapRevision identifies the committed state a workspace's paged
// issue bootstrap is built from: the workspace id, its authorization epoch,
// the sum of its cache revisions (metadata, issues and label visibility), its
// change log head and its record journal head. Every transaction that changes
// one of them moves it forward, so two reads return the same value only when
// no such transaction committed between them. "" when the record journal is
// not available (no epoch to compare).
//
// A bootstrap batch reads it before its shared read begins; a request that
// arrives later and reads the same value has seen no write the shared read
// could miss, so it may take the batch's response.
func (s *SQLiteStore) IssueBootstrapRevision(ctx context.Context, workspace string) (string, error) {
	stamp, epoch, err := s.accessStampAndEpoch(ctx, workspace)
	if err != nil || !s.RecordJournalReady() {
		return "", err
	}
	var revisions, events, journal int64
	if err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=?),
		(SELECT COALESCE(MAX(head),0) FROM workspace_event_seq WHERE workspace_id=?),
		(SELECT COALESCE(MAX(head),0) FROM workspace_record_journal_heads WHERE workspace_id=?)`,
		workspace, stamp.workspaceID, stamp.workspaceID).Scan(&revisions, &events, &journal); err != nil {
		return "", err
	}
	return stamp.workspaceID + "/" + epoch + "/" + strconv.FormatInt(revisions, 10) + "/" +
		strconv.FormatInt(events, 10) + "/" + strconv.FormatInt(journal, 10), nil
}
