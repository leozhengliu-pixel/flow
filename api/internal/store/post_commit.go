package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

const (
	MaxBulkTriggerBytes          = 2 << 20
	PostCommitProjectProgress    = "project_progress"
	PostCommitTriage             = "triage"
	PostCommitCompact            = "compact_collaboration"
	PostCommitDiscard            = "discard_collaboration"
	PostCommitPrune              = "prune_suggestions"
	PostCommitDeleteFiles        = "delete_files"
	PostCommitPurgeLoopRuns      = "purge_loop_runs"
	PostCommitReleaseUploads     = "release_uploads"
	PostCommitCascadeIssueLabels = "cascade_issue_labels"
	postCommitSchemaVersion      = 42
)

var ErrPostCommitLeaseLost = errors.New("post-commit work lease lost")

type PostCommitJob struct {
	ID, Workspace, Kind string    `json:"-"`
	Token               string    `json:"-"`
	Attempts            int       `json:"-"`
	AvailableAt         time.Time `json:"-"`

	EnqueuedAtMS   int64     `json:"enqueuedAtMs,omitempty"`
	Subject        string    `json:"subject,omitempty"`
	IDs            []string  `json:"ids,omitempty"`
	UserID         string    `json:"userId,omitempty"`
	CredentialID   string    `json:"credentialId,omitempty"`
	UseModel       bool      `json:"useModel,omitempty"`
	FirstOnly      bool      `json:"firstOnly,omitempty"`
	Before         time.Time `json:"before,omitzero"`
	RecoveryTeamID string    `json:"recoveryTeamId,omitempty"`

	PurgedDocuments  []string `json:"purgedDocuments,omitempty"`
	ReplacedDocument string   `json:"replacedDocument,omitempty"`
}

type postCommitPlanKey struct{}
type postCommitCompletionKey struct{}

// PostCommitPlan is owned by one mutation. Its callback stages the work of
// its current attempt; only the transaction inserting that event can save it.
type PostCommitPlan struct {
	BatchTargets            map[string]bool
	BatchChanges            []domain.DomainEvent
	BatchRemaining          int
	BatchChannel            bool
	BatchLoops              bool
	BatchID, BatchWorkspace string
	DeleteRoot              string
	ExtraDeletes            []*issueDeleteEvent
	encodeDelete            func(*issueDeleteEvent, any) error
	issueTrash              func(*domain.Bootstrap, any, domain.TrashLinks, func() error) error
	Revocations             []domain.WebhookDelivery
	projectDisplay          projectDisplayReceipt
	reviewMergeKey          string
	reviewMergeIDs          []string
	reviewMergeAt           time.Time
	event                   string
	jobs                    []PostCommitJob
	projectBarrier          *projectJournalReceipt
	occurrences             map[contentRecordKey][32]byte
}

func WithPostCommitPlan(ctx context.Context, event string) (context.Context, *PostCommitPlan) {
	plan := &PostCommitPlan{event: event}
	return context.WithValue(ctx, postCommitPlanKey{}, plan), plan
}

func (p *PostCommitPlan) Reset() {
	p.DeleteRoot, p.ExtraDeletes = "", nil
	p.Revocations = nil
	p.jobs = p.jobs[:0]
	p.projectDisplay = projectDisplayReceipt{}
	p.reviewMergeKey, p.reviewMergeIDs, p.reviewMergeAt = "", nil, time.Time{}
	if p.projectBarrier != nil {
		p.projectBarrier.workspaceID, p.projectBarrier.eventID = "", ""
	}
	clear(p.occurrences)
}

func (p *PostCommitPlan) Add(job PostCommitJob) { p.jobs = append(p.jobs, job) }

type postCommitCompletion struct {
	event string
	job   PostCommitJob
}

// WithPostCommitCompletion fences a worker's mutation and removes its job
// in the same transaction as the effect. A stale worker cannot publish it.
func WithPostCommitCompletion(ctx context.Context, event string, job PostCommitJob) context.Context {
	return context.WithValue(ctx, postCommitCompletionKey{}, postCommitCompletion{event, job})
}

func CompletesPostCommitWork(ctx context.Context) bool {
	_, ok := ctx.Value(postCommitCompletionKey{}).(postCommitCompletion)
	return ok
}

// Releases before project progress jobs claim every due row, whatever its
// kind, and fail the ones they do not know. Progress jobs therefore store
// their due time after progressDueOffset, which such a worker never reaches:
// they wait for a current one, during a rolling upgrade or after a downgrade.
const progressDueOffset = int64(1) << 52

func postCommitDue(kind string, due time.Time) int64 {
	if kind == PostCommitProjectProgress {
		return progressDueOffset + due.UnixMilli()
	}
	return due.UnixMilli()
}

// postCommitDueSQL is the due time of a stored job of any kind.
var postCommitDueSQL = fmt.Sprintf("CASE WHEN due_at>=%d THEN due_at-%d ELSE due_at END", progressDueOffset/2, progressDueOffset)

func (s *SQLiteStore) createPostCommitSchema(ctx context.Context) error {
	blob := "BLOB"
	prefix := "CREATE INDEX IF NOT EXISTS "
	switch s.dialect {
	case "mysql":
		blob = "LONGBLOB"
		prefix = "CREATE INDEX "
	case "postgres":
		blob = "BYTEA"
	}
	return s.applyMigrationStatements(ctx, []string{
		`CREATE TABLE IF NOT EXISTS post_commit_jobs (
			id VARCHAR(191) PRIMARY KEY, workspace_key VARCHAR(191) NOT NULL, kind VARCHAR(32) NOT NULL,
			due_at BIGINT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
			claim_token VARCHAR(191) NOT NULL DEFAULT '', data ` + blob + ` NOT NULL
		)`,
		prefix + `post_commit_due_idx ON post_commit_jobs(due_at,id)`,
		prefix + `post_commit_workspace_idx ON post_commit_jobs(workspace_key)`,
	})
}

func persistPostCommitWork(ctx context.Context, tx *sqlTx, row domainEventRow) error {
	if completion, ok := ctx.Value(postCommitCompletionKey{}).(postCommitCompletion); ok && completion.event == row.Type {
		if err := deletePostCommitJob(ctx, tx, completion.job); err != nil {
			return err
		}
	}
	if counts := tx.issueCounts; counts != nil && tx.journalToken != "" {
		switch row.Type {
		case "workflow_state.updated":
			// Both scoped and full writes stage the old and new state counts.
			// A type edit can change earlier samples as well as today's point.
			// Ignore moves between statuses of the same type.
			byType := map[issueStatsKey]int64{}
			for key, delta := range counts.deltas[row.WorkspaceKey] {
				if key.Scope == "project" && key.ID != "" {
					key.State = ""
					byType[key] += delta
				}
			}
			for key, delta := range byType {
				if delta > 0 {
					tx.progressJobs = append(tx.progressJobs, key.ID)
				}
			}
		case "team.deleted":
			if purge := counts.purge; purge != nil && purge.workspace == row.WorkspaceKey {
				if err := tx.persistTeamProgressJobs(ctx, row, purge); err != nil {
					return err
				}
			}
		}
	}
	if len(tx.progressJobs) != 0 {
		if err := tx.persistProjectProgressJobs(ctx, row, tx.progressJobs); err != nil {
			return err
		}
		tx.progressJobs = nil
	}
	plan, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan)
	if plan == nil || plan.event != row.Type {
		return nil
	}
	for _, d := range plan.Revocations {
		if d.WorkspaceKey != row.WorkspaceKey || WebhookDeliveryWorkspace(d) != row.WorkspaceID {
			return ErrResourceAccessChanged
		}
	}
	tx.revocations = plan.Revocations
	if len(plan.reviewMergeIDs) != 0 {
		raw, _ := json.Marshal(plan.reviewMergeIDs)
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_run_keys(run_id,idem_key,workspace_key,result,created_at) VALUES(?,?,?,?,?)`, reviewMergeNamespace, plan.reviewMergeKey, row.WorkspaceKey, raw, millis(plan.reviewMergeAt)); err != nil {
			return err
		}
	}
	for offset := 0; offset < len(plan.jobs); offset += 100 {
		batch := plan.jobs[offset:min(offset+100, len(plan.jobs))]
		values := make([]string, 0, len(batch))
		args := make([]any, 0, len(batch)*5)
		for i, job := range batch {
			payload, err := json.Marshal(job)
			if err != nil {
				return err
			}
			due := job.AvailableAt
			if due.IsZero() {
				due = time.Now()
			}
			values = append(values, "(?,?,?,?,?)")
			workspace := job.Workspace
			if row.WorkspaceKey != "" {
				workspace = row.WorkspaceKey
			}
			if workspace == "" {
				return errors.New("post-commit work has no workspace")
			}
			args = append(args, fmt.Sprintf("%s_%04d", row.ID, offset+i), workspace, job.Kind, due.UnixMilli(), payload)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,data) VALUES `+strings.Join(values, ","), args...); err != nil {
			return err
		}
	}
	return nil
}

// ClaimPostCommitJob takes one due row. The conditional update admits just
// one replica. A crash leaves the row claimable again after the lease expires.
func (s *SQLiteStore) ClaimPostCommitJob(ctx context.Context, now time.Time, lease time.Duration) (PostCommitJob, error) {
	var job PostCommitJob
	var payload []byte
	var due int64
	first := `SELECT * FROM (SELECT id,workspace_key,kind,due_at,attempts,data FROM post_commit_jobs WHERE `
	err := s.db.QueryRowContext(ctx, `SELECT id,workspace_key,kind,due_at,attempts,data FROM (`+
		first+`due_at<=? ORDER BY due_at,id LIMIT 1) ordinary UNION ALL `+
		first+`due_at>=? AND due_at<=? ORDER BY due_at,id LIMIT 1) progress
		) due ORDER BY `+postCommitDueSQL+`,id LIMIT 1`, now.UnixMilli(), progressDueOffset/2, progressDueOffset+now.UnixMilli()).Scan(&job.ID, &job.Workspace, &job.Kind, &due, &job.Attempts, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return PostCommitJob{}, nil
	}
	if err != nil {
		return PostCommitJob{}, err
	}
	if job.Kind == PostCommitProjectProgress {
		// Progress is recomputable and its publication checks the token.
		// A crashed worker must not reserve a chart for the full job timeout.
		lease = min(lease, progressClaimLease)
	}
	job.Token = idgen.New("job_")
	// A cascade can release its claim or finish as a different kind of job.
	// Claim only the state whose payload and kind were read above.
	result, err := s.db.ExecContext(ctx, `UPDATE post_commit_jobs SET claim_token=?,due_at=?,attempts=attempts+1
		WHERE id=? AND workspace_key=? AND kind=? AND due_at=? AND attempts=?`,
		job.Token, postCommitDue(job.Kind, now.Add(lease)), job.ID, job.Workspace, job.Kind, due, job.Attempts)
	if err != nil {
		return PostCommitJob{}, err
	}
	count, err := result.RowsAffected()
	if count != 1 || err != nil {
		return PostCommitJob{}, err
	}
	job.Attempts++
	// Claim the row before decoding it so a damaged payload can back off
	// without preventing the rest of the queue from running.
	if err := json.Unmarshal(payload, &job); err != nil {
		return job, fmt.Errorf("decode post-commit work: %w", err)
	}
	return job, nil
}

func (s *SQLiteStore) RetryPostCommitJob(ctx context.Context, job PostCommitJob, due time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE post_commit_jobs SET claim_token='',due_at=? WHERE id=? AND claim_token=?`, postCommitDue(job.Kind, due), job.ID, job.Token)
	return confirmPostCommitClaim(result, err)
}

func (s *SQLiteStore) FinishPostCommitJob(ctx context.Context, job PostCommitJob) error {
	return deletePostCommitJob(ctx, s.db, job)
}

func deletePostCommitJob(ctx context.Context, exec domainEventExecer, job PostCommitJob) error {
	result, err := exec.ExecContext(ctx, `DELETE FROM post_commit_jobs WHERE id=? AND workspace_key=? AND claim_token=?`, job.ID, job.Workspace, job.Token)
	return confirmPostCommitClaim(result, err)
}

func confirmPostCommitClaim(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count != 1 {
		return ErrPostCommitLeaseLost
	}
	return nil
}

func (s *SQLiteStore) FinishCollaborationJob(ctx context.Context, job PostCommitJob) error {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if job.Kind == PostCommitDiscard && job.Before.IsZero() && (len(job.PurgedDocuments) != 0 || job.ReplacedDocument != "") {
		return discardDocumentBatch(ctx, tx, job)
	}
	if err := deletePostCommitJob(ctx, tx, job); err != nil {
		return err
	}
	switch job.Kind {
	case PostCommitCompact:
		for start := 0; start < len(job.IDs); start += 250 {
			clause, args := bindList("update_id", job.IDs[start:min(start+250, len(job.IDs))])
			// The receipt pins updates acknowledged by the WebSocket writer.
			if _, err := tx.ExecContext(ctx, `DELETE FROM document_collaboration_updates WHERE workspace_key=? AND document_id=? AND `+clause+`
				AND NOT EXISTS (SELECT 1 FROM document_body_delta_receipts r WHERE r.update_id=document_collaboration_updates.update_id)`, append([]any{job.Workspace, job.Subject}, args...)...); err != nil {
				return err
			}
		}
	case PostCommitDiscard:
		for _, id := range job.IDs {
			query := `DELETE FROM document_collaboration_updates WHERE workspace_key=? AND document_id=?`
			args := []any{job.Workspace, id}
			if !job.Before.IsZero() {
				query += ` AND created_at<=?`
				args = append(args, formatStoredTime(job.Before))
			}
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return err
			}
		}
		// Older trash jobs omitted the subject. A dated discard can leave newer edits.
		if job.Subject == "document" || job.Subject == "" && job.Before.IsZero() {
			// A trash page has up to 200 documents with two collaboration IDs each.
			for batch := range slices.Chunk(job.IDs, 400) {
				where, args := bindList("collaboration_id", batch)
				if _, err := tx.ExecContext(ctx, `UPDATE document_body_delta_receipts SET pending=0 WHERE pending IN (1,2) AND workspace_key=? AND `+where, append([]any{job.Workspace}, args...)...); err != nil {
					return err
				}
			}
		}
	default:
		return errors.New("not a collaboration cleanup job")
	}
	return tx.Commit()
}

// Purge retires whole records. Replacement retires only the previous generation.
func discardDocumentBatch(ctx context.Context, tx *sqlTx, job PostCommitJob) error {
	// Lock the claim first. A full page commits its release with the deletes.
	result, err := tx.ExecContext(ctx, `UPDATE post_commit_jobs SET claim_token='',due_at=?
		WHERE id=? AND workspace_key=? AND claim_token=?`, time.Now().UnixMilli(), job.ID, job.Workspace, job.Token)
	if err := confirmPostCommitClaim(result, err); err != nil {
		return err
	}
	updates, ids := bindList("document_id", job.IDs)
	body, records := bindList("record_id", job.PurgedDocuments)
	if job.ReplacedDocument != "" {
		generations, args := bindList("collaboration_id", job.IDs)
		body, records = "record_id=? AND "+generations, append([]any{job.ReplacedDocument}, args...)
	}
	for _, page := range []struct {
		table, key, filter string
		args               []any
		limit              int64
	}{
		{"document_collaboration_updates", "update_id", updates, ids, 250},
		{"document_body_delta_receipts", "update_id", body, records, 250},
		{"document_body_generations", "workspace_key,record_id,collaboration_id", body, records, 16},
	} {
		from := " FROM " + page.table + " WHERE "
		where := "workspace_key=? AND " + page.filter + " LIMIT ?"
		if tx.dialect != "mysql" {
			where = "(" + page.key + ") IN (SELECT " + page.key + from + where + ")"
		}
		args := append([]any{job.Workspace}, page.args...)
		result, err := tx.ExecContext(ctx, "DELETE"+from+where, append(args, page.limit)...)
		if err != nil {
			return err
		}
		if rowsAffected(result) == page.limit {
			return tx.Commit()
		}
	}
	job.Token = ""
	if err := deletePostCommitJob(ctx, tx, job); err != nil {
		return err
	}
	return tx.Commit()
}
