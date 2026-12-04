package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func triageRecoveryField(team string, pending bool) string {
	if pending {
		return "triagePending:" + team
	}
	return "triageHeuristic:" + team
}

type TriageRecoveryCursor struct {
	At, ID string
}

const triageRecoveryPage = 8

// QueueTriageRecovery reads one page of stalled generations or old heuristic
// results from the per-team attribute range. The cursor lets the next sweep
// get past candidates whose creator is no longer authorized.
func (s *SQLiteStore) QueueTriageRecovery(ctx context.Context, workspace, team string, pending bool, before time.Time, after TriageRecoveryCursor) (TriageRecoveryCursor, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.value,a.issue_id,i.creator_id
		FROM issue_attribute_records a CROSS JOIN issue_records i
		WHERE a.workspace_key=? AND a.field=? AND a.value<=? AND a.value>=?
		AND (a.value>? OR a.issue_id>?) AND i.workspace_key=a.workspace_key AND i.id=a.issue_id
		ORDER BY a.value,a.issue_id LIMIT ?`, workspace, indexKey(triageRecoveryField(team, pending)), before.UTC().Format(issueRecordTimestamp), after.At, after.At, after.ID, triageRecoveryPage)
	if err != nil {
		return after, err
	}
	defer rows.Close()
	var next TriageRecoveryCursor
	var values []string
	var args []any
	for rows.Next() {
		var creator string
		if err := rows.Scan(&next.At, &next.ID, &creator); err != nil {
			rows.Close()
			return after, err
		}
		payload, err := json.Marshal(PostCommitJob{Subject: next.ID, UserID: creator, UseModel: true, FirstOnly: pending, RecoveryTeamID: team, Before: before})
		if err != nil {
			rows.Close()
			return after, err
		}
		id := fmt.Sprintf("triage_recovery_%x", sha256.Sum256([]byte(workspace+"\x00"+next.ID)))
		values = append(values, "(?,?,?,?,?)")
		args = append(args, id, workspace, PostCommitTriage, before.UnixMilli(), payload)
	}
	if err := rows.Err(); err != nil {
		return after, err
	}
	if err := rows.Close(); err != nil {
		return after, err
	}
	if len(values) != 0 {
		_, err = s.db.ExecContext(ctx, `INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,data) VALUES `+strings.Join(values, ",")+` ON CONFLICT DO NOTHING`, args...)
		if err != nil {
			return after, err
		}
	}
	if len(values) < triageRecoveryPage {
		return TriageRecoveryCursor{}, nil
	}
	return next, nil
}
