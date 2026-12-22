package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"time"

	"flow/api/internal/domain"
)

// The scheduler supplies the target and sweep time separately from the
// public event payload. Untyped callbacks cannot opt in by sending the map.
type scheduledIssueArchive struct {
	team string
	at   time.Time
}

func ScheduledIssueArchiveScope(team string, at time.Time) IssueMutationScope {
	return IssueMutationScope{Payload: map[string]string{"automation": "archive"}, archive: &scheduledIssueArchive{team: team, at: at}}
}

func (s *SQLiteStore) archivePointWrite(ctx context.Context, expected *int64, scope IssueMutationScope) bool {
	ids, _ := ctx.Value(issueRecordMutationContext{}).([]string)
	if len(ids) != 1 || ids[0] == "" || scope.archive == nil || scope.archive.team == "" || scope.archive.at.IsZero() || expected == nil || *expected <= 0 ||
		!s.BoundedMetadataEnabled() || !s.metadataResidency.requireCoverage || !s.RecordJournalReady() ||
		scope.IncludeFamily || scope.NewParentID != "" || len(scope.RelatedIDs) != 0 || scope.RebaseVersion != nil ||
		issueRenumbering(ctx) || ChatMutationKey(ctx) != "" || ctx.Value(issuePointWritePolicyKey{}) != nil || workspaceReadPinned(ctx) {
		return false
	}
	_, actor := actorFromContext(ctx)
	return !actor && reflect.DeepEqual(scope.Payload, map[string]string{"automation": "archive"})
}

var errArchiveNeedsInstall = errors.New("scheduled archive requires the ordinary issue writer")

// Read the scheduler's settings and default viewer from SQL. The private
// projection has no publication rights and pins just the versions needed
// to validate eligibility while holding the issue row.
func (s *SQLiteStore) issueArchiveSnapshot(ctx context.Context, workspace string) (domain.Bootstrap, *metadataLogicalSource, error) {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	defer tx.Rollback()
	owner := &ResourceRead{store: s}
	defer owner.Close()
	fields := []string{"workspace", "viewer", "viewerRole", "teams", "teamParents", "teamSettings", "workspaceSettings", "states", "users", "projects", "labels"}
	parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	defer release()
	ids, _ := ctx.Value(issueRecordMutationContext{}).([]string)
	if len(ids) != 1 || ids[0] == "" {
		return domain.Bootstrap{}, nil, ErrBoundedMetadataCoverage
	}
	// The scheduler also passes the candidate version. UpdateIssueRecord
	// checks it under lock before applying the archive.
	rows := s.newIssueMutationRows(tx, workspace)
	defer rows.Close()
	records, err := rows.load(ctx, ids, false)
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	directory := s.lifecycleDirectory()
	if record, ok := records[ids[0]]; ok {
		directory.issue(record.issue)
		directory.add("teamSettings", record.issue.Team.ID)
		directory.add("teamParents", record.issue.Team.ID)
	}
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	if err := s.issueLifecycleSource(directory.context(parser), owner, tx, workspace, stamp, fields); err != nil {
		return domain.Bootstrap{}, nil, err
	}
	source := owner.source
	data, _, err := s.projectLogicalPolicy(ctx, source, func(n uint64) error { return owner.reserve(ctx, n) })
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	state := &coldPublishState{stamp: source.Stamp()}
	var root int64
	err = tx.QueryRowContext(ctx, `SELECT m.generation,r.version FROM record_journal_mode m CROSS JOIN record_versions r
 WHERE m.id=1 AND m.enabled=1 AND m.capturing=1 AND r.workspace_key=? AND r.field='@core' AND r.record_key='root' AND r.deleted=0`, workspace).Scan(&state.generation, &root)
	if err != nil {
		return domain.Bootstrap{}, nil, err
	}
	if err := state.readFieldVersions(ctx, tx, workspace); err != nil {
		return domain.Bootstrap{}, nil, err
	}
	state.records = map[string]map[string]coldPublishRecord{"@core": {"root": {version: root}}}
	source.pinFenceState(workspace, state)
	owner.source = nil
	return data, source, nil
}

// Lock only after the issue row. A settings writer may already have the
// counter and need our epoch. Never wait for the reverse lock order.
// The age threshold is not an authorization field. Protect its field
// counter and the root (default viewer, inline settings and layout) as
// well as the epoch, then compare the SQL versions.
func (s *SQLiteStore) lockIssueArchive(ctx context.Context, tx *sqlTx, workspace string, source *metadataLogicalSource) error {
	stamp := source.Stamp()
	lock := authzEpochLockClause(s.dialect, authzEpochShared)
	if lock != "" {
		lock += " NOWAIT"
	}
	var root, teams, settings int64
	var generation string
	err := tx.QueryRowContext(ctx, `SELECT m.generation,r.version,t.version,a.version
 FROM record_journal_mode m CROSS JOIN record_versions r
 JOIN metadata_field_versions t ON t.workspace_key=r.workspace_key AND t.field='teams'
 JOIN metadata_field_versions a ON a.workspace_key=r.workspace_key AND a.field='teamSettings'
 WHERE m.id=1 AND m.enabled=1 AND m.capturing=1 AND r.workspace_key=? AND r.field='@core' AND r.record_key='root' AND r.deleted=0`+lock, workspace).Scan(&generation, &root, &teams, &settings)
	if errors.Is(err, sql.ErrNoRows) {
		return errArchiveNeedsInstall
	}
	if err != nil {
		return workflowLockError(tx, err)
	}
	var epoch int64
	err = tx.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?"+lock, stamp.workspaceID).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) && s.dialect != "sqlite" {
		if _, err = tx.ExecContext(ctx, "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT DO NOTHING", stamp.workspaceID); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?"+lock, stamp.workspaceID).Scan(&epoch)
	}
	if err != nil && !(s.dialect == "sqlite" && errors.Is(err, sql.ErrNoRows)) {
		return workflowLockError(tx, err)
	}
	if root <= 0 || generation == "" || epoch < 0 || teams < 0 || settings < 0 {
		return ErrRecordJournalCoverage
	}
	live, err := readMetadataStampWithCoverage(ctx, tx, workspace)
	if err != nil {
		return err
	}
	base := source.fenceState.Load()
	if live.workspaceID != stamp.workspaceID || base == nil || base.generation != generation ||
		base.records["@core"]["root"].version != root || base.fieldVersions["teams"] != teams ||
		base.fieldVersions["teamSettings"] != settings {
		return ErrConcurrentWrite
	}
	return nil
}

func (a *scheduledIssueArchive) eligible(data *domain.Bootstrap, issue domain.Issue) bool {
	months := data.TeamSettings[a.team].AutoArchiveMonths
	return issue.Team.ID == a.team && issue.ArchivedAt == nil && months > 0 && issue.UpdatedAt.Before(a.at.AddDate(0, -months, 0)) &&
		(issue.State.Type == "completed" || issue.State.Type == "canceled") &&
		slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == a.team })
}

func (a *scheduledIssueArchive) matches(original domain.Issue, rows []domain.Issue, target *domain.Issue) bool {
	if len(rows) != 1 || target != &rows[0] {
		return false
	}
	original.ArchivedAt = &a.at
	original.UpdatedAt = a.at
	return reflect.DeepEqual(&original, target)
}
