package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"flow/api/internal/domain"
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

type recoveryRange struct {
	team    string
	pending bool
}

type TriageRecoveryPages map[recoveryRange]TriageRecoveryCursor

type recoveryRead struct {
	recoveryRange
	before time.Time
	after  TriageRecoveryCursor
}

// QueueTriageRecoveryPages skips pages only after a complete negative probe.
// A disabled team's rows can make the probe positive. Only enabled teams
// select jobs, with independent limits and cursors.
func (s *SQLiteStore) QueueTriageRecoveryPages(ctx context.Context, workspace string, teams map[string]domain.TeamSettings, pending, heuristic time.Time, cursors TriageRecoveryPages) (TriageRecoveryPages, error) {
	remaining := make(TriageRecoveryPages)
	var result error
	var batch []recoveryRead
	keyBytes := 0
	flush := func() {
		if err := s.queueRecoveryBatch(ctx, workspace, batch, remaining); err != nil {
			result = errors.Join(result, err)
		}
		batch, keyBytes = batch[:0], 0
	}
	// Four teams fit one grouped read. For larger sweeps, limit the index
	// range before testing ages. A full sample may have more work beyond it.
	enabled := 0
	for _, settings := range teams {
		if settings.TriageEnabled {
			enabled++
		}
		if enabled > 4 {
			const probeLimit = 64
			sample := `SELECT field,value FROM issue_attribute_records WHERE workspace_key=?
				AND field>='triageH' AND field<'triageQ' ORDER BY field,value,issue_id LIMIT ?`
			args := []any{workspace, probeLimit}
			if s.dialect == "mysql" {
				// Equal bounds keep the workspace in the range scan instead of a
				// workspace-only lookup. Any full sample triggers the page reads.
				sample = `SELECT field,value FROM issue_attribute_records FORCE INDEX (issue_attributes_value_idx)
					WHERE workspace_key>=? AND workspace_key<=?
					AND (field LIKE 'triageHeuristic:%' OR field LIKE 'triagePending:%') LIMIT ?`
				args = []any{workspace, workspace, probeLimit}
			}
			args = append(args, probeLimit, pending.UTC().Format(issueRecordTimestamp), heuristic.UTC().Format(issueRecordTimestamp))
			var count int
			err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
				`+sample+`
			) entries HAVING COUNT(*)>=? OR MAX(CASE WHEN
				(field LIKE 'triagePending:%' AND value<=?) OR (field LIKE 'triageHeuristic:%' AND value<=?)
				THEN 1 ELSE 0 END)=1`, args...).Scan(&count)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			// A full sample, a due entry or an error requires the page reads.
			break
		}
	}
	for team, settings := range teams {
		if !settings.TriageEnabled {
			continue
		}
		for _, first := range []bool{true, false} {
			key := recoveryRange{team, first}
			before := heuristic
			if first {
				before = pending
			}
			// At most 64 results. indexKey bounds even imported field names.
			after := cursors[key]
			size := len(workspace) + indexKeyMaxBytes + len(issueRecordTimestamp) + 2*len(after.At) + len(after.ID)
			if len(batch) == 8 || len(batch) > 0 && keyBytes+size > 16<<10 {
				flush()
			}
			batch = append(batch, recoveryRead{key, before, after})
			keyBytes += size
		}
	}
	if len(batch) > 0 {
		flush()
	}
	return remaining, result
}

func (s *SQLiteStore) QueueTriageRecovery(ctx context.Context, workspace, team string, pending bool, before time.Time, after TriageRecoveryCursor) (TriageRecoveryCursor, error) {
	key := recoveryRange{team, pending}
	next := make(TriageRecoveryPages)
	err := s.queueRecoveryBatch(ctx, workspace, []recoveryRead{{key, before, after}}, next)
	return next[key], err
}

func (s *SQLiteStore) queueRecoveryBatch(ctx context.Context, workspace string, batch []recoveryRead, remaining TriageRecoveryPages) error {
	var queries []string
	var args []any
	for i, r := range batch {
		queries = append(queries, fmt.Sprintf(`SELECT %d AS slot,p.* FROM (SELECT a.value,a.issue_id,i.creator_id
		FROM issue_attribute_records a CROSS JOIN issue_records i
		WHERE a.workspace_key=? AND a.field=? AND a.value<=? AND a.value>=?
		AND (a.value>? OR a.issue_id>?) AND i.workspace_key=a.workspace_key AND i.id=a.issue_id
		ORDER BY a.value,a.issue_id LIMIT ?) p`, i))
		args = append(args, workspace, indexKey(triageRecoveryField(r.team, r.pending)), r.before.UTC().Format(issueRecordTimestamp), r.after.At, r.after.At, r.after.ID, triageRecoveryPage)
	}
	type page struct {
		next   TriageRecoveryCursor
		values []string
		args   []any
	}
	pages := make([]page, len(batch))
	read := func() error {
		rows, err := s.db.QueryContext(ctx, strings.Join(queries, " UNION ALL ")+" ORDER BY slot,value,issue_id", args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var i int
			var next TriageRecoveryCursor
			var creator string
			if err := rows.Scan(&i, &next.At, &next.ID, &creator); err != nil {
				return err
			}
			r, p := batch[i], &pages[i]
			payload, err := json.Marshal(PostCommitJob{Subject: next.ID, UserID: creator, UseModel: true, FirstOnly: r.pending, RecoveryTeamID: r.team, Before: r.before})
			if err != nil {
				return err
			}
			id := fmt.Sprintf("triage_recovery_%x", sha256.Sum256([]byte(workspace+"\x00"+next.ID)))
			p.next = next
			p.values = append(p.values, "(?,?,?,?,?)")
			p.args = append(p.args, id, workspace, PostCommitTriage, r.before.UnixMilli(), payload)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return rows.Close()
	}
	readErr := read()
	var result error
	for i, r := range batch {
		p, err := pages[i], readErr
		// A failed read has made no writes. Retry separately so one bad
		// range cannot stall its neighbors. Never repeat an insert here.
		if err != nil && len(batch) > 1 {
			p.next, err = s.QueueTriageRecovery(ctx, workspace, r.team, r.pending, r.before, r.after)
		} else if err == nil && len(p.values) > 0 {
			_, err = s.db.ExecContext(ctx, `INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,data) VALUES `+strings.Join(p.values, ",")+` ON CONFLICT DO NOTHING`, p.args...)
			if len(p.values) < triageRecoveryPage {
				p.next = TriageRecoveryCursor{}
			}
		}
		if err != nil {
			result = errors.Join(result, err)
			p.next = r.after
		}
		if p.next.ID != "" {
			remaining[r.recoveryRange] = p.next
		}
	}
	return result
}
