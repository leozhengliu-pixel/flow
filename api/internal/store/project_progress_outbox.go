package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"
)

const (
	progressClaimLease   = 3 * time.Second
	progressJobBatch     = 64
	progressJobPrefixLen = len("pg") + 2*sha256.Size + len(":")
)

func (s *SQLiteStore) createProjectProgressCoverage(ctx context.Context) error {
	// Older job writers and readers all specify their column lists. The
	// nullable cursor is populated only when a prune would remove the
	// source mapping of an outstanding progress job.
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE post_commit_jobs ADD COLUMN source_seq BIGINT`); err != nil {
		message := strings.ToLower(err.Error())
		if !strings.Contains(message, "duplicate column") && !strings.Contains(message, "already exists") {
			return err
		}
	}
	return s.applyMigrationStatements(ctx, []string{
		`CREATE TABLE IF NOT EXISTS project_progress_coverage (
        workspace_id VARCHAR(191) NOT NULL, project_hash VARCHAR(64) NOT NULL, source_seq BIGINT NOT NULL, generation BIGINT NOT NULL,
        PRIMARY KEY(workspace_id,project_hash))`,
	})
}

// Maintenance has no source event and never advances the issue cursor.
const estimateBackfill = "estimate-history-v1"

// QueueProjectEstimateBackfill checkpoints each job under a non-hex key.
func (s *SQLiteStore) QueueProjectEstimateBackfill(ctx context.Context, workspace string) error {
	const mark = `INSERT INTO project_progress_coverage(workspace_id,project_hash,source_seq,generation)
		SELECT workspace_id,?,0,0 FROM workspace_states WHERE workspace_key=? AND workspace_id=? ON CONFLICT DO NOTHING`
	workspaces, err := queryStrings(ctx, s.db, `SELECT workspace_id FROM workspace_states w WHERE workspace_key=? AND NOT EXISTS
		(SELECT 1 FROM project_progress_coverage c WHERE c.workspace_id=w.workspace_id AND project_hash=?)`, workspace, estimateBackfill)
	if err != nil || len(workspaces) == 0 {
		return err
	}
	row := domainEventRow{ID: estimateBackfill, WorkspaceKey: workspace, WorkspaceID: workspaces[0]}
	for after := ""; ; {
		ids, err := queryStrings(ctx, s.db, "SELECT DISTINCT project_id FROM issue_records WHERE workspace_key=? AND project_id>? ORDER BY project_id LIMIT ?", workspace, after, progressJobBatch)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			_, err := s.db.ExecContext(ctx, mark, estimateBackfill, workspace, row.WorkspaceID)
			return err
		}
		after = ids[len(ids)-1]
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		var pending []string
		for _, id := range ids {
			result, err := tx.ExecContext(ctx, mark, "v1:"+progressJobKey(row.WorkspaceID, id)[:61], workspace, row.WorkspaceID)
			if err != nil {
				tx.Rollback()
				return err
			}
			if rowsAffected(result) == 1 {
				pending = append(pending, id)
			}
		}
		if err := tx.persistProjectProgressJobs(ctx, row, pending); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
}

// Stage only unique row-backed projects. A CRUD transaction owns the IDs
// until it appends its own event, so a rolled-back attempt has no effect.
func (s *SQLiteStore) deferIssueProgress(ctx context.Context, tx *sqlTx, workspace string, projects []string, before, after []domain.Issue) (bool, error) {
	if len(projects) == 0 || !s.RecordJournalReady() || !s.BoundedMetadataEnabled() {
		return false, nil
	}
	plans, err := s.planIssueMetadataFields(ctx, tx, workspace, []RecordKey{{Kind: "projects"}})
	if err != nil {
		return false, err
	}
	if plans[0].inline {
		return false, nil
	}
	// Only new memberships chosen in the callback need a late shared lock.
	previous, attached := map[string]string{}, map[string]bool{}
	for _, issue := range before {
		if issue.Project != nil {
			previous[issue.ID] = issue.Project.ID
		}
	}
	for _, issue := range after {
		if p := issue.Project; p != nil && p.ID != tx.issueProjectTarget && previous[issue.ID] != p.ID {
			attached[p.ID] = true
		}
	}
	var stale []metadataRecordKey
	missing := false
	for start := 0; start < len(projects); {
		end, lock := start+1, ""
		if attached[projects[start]] {
			lock = fenceLock(tx, false)
		} else {
			for end < min(start+100, len(projects)) && !attached[projects[end]] {
				end++
			}
		}
		ids := projects[start:end]
		start = end
		where, args := bindList("record_key", ids)
		rows, err := tx.QueryContext(ctx, `SELECT record_key,`+s.jsonText("data", "id")+` FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND `+where+lock, append([]any{workspace}, args...)...)
		if err != nil {
			return false, err
		}
		found := make(map[string]bool, len(ids))
		for rows.Next() {
			var key, id string
			if err := rows.Scan(&key, &id); err != nil {
				rows.Close()
				return false, err
			}
			if key != id {
				rows.Close()
				return false, ErrBoundedMetadataCoverage
			}
			found[key] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return false, err
		}
		for _, id := range ids {
			if found[id] {
				continue
			}
			missing = true
			if known, err := s.issueReferenceInstalled(ctx, workspace, RecordKey{"projects", id}); err != nil {
				return false, err
			} else if known {
				stale = append(stale, metadataRecordKey{"projects", id})
			}
		}
	}
	if len(stale) != 0 {
		return false, &metadataConflictError{keys: stale}
	}
	if missing {
		return false, ErrConcurrentWrite
	}
	tx.progressJobs = append(tx.progressJobs, projects...)
	return true, nil
}

func progressJobKey(workspaceID, project string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(workspaceID+"\x00"+project)))
}

// Purge counters are ordered by scope and ID. Keep the last project across
// pages so even a project spanning many pages gets one job for the event.
func (tx *sqlTx) persistTeamProgressJobs(ctx context.Context, row domainEventRow, purge *teamIssueDeletion) error {
	var last string
	return purge.stats.batches(250, func(keys []issueStatsKey) error {
		var projects []string
		for _, key := range keys {
			if key.Scope == "project" && key.ID != "" && key.ID != last {
				projects = append(projects, key.ID)
				last = key.ID
			}
		}
		if len(projects) == 0 {
			return nil
		}
		return tx.persistProjectProgressJobs(ctx, row, projects)
	})
}

// An append per source event avoids holding a hot project row while issue
// writers commit. The primary-key prefix lets the consumer coalesce a page.
func (tx *sqlTx) persistProjectProgressJobs(ctx context.Context, row domainEventRow, projects []string) error {
	if row.WorkspaceKey == "" || row.ID == "" || progressJobPrefixLen+len(row.ID) > 191 {
		return ErrBoundedMetadataCoverage
	}
	if row.WorkspaceID == "" {
		if err := tx.QueryRowContext(ctx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?", row.WorkspaceKey).Scan(&row.WorkspaceID); err != nil {
			return err
		}
	}
	slices.Sort(projects)
	projects = slices.Compact(projects)
	now := time.Now()
	due := postCommitDue(PostCommitProjectProgress, now)
	for start := 0; start < len(projects); start += progressJobBatch {
		var values []string
		var args []any
		for _, project := range projects[start:min(start+progressJobBatch, len(projects))] {
			payload, err := json.Marshal(PostCommitJob{IDs: []string{project}, Subject: row.ID, EnqueuedAtMS: now.UnixMilli()})
			if err != nil {
				return err
			}
			values = append(values, "(?,?,?,?,?)")
			args = append(args, "pg"+progressJobKey(row.WorkspaceID, project)+":"+row.ID, row.WorkspaceKey, PostCommitProjectProgress, due, payload)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO post_commit_jobs(id,workspace_key,kind,due_at,data) VALUES `+strings.Join(values, ","), args...); err != nil {
			return err
		}
	}
	return nil
}

// A slow computation can retain its claim, but a previous owner can
// neither extend nor publish over the lease of a replacement worker.
func (s *SQLiteStore) renewProgressClaim(ctx context.Context, job PostCommitJob, now time.Time) error {
	// This single statement has no transaction wrapper to queue it.
	if s.dialect == "sqlite" && s.coordinator == nil && s.db.Stats().MaxOpenConnections == 1 {
		if err := s.db.sqliteWriter.lock(ctx.Done(), ctx.Err, nil, writeLockBackground, nil); err != nil {
			return err
		}
		defer s.db.sqliteWriter.unlock()
	}
	result, err := s.db.ExecContext(ctx, `UPDATE post_commit_jobs SET due_at=?
		WHERE id=? AND workspace_key=? AND kind=? AND claim_token=?`,
		postCommitDue(PostCommitProjectProgress, now.Add(progressClaimLease)), job.ID, job.Workspace, PostCommitProjectProgress, job.Token)
	return confirmPostCommitClaim(result, err)
}

// Renewal is best effort. A pool with a single connection can be occupied
// by the read snapshot. Publication checks ownership in its transaction.
func (s *SQLiteStore) keepProgressClaim(ctx context.Context, job PostCommitJob) func() {
	ctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(progressClaimLease / 3)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				renew, cancel := context.WithTimeout(ctx, progressClaimLease/3)
				err := s.renewProgressClaim(renew, job, time.Now())
				cancel()
				if errors.Is(err, ErrPostCommitLeaseLost) {
					return
				}
			}
		}
	}()
	return func() { stop(); <-done }
}

// RunProjectProgressJob consumes only the jobs it saw in its read snapshot.
// A newer issue commit leaves another row. A second worker cannot publish a
// stale snapshot over the first worker's result, even for a no-op rebuild.
func (s *SQLiteStore) RunProjectProgressJob(ctx context.Context, job PostCommitJob) error {
	if job.Kind != PostCommitProjectProgress || job.Token == "" || len(job.IDs) != 1 || job.IDs[0] == "" || job.Subject == "" {
		return errors.New("invalid project progress job")
	}
	ctx = WithColdWork(metadataLogicalUnpinnedContext(ctx), "project progress")
	stopRenewal := s.keepProgressClaim(ctx, job)
	defer stopRenewal()
	for range 3 {
		err := s.reconcileProjectProgress(ctx, job)
		if !errors.Is(err, ErrConcurrentWrite) {
			return err
		}
	}
	return ErrConcurrentWrite
}

type progressPage struct {
	workspaceID, hash        string
	seq, generation, version int64
	project                  domain.Project
	rootVersion              int64
	inline                   metadataCollectionRange
	rootPatch                []byte
	journal                  string
	changed, compact         bool
	jobs                     []string
	enqueued                 []int64
}

func (s *SQLiteStore) reconcileProjectProgress(ctx context.Context, job PostCommitJob) error {
	// Sequencing runs after commit. Drop the snapshot and its work before
	// rescue, then read a fresh snapshot once within the same claim.
	for attempt := 0; ; attempt++ {
		workspaceID, err := s.applyProjectProgress(ctx, job)
		if attempt != 0 || workspaceID == "" || !errors.Is(err, ErrRecordJournalUnavailable) {
			return err
		}
		if err := s.rescueStaleSequencing(ctx, workspaceID); err != nil {
			return err
		}
	}
}

func (s *SQLiteStore) applyProjectProgress(ctx context.Context, job PostCommitJob) (string, error) {
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 2<<20); err != nil {
		return "", err
	}
	input := &issueHotInputs{store: s}
	defer input.close()
	page, err := s.projectProgressPage(ctx, job, owner, input)
	if err != nil {
		return page.workspaceID, err
	}
	// Publication errors must never trigger another sequencing rescue.
	return "", s.publishProjectProgress(ctx, job, owner, page)
}

// A move rewrites every job under the old key. Workers can already hold
// their claims while taking issue or project locks, so decline any busy job.
func lockProgressJobsForMove(ctx context.Context, tx *sqlTx, workspace string) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM post_commit_jobs
		WHERE workspace_key=? ORDER BY `+rowLockOrder(tx.dialect, "id")+` FOR UPDATE NOWAIT`, workspace)
	if err == nil {
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
		}
		err = errors.Join(err, rows.Err(), rows.Close())
	}
	if err != nil {
		switch DatabaseErrorCode(err) {
		case "mysql_3572", "postgres_55P03":
			return ErrConcurrentWrite
		}
	}
	return err
}

// Lock the claim and the coalesced jobs in the same primary-key order
// as retention. Deleting the claim first can deadlock with a prune that
// already owns a lower sibling. A concurrently claimed sibling invalidates
// this page. Its replacement worker must remain free to publish.
func takeProgressJobs(ctx context.Context, tx *sqlTx, job PostCommitJob, siblings []string) error {
	if len(siblings) == 0 {
		return deletePostCommitJob(ctx, tx, job)
	}
	ids := append(slices.Clone(siblings), job.ID)
	slices.Sort(ids)
	where, args := bindList("id", ids)
	if tx.dialect != "sqlite" {
		table := "post_commit_jobs"
		if tx.dialect == "mysql" {
			table += " FORCE INDEX (PRIMARY)"
		}
		rows, err := tx.QueryContext(ctx, "SELECT id FROM "+table+" WHERE "+where+" ORDER BY "+rowLockOrder(tx.dialect, "id")+" FOR UPDATE", args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	if err := deletePostCommitJob(ctx, tx, job); err != nil {
		return err
	}
	where, args = bindList("id", siblings)
	result, err := tx.ExecContext(ctx, `DELETE FROM post_commit_jobs WHERE workspace_key=? AND kind=? AND claim_token='' AND `+where, append([]any{job.Workspace, PostCommitProjectProgress}, args...)...)
	if err != nil {
		return err
	}
	if deleted, err := result.RowsAffected(); err != nil {
		return err
	} else if deleted != int64(len(siblings)) {
		return ErrConcurrentWrite
	}
	return nil
}

func (s *SQLiteStore) publishProjectProgress(ctx context.Context, job PostCommitJob, owner *ResourceRead, page progressPage) error {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := takeProgressJobs(ctx, tx, job, page.jobs); err != nil {
		return err
	}
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	workspace, id := job.Workspace, job.IDs[0]
	// The coverage row serializes only publishers of this project. It is
	// never read or locked by issue writers.
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_progress_coverage(workspace_id,project_hash,source_seq,generation)
        VALUES(?,?,0,0) ON CONFLICT(workspace_id,project_hash) DO UPDATE SET generation=project_progress_coverage.generation`, page.workspaceID, page.hash); err != nil {
		return err
	}
	var current, seq int64
	if err := tx.QueryRowContext(ctx, `SELECT generation,source_seq FROM project_progress_coverage WHERE workspace_id=? AND project_hash=?`+lock, page.workspaceID, page.hash).Scan(&current, &seq); err != nil {
		return err
	}
	if current != page.generation {
		return ErrConcurrentWrite
	}
	attempt := newSmallRecordAttempt(s, tx, owner, workspace, copyStamp{workspaceID: page.workspaceID}, nil)
	if err := page.lockTarget(ctx, attempt, id); err != nil {
		return err
	}
	var event domain.DomainEvent
	if page.changed {
		if err := tx.checkProjectWriter(ctx, workspace); err != nil {
			return err
		}
		p := page.project
		fields := slices.Clone(projectProgressJSONFields[:])
		values := []any{p.IssueCountHistory, p.ScopeHistory, p.CompletedScopeHistory, p.InProgressScopeHistory, p.ProgressHistory}
		if p.ProgressHistoryCompact || page.compact {
			fields = append(fields, "_flowProgressCompact")
			values = append(values, p.ProgressHistoryCompact)
		}
		if page.inline.size != 0 {
			if len(page.rootPatch) == 0 {
				return ErrBoundedMetadataCoverage
			}
			tx.metadataWritten = true
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=? AND workspace_id=?", page.rootPatch, workspace, page.workspaceID); err != nil {
				return err
			}
		} else if err := attempt.patchOffloadedRecordJSON(ctx, "projects", id, fields, values); err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "project.updated", AggregateID: id, CreatedAt: time.Now().UTC(), Payload: json.RawMessage(`{"progressHistory":true}`)}
		if err := attempt.insertEvent(ctx, event, nil); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE project_progress_coverage SET generation=generation+1,source_seq=? WHERE workspace_id=? AND project_hash=?`, max(seq, page.seq), page.workspaceID, page.hash); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if rec := telemetry.FromContext(ctx); rec != nil {
		now := time.Now()
		for _, ms := range page.enqueued {
			rec.RecordProgressQueueDuration(now.Sub(time.UnixMilli(ms)))
		}
	}
	if event.ID != "" {
		s.dropMetadataCache(ctx, workspace)
		if s.BoundedMetadataEnabled() && s.tryRefreshKnownMetadataSourceNow(ctx, workspace) != nil {
			// Share the pending repair with other commits in this workspace.
			s.markUnpublished(workspace)
		}
		// This is derived state. Notify readers after commit without
		// triggering project-edit webhooks or automation for an issue write.
		s.invalidateHotCache(ctx, workspace, event.Type, event.AggregateID)
		if sink := s.realtime(); sink != nil {
			sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, Payload: event.Payload, CreatedAt: event.CreatedAt})
		}
	}
	return nil
}

func (s *SQLiteStore) projectProgressPage(ctx context.Context, job PostCommitJob, owner *ResourceRead, input *issueHotInputs) (progressPage, error) {
	var p progressPage
	workspace, id := job.Workspace, job.IDs[0]
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	stamp, err := readMetadataStampWithCoverage(ctx, tx, workspace)
	if err != nil {
		return p, err
	}
	p.workspaceID = stamp.workspaceID
	p.hash = progressJobKey(p.workspaceID, id)
	prefix := "pg" + p.hash + ":"
	if job.ID != prefix+job.Subject {
		return p, ErrPostCommitLeaseLost
	}
	if err := p.collect(ctx, tx, job, prefix); err != nil {
		return p, err
	}
	err = tx.QueryRowContext(ctx, `SELECT generation FROM project_progress_coverage WHERE workspace_id=? AND project_hash=?`, p.workspaceID, p.hash).Scan(&p.generation)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	if err := p.readTarget(ctx, tx, owner, workspace, id); err != nil || p.project.ID == "" {
		return p, err
	}
	// Rebuild replaces the history slices; it never edits their old elements.
	// Retain just the headers for the transaction's split-row comparison.
	p.compact = p.project.ProgressHistoryCompact
	parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return p, err
	}
	defer release()
	policy := &ResourceRead{store: s}
	defer policy.Close()
	if err := policy.readDirectorySource(parser, tx, workspace, []string{"workspace", "states", "teamSettings"}, false, nil); err != nil {
		return p, err
	}
	input.source, policy.source = policy.source, nil
	input.data.TeamSettings = map[string]domain.TeamSettings{}
	work := &issueProgressWork{inputs: input, states: map[string]domain.WorkflowState{}}
	work.prepareTeams = input.prepareProgressTeams
	ctx = context.WithValue(ctx, issueProgressWorkKey{}, work)
	p.changed, err = work.rebuildQueuedProject(ctx, tx, workspace, &p.project, time.Now().UTC())
	if err == nil && p.changed && p.inline.size != 0 {
		err = p.prepareInline(ctx, tx, owner, workspace)
	}
	return p, err
}

// Limit the coalesced set by the job primary key. Only explicitly resolved
// source events contribute to the checkpoint. Unnumbered peers stay queued.
func (p *progressPage) collect(ctx context.Context, tx *sqlTx, job PostCommitJob, prefix string) error {
	rows, err := p.progressSources(ctx, tx, job, prefix)
	if err != nil {
		return err
	}
	pruned := false
	for _, item := range rows {
		var source PostCommitJob
		if err := json.Unmarshal(item.raw, &source); err != nil {
			return err
		}
		if item.key != prefix+source.Subject || !slices.Equal(job.IDs, source.IDs) {
			return ErrBoundedMetadataCoverage
		}
		if !item.seq.Valid && source.Subject != estimateBackfill {
			if item.key == job.ID {
				if !item.gone {
					return ErrRecordJournalUnavailable
				}
				pruned = true
			}
			continue
		}
		if item.key != job.ID {
			p.jobs = append(p.jobs, item.key)
		}
		if source.EnqueuedAtMS > 0 {
			p.enqueued = append(p.enqueued, source.EnqueuedAtMS)
		}
		p.seq = max(p.seq, item.seq.Int64)
	}
	if pruned {
		// A server of an earlier version prunes the journal without saving
		// this job's cursor. This snapshot contains every event up to the
		// floor, including the job's own unless it still waits for a number.
		var floor int64
		err := tx.QueryRowContext(ctx, `SELECT pruned FROM workspace_record_journal_heads h WHERE workspace_id=?
			AND NOT EXISTS (SELECT 1 FROM record_journal_event_pending WHERE event_id=?)
			AND NOT EXISTS (SELECT 1 FROM domain_event_sequencing WHERE workspace_id=? AND event_id=?)`,
			p.workspaceID, job.Subject, p.workspaceID, job.Subject).Scan(&floor)
		if errors.Is(err, sql.ErrNoRows) || err == nil && floor == 0 {
			return ErrRecordJournalUnavailable
		}
		if err != nil {
			return err
		}
		p.seq = max(p.seq, floor)
	}
	if p.seq == 0 && job.Subject != estimateBackfill {
		return ErrRecordJournalUnavailable
	}
	return nil
}

type progressSource struct {
	key  string
	seq  sql.NullInt64
	gone bool
	raw  []byte
}

func (p *progressPage) progressSources(ctx context.Context, tx *sqlTx, job PostCommitJob, prefix string) ([]progressSource, error) {
	var rows *sql.Rows
	var err error
	if tx.dialect == "mysql" {
		// Use the claim read for the bounded page. Both it and the mapping
		// read below use the same repeatable-read snapshot.
		rows, err = tx.QueryContext(ctx, `SELECT id,source_seq,1 AS claimed,data FROM post_commit_jobs
			WHERE id=? AND workspace_key=? AND claim_token=? AND kind=?
			UNION ALL
			SELECT * FROM (SELECT id,source_seq,0 AS claimed,data FROM post_commit_jobs
				WHERE id>=? AND id<? AND workspace_key=? AND kind=? AND claim_token='' AND due_at<=?
				ORDER BY id LIMIT ?) peers`, job.ID, job.Workspace, job.Token, job.Kind, prefix, prefix+"z", job.Workspace, job.Kind, postCommitDue(job.Kind, time.Now()), progressJobBatch-1)
	} else {
		var claimed int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM post_commit_jobs WHERE id=? AND workspace_key=? AND claim_token=? AND kind=?`, job.ID, job.Workspace, job.Token, job.Kind).Scan(&claimed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrPostCommitLeaseLost
			}
			return nil, err
		}
		// Seek by the project hash. The claimed row is checked explicitly
		// and never competes for a slot with unclaimed siblings.
		query := `SELECT q.id,COALESCE(q.source_seq,j.seq),j.id IS NULL,q.data FROM (
			SELECT id,source_seq,data FROM post_commit_jobs WHERE id=?
			UNION ALL
			SELECT * FROM (SELECT id,source_seq,data FROM post_commit_jobs
				WHERE id>=? AND id<? AND workspace_key=? AND kind=? AND claim_token='' AND due_at<=?
				ORDER BY id LIMIT ?) peers
		) q ` + progressJobJournalJoin(tx.dialect)
		// The suffix is an event ID generated in the application.
		end := prefix + "z"
		rows, err = tx.QueryContext(ctx, query, job.ID, prefix, end, job.Workspace, job.Kind, postCommitDue(job.Kind, time.Now()), progressJobBatch-1, p.workspaceID, p.workspaceID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []progressSource
	var ids []string
	claim := -1
	for rows.Next() {
		var item progressSource
		var owned bool
		flag := &item.gone
		if tx.dialect == "mysql" {
			flag = &owned
		}
		if err := rows.Scan(&item.key, &item.seq, flag, &item.raw); err != nil {
			return nil, err
		}
		if item.key == job.ID && (tx.dialect != "mysql" || owned) {
			claim = len(items)
		}
		if tx.dialect == "mysql" && !item.seq.Valid {
			ids = append(ids, strings.TrimPrefix(item.key, prefix))
		}
		items = append(items, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if claim < 0 {
		return nil, ErrPostCommitLeaseLost
	}
	// UNION ALL need not return the claim first. Resolve its cursor and
	// validate it before decoding any peer, preserving peer order.
	if claim != 0 {
		first := items[claim]
		copy(items[1:claim+1], items[:claim])
		items[0] = first
	}
	if len(ids) == 0 {
		return items, nil
	}

	// Jobs and event mappings can have different collations. Seek by
	// bound event IDs and join the returned spellings by exact bytes.
	where, args := bindList("e.event_id", ids)
	rows, err = tx.QueryContext(ctx, `SELECT e.event_id,j.seq FROM record_journal_events e FORCE INDEX (PRIMARY)
		STRAIGHT_JOIN record_journal j ON j.id=e.journal_id AND j.workspace_id=?
		WHERE e.workspace_id=? AND `+where, append([]any{p.workspaceID, p.workspaceID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sequences := make(map[string]sql.NullInt64, len(ids))
	for rows.Next() {
		var id string
		var seq sql.NullInt64
		if err := rows.Scan(&id, &seq); err != nil {
			return nil, err
		}
		sequences[id] = seq
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for i := range items {
		if !items[i].seq.Valid {
			seq, found := sequences[strings.TrimPrefix(items[i].key, prefix)]
			items[i].seq, items[i].gone = seq, !found
		}
	}
	return items, nil
}

func progressJobJournalJoin(dialect string) string {
	suffix := recordJournalIdentitySQL(dialect, fmt.Sprintf("SUBSTR(q.id,%d)", progressJobPrefixLen+1))
	relation := "j.id=e.journal_id"
	if dialect == "sqlite" {
		relation = "j.id=COALESCE(e.journal_id,'rje:'||" + suffix + ")"
	}
	return ` LEFT JOIN record_journal_events e ON e.event_id=` + suffix + ` AND e.workspace_id=?
		 LEFT JOIN record_journal j ON ` + relation + ` AND j.workspace_id=?`
}

// Save only the true cursor of each still-pending source. A journal floor,
// the workspace head or another project's cursor cannot prove coverage.
// Selection does not lock the queue. Completed jobs disappear harmlessly
// before the exact-key updates, in the same transaction as pruning.
func retainProgressJobSequences(ctx context.Context, tx *sqlTx, workspaceID string, ids []string) error {
	where, args := bindList("j.id", ids)
	rows, err := tx.QueryContext(ctx, `SELECT q.id,j.seq FROM post_commit_jobs q `+progressJobJournalJoin(tx.dialect)+`
		WHERE q.workspace_key=(SELECT `+recordJournalIdentitySQL(tx.dialect, "workspace_key")+` FROM workspace_states WHERE workspace_id=?)
		AND q.kind=? AND q.source_seq IS NULL AND `+where+` ORDER BY q.id`, append([]any{workspaceID, workspaceID, workspaceID, PostCommitProjectProgress}, args...)...)
	if err != nil {
		return err
	}
	type retained struct {
		id  string
		seq int64
	}
	var pending []retained
	for rows.Next() {
		var item retained
		if err := rows.Scan(&item.id, &item.seq); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, item := range pending {
		if _, err := tx.ExecContext(ctx, `UPDATE post_commit_jobs SET source_seq=? WHERE id=? AND kind=? AND source_seq IS NULL`, item.seq, item.id, PostCommitProjectProgress); err != nil {
			return err
		}
	}
	return nil
}

// Project descriptions and revisions may be much larger than the histories.
// Decode only fields owned by progress, with the existing work admission.
func readProgressFields(ctx context.Context, owner *ResourceRead, input io.ReaderAt, size int64, project *domain.Project) error {
	scanner := progressRecordScanner(ctx, input, metadataCollectionRange{size: size})
	if err := scanner.spaces(); err != nil {
		return err
	}
	err := scanner.object(func(key, part metadataCollectionRange) error {
		if key.size > 256 {
			return nil
		}
		var name string
		if err := decodeProgressJSONPart(input, key, &name); err != nil {
			return err
		}
		var dst any
		switch strings.ToLower(name) {
		case "id":
			dst = &project.ID
		case "startdate":
			dst = &project.StartDate
		case "_flowprogresscompact":
			dst = &project.ProgressHistoryCompact
		case "issuecounthistory":
			dst = &project.IssueCountHistory
		case "scopehistory":
			dst = &project.ScopeHistory
		case "completedscopehistory":
			dst = &project.CompletedScopeHistory
		case "inprogressscopehistory":
			dst = &project.InProgressScopeHistory
		case "progresshistory":
			dst = &project.ProgressHistory
		default:
			return nil
		}
		if err := owner.reserve(ctx, 4096+uint64(part.size)*8); err != nil {
			return err
		}
		return json.NewDecoder(io.NewSectionReader(input, part.offset, part.size)).Decode(dst)
	}, 0)
	return err
}

// An issue can be queued while projects are stored in rows and consumed
// after an import or restore has moved the collection back into the root.
// Remember the physical occurrence in this snapshot. Only the first matching
// project receives issue deltas, as in refreshIssueProjectProgress.
func (p *progressPage) readTarget(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace, id string) error {
	s := owner.store
	parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	read, err := s.metadataCollectionsInSnapshot(parser, tx, workspace, true, 0, "projects")
	if err != nil {
		return err
	}
	defer read.Close()
	if err := read.scanRoot(nil); err != nil {
		return err
	}
	field := read.collections["projects"]
	if field.occurrences > 1 || (field.manifest != "" && field.manifest != "array") {
		return ErrBoundedMetadataCoverage
	}
	if !field.inlineNil {
		defer read.snapshot.readScope()()
		err := read.scanner(field.inline).array(func(part metadataCollectionRange) error {
			if field.manifest != "" {
				return ErrBoundedMetadataCoverage
			}
			in := io.NewSectionReader(read.rootSource(), part.offset, part.size)
			header := &ResourceRead{store: s}
			defer header.Close()
			var project domain.Project
			lookup := taskIssueJSON{ctx: parser, input: in, owner: header, fields: map[reflect.Type][]string{reflect.TypeFor[domain.Project](): {"ID"}}}
			if err := lookup.project(metadataCollectionRange{size: part.size}, reflect.ValueOf(&project).Elem(), 0); err != nil {
				return err
			}
			if project.ID != id {
				return nil
			}
			p.inline = part
			if err := readProgressFields(ctx, owner, in, part.size, &p.project); err != nil {
				return err
			}
			if p.project.ID != id {
				return ErrBoundedMetadataCoverage
			}
			return ErrMetadataIterationDone
		}, 0)
		if err != nil && !errors.Is(err, ErrMetadataIterationDone) {
			return err
		}
	}
	var deleted int
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(v.version,0),COALESCE(v.deleted,1),r.version,m.generation FROM record_versions r
 CROSS JOIN record_journal_mode m LEFT JOIN record_versions v ON v.workspace_key=r.workspace_key AND v.field='projects' AND v.record_key=?
 WHERE r.workspace_key=? AND r.field='@core' AND r.record_key='root' AND r.deleted=0 AND m.id=1 AND m.enabled=1 AND m.capturing=1`, id, workspace).Scan(&p.version, &deleted, &p.rootVersion, &p.journal)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRecordJournalCoverage
	}
	if err != nil {
		return err
	}
	if deleted != 0 {
		var exists int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, id).Scan(&exists)
		if err == nil {
			return ErrRecordJournalCoverage
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return nil
	}
	if field.manifest != "array" || p.inline.size != 0 {
		return ErrBoundedMetadataCoverage
	}
	if err := owner.withProgressRecord(ctx, tx, workspace, id, func(input io.ReaderAt, size int64) error {
		return readProgressFields(ctx, owner, input, size, &p.project)
	}); err != nil {
		return err
	}
	if p.project.ID != id {
		return ErrBoundedMetadataCoverage
	}
	return nil
}

// Validate the root as well as the key. A tombstone alone cannot distinguish
// a removed project from the same ID restored inline. An absent version has
// no row to lock, so reserve it until the transaction ends.
func (p *progressPage) lockTarget(ctx context.Context, a *smallRecordAttempt, id string) error {
	tx, workspace := a.tx, a.workspace
	row := p.project.ID != "" && p.inline.size == 0
	if p.inline.size != 0 && p.changed {
		var found int
		if err := tx.QueryRowContext(ctx, "SELECT 1 FROM workspace_states WHERE workspace_key=? AND workspace_id=?"+a.lock, workspace, p.workspaceID).Scan(&found); err != nil {
			return err
		}
	}
	err := a.lockRecord(ctx, "projects", id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if (err == nil) != row {
		return ErrConcurrentWrite
	}
	rootLock := a.shareLock
	if p.inline.size != 0 && p.changed {
		rootLock = a.lock
	}
	var root int64
	err = tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0"+rootLock, workspace).Scan(&root)
	if err != nil {
		return err
	}
	if root != p.rootVersion {
		return ErrConcurrentWrite
	}
	generation, err := residentJournalGeneration(ctx, tx)
	if err != nil {
		return err
	}
	if generation == "" || generation != p.journal {
		return ErrConcurrentWrite
	}
	if p.version == 0 {
		reserve := `INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES(?,'projects',?,0,1)`
		if tx.dialect == "mysql" {
			reserve += " ON DUPLICATE KEY UPDATE version=version"
		} else {
			reserve += " ON CONFLICT DO NOTHING"
		}
		if _, err := tx.ExecContext(ctx, reserve, workspace, id); err != nil {
			return err
		}
	}
	var version int64
	var deleted int
	if err := tx.QueryRowContext(ctx, "SELECT version,deleted FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=?"+a.lock, workspace, id).Scan(&version, &deleted); err != nil {
		return err
	}
	if version != p.version || (deleted == 0) != row {
		return ErrConcurrentWrite
	}
	if p.version == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=? AND version=0 AND deleted=1`, workspace, id); err != nil {
			return err
		}
	}
	return checkRecordJournalCoverage(ctx, tx, workspace)
}

// Assemble only the matching object outside the publication transaction.
// All bytes outside its span, including duplicate IDs and offload markers,
// are carried verbatim from the versioned snapshot.
func (p *progressPage) prepareInline(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace string) error {
	var size int64
	if err := tx.QueryRowContext(ctx, "SELECT "+owner.byteLength("data")+" FROM workspace_states WHERE workspace_key=?", workspace).Scan(&size); err != nil {
		return err
	}
	end := p.inline.offset + p.inline.size
	if size < end || size > maxProjectProgressRewriteBytes {
		return ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, uint64(size)*4+uint64(p.inline.size)*6+8192); err != nil {
		return err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", workspace).Scan(&raw); err != nil {
		return err
	}
	if int64(len(raw)) != size {
		return ErrConcurrentWrite
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw[p.inline.offset:end], &object); err != nil {
		return err
	}
	project := p.project
	budget := boundedDiscussionAttempt{owner: owner}
	for i, points := range [...][]domain.ProjectProgressHistoryPoint{project.IssueCountHistory, project.ScopeHistory, project.CompletedScopeHistory, project.InProgressScopeHistory, project.ProgressHistory} {
		name := projectProgressJSONFields[i]
		delete(object, name)
		if len(points) == 0 {
			continue
		}
		if err := budget.reserveValue(ctx, points); err != nil {
			return err
		}
		value, err := json.Marshal(points)
		if err != nil {
			return err
		}
		object[name] = value
	}
	delete(object, "_flowProgressCompact")
	if project.ProgressHistoryCompact {
		object["_flowProgressCompact"] = json.RawMessage("true")
	}
	encoded, err := marshalMetadataRawObject(object)
	if err != nil {
		return err
	}
	n := size - p.inline.size + int64(len(encoded))
	if n > maxProjectProgressRewriteBytes {
		return ErrMetadataWorkBudget
	}
	p.rootPatch = make([]byte, 0, n)
	p.rootPatch = append(p.rootPatch, raw[:p.inline.offset]...)
	p.rootPatch = append(p.rootPatch, encoded...)
	p.rootPatch = append(p.rootPatch, raw[end:]...)
	return nil
}
