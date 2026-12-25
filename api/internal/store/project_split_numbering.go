package store

import (
	"context"
	"database/sql"
	"errors"
)

// Only the load-test build records these fixed decisions. No workspace,
// event identifier or database error enters the metric name.
var observeProjectNumbering func(string)

func projectNumberingDecision(reason string, pending bool) (bool, error) {
	if observeProjectNumbering != nil {
		observeProjectNumbering(reason)
	}
	return pending, nil
}

// projectNumberingPending distinguishes a committed batch awaiting its
// sequencer from a missing journal prefix. Only an optimistic writer or peer
// catch-up can defer recovery. This never certifies an image or advances a head.
// All probes use the same repeatable snapshot as readFieldVersions.
func (b *coldPublishBase) projectNumberingPending(ctx context.Context, tx *sqlTx, after *coldPublishState) (bool, error) {
	before := b.state
	var history *recordFenceJournal
	if !b.exactProjectBase() {
		history = b.projectHistoryBoundary()
		if history == nil && b.watchProjectInvalidation && b.source.behind.Load() {
			// Only the queue probe may use this boundary. Never turn the
			// invalidated scan into a publication or grant a peer prefix.
			prior := *b
			prior.projectHistory, prior.peerPolicy, prior.peerRetry = true, false, nil
			history = prior.projectHistoryBoundary()
		}
		if history == nil {
			return projectNumberingDecision("source", false)
		}
	}
	if before.workspace != after.workspace || before.projectPhase != after.projectPhase ||
		before.generation == "" || before.generation != after.generation || before.stamp.workspaceID != after.stamp.workspaceID {
		return projectNumberingDecision("identity", false)
	}
	if before.stamp.revision < 0 || before.stamp.revision >= after.stamp.revision {
		return projectNumberingDecision("revision", false)
	}
	j := before.journal
	if j.state != before || j.workspace != before.workspace || j.stamp != before.stamp ||
		j.generation != before.generation || j.epoch < 0 || j.head < 0 {
		return projectNumberingDecision("fence", false)
	}

	return j.projectQueuePending(ctx, tx, history)
}

// The caller has already checked the identity, phase and generation of
// this journal in the read snapshot. A queue match permits only a retry.
func (j *recordFenceJournal) projectQueuePending(ctx context.Context, tx *sqlTx, history *recordFenceJournal) (bool, error) {
	id := j.stamp.workspaceID
	coverage, args := recordJournalCoverageSQL(tx, j.workspace)
	var head, floor, epoch int64
	var gaps int
	var pendingEvent bool
	err := tx.QueryRowContext(ctx, `SELECT head,pruned,
		COALESCE((SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?),0),
		EXISTS(SELECT 1 FROM record_journal_event_pending WHERE workspace_id=?),
		(`+coverage+`) FROM workspace_record_journal_heads WHERE workspace_id=?`,
		append(append([]any{id, id}, args...), id)...).Scan(&head, &floor, &epoch, &pendingEvent, &gaps)
	if errors.Is(err, sql.ErrNoRows) {
		return projectNumberingDecision("head", false)
	}
	if err != nil {
		return false, err
	}
	if gaps != 0 || pendingEvent {
		return projectNumberingDecision("coverage", false)
	}
	if epoch < j.epoch || floor < 0 || floor > j.head || head < j.head {
		return projectNumberingDecision("boundary", false)
	}
	if head-j.head >= projectJournalCapacity() {
		return projectNumberingDecision("window", false)
	}

	// An unnumbered commit need not have moved the SQL head yet. This
	// permits a retry only, never publication from an unsettled snapshot.
	if history != nil && (history.head > head || history.epoch > epoch) {
		return projectNumberingDecision("history", false)
	}

	// Seek the two ranges separately. The journal index is not unique
	// on sequence, so counting rows alone could hide a hole and a duplicate.
	if err := walkProjectJournal(ctx, tx, id, j.head, head, nil); err != nil {
		if errors.Is(err, errColdPublishInexact) {
			return projectNumberingDecision("gap", false)
		}
		return false, err
	}

	// The queue index is (workspace_id,order_id). Check the first batch
	// only, using byte identity even on a case-insensitive MySQL database.
	remaining := min(int64(projectJournalWindow), projectJournalCapacity()-(head-j.head))
	rows, err := tx.QueryContext(ctx, `SELECT j.id,EXISTS(
		SELECT 1 FROM (SELECT workspace_id,event_id FROM domain_event_sequencing
			WHERE workspace_id=? ORDER BY order_id LIMIT ?) q
		WHERE q.workspace_id=`+recordJournalIdentity(tx, "j.workspace_id")+`
			AND q.event_id=`+recordJournalIdentity(tx, "j.id")+`)
		FROM (SELECT workspace_id,id FROM record_journal
			WHERE workspace_id=? AND seq IS NULL LIMIT ?) j`, id, sequencingBatch, id, remaining+1)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var count int64
	for rows.Next() {
		var marker string
		var queued bool
		if err := rows.Scan(&marker, &queued); err != nil {
			return false, err
		}
		count++
		if count > remaining {
			// A full queued batch may drain before the next optional attempt.
			// Never treat an overflow as proof of a settled journal.
			if queued && marker != "" && ctx.Value(refreshWithoutWaitKey{}) != nil && ctx.Value(documentSaveCatchUpKey{}) == j.workspace {
				return false, errResidentReloadRace
			}
			return projectNumberingDecision("window", false)
		}
		if !queued || marker == "" {
			return projectNumberingDecision("queue", false)
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if count == 0 {
		return projectNumberingDecision("empty", false)
	}
	return projectNumberingDecision("waiting", true)
}
