package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type QueuedExport struct{ Workspace, ID, RecoveryAt string }

type ExportCursor struct {
	offset        int
	workspace, id string
}

// Page through the scheduler's sorted keys using the workspace and field
// prefix of the metadata index. Continue past a job even if its write fails.
func (s *SQLiteStore) DueExports(ctx context.Context, keys []string, before time.Time, cursor *ExportCursor) ([]QueuedExport, *ExportCursor, error) {
	if cursor == nil || cursor.offset >= len(keys) {
		cursor = &ExportCursor{}
	}
	end := min(len(keys), cursor.offset+64)
	where, args := bindList("j.workspace_key", keys[cursor.offset:end])
	recovery := s.jsonText("j.data", "recoveryAt")
	stamp := s.timestampTextKey("COALESCE(" + recovery + "," + s.jsonText("j.data", "createdAt") + ")")
	args = append([]any{formatStoredTime(before), DepartureRoleErased, departureRoleErasing}, args...)
	rows, err := s.db.QueryContext(ctx, `SELECT j.workspace_key,j.record_key,COALESCE(`+recovery+`,''),
		CASE WHEN `+s.jsonText("j.data", "status")+`='queued' AND `+stamp+`<=?
		AND `+s.jsonText("w.data", "workspace.deletionRequestedAt")+` IS NULL
		AND `+s.exportOwnerEligible("w.workspace_id")+` THEN 1 ELSE 0 END
		FROM workspace_metadata_records j JOIN workspace_states w ON w.workspace_key=j.workspace_key
		WHERE `+where+` AND j.field='exportJobs' AND (j.workspace_key>? OR (j.workspace_key=? AND j.record_key>?))
		ORDER BY j.workspace_key,j.record_key LIMIT 64`, append(args, cursor.workspace, cursor.workspace, cursor.id)...)
	if err != nil {
		return nil, cursor, err
	}
	defer rows.Close()
	var jobs []QueuedExport
	for n := 1; rows.Next(); n++ {
		var job QueuedExport
		var due bool
		if err := rows.Scan(&job.Workspace, &job.ID, &job.RecoveryAt, &due); err != nil {
			return nil, cursor, err
		}
		if due {
			jobs = append(jobs, job)
		}
		if len(jobs) == 8 || n == 64 {
			return jobs, &ExportCursor{cursor.offset, job.Workspace, job.ID}, rows.Err()
		}
	}
	return jobs, &ExportCursor{offset: end}, rows.Err()
}

func (s *SQLiteStore) exportOwnerEligible(workspaceID string) string {
	owner := s.jsonText("j.data", "userId")
	return `NOT EXISTS (SELECT 1 FROM workspace_departures d WHERE d.workspace_id=` + workspaceID + ` AND d.user_id=` + owner + ` AND d.role IN (?,?))
		AND NOT EXISTS (SELECT 1 FROM auth_users u WHERE u.id=` + owner + ` AND u.deleted_at IS NOT NULL)`
}

var ErrExportInactive = errors.New("export no longer pending this attempt")

type exportRecoveryKey struct{}

func WithExportAttempt(ctx context.Context, recovery string) context.Context {
	return context.WithValue(ctx, exportRecoveryKey{}, recovery)
}

// Workspace erasure and deletion lock the same root. Read the current job
// after acquiring it, even when the callback used an older installed copy.
func (s *SQLiteStore) checkQueuedExport(ctx context.Context, tx *sqlTx, workspace, id, recovery string) error {
	var workspaceID string
	err := tx.QueryRowContext(ctx, `SELECT workspace_id FROM workspace_states WHERE workspace_key=? AND `+s.jsonText("data", "workspace.deletionRequestedAt")+` IS NULL`+s.lockClause(), workspace).Scan(&workspaceID)
	if err == nil {
		var ok int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records j WHERE j.workspace_key=? AND j.field='exportJobs' AND j.record_key=?
			AND `+s.jsonText("j.data", "status")+`='queued' AND COALESCE(`+s.jsonText("j.data", "recoveryAt")+`,'')=?
			AND `+s.exportOwnerEligible("?")+s.lockClause(), workspace, id, recovery, workspaceID, DepartureRoleErased, departureRoleErasing).Scan(&ok)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrExportInactive
	}
	return err
}
