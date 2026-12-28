package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"

	"flow/api/internal/domain"
)

// IssueWriteAuthorizationRequest selects the same child-write inputs as the
// issue-record alias. Query retains the caller's original SQL visibility.
type IssueWriteAuthorizationRequest struct {
	Query                     IssueRecordQuery
	IDs                       []string
	CommentIssueID, CommentID string
	CommentCreationIssueID    string
	FullPermissions           bool
	CommentActionValidation   bool
	PointPolicy               bool
	PathReference             string
	TeamIDs                   []string
	ProjectID, CycleID        string
	AssigneeID                string
	// PolicyNeutral marks a point write that cannot change authorization
	// (IssueUpdatePolicyNeutral). Its commit holds the epoch shared.
	PolicyNeutral bool
	// Snapshot decides a point policy from the caller's pinned snapshot
	// alone. The installed workspace is neither read nor compared.
	Snapshot bool
}

func (r *IssueWriteAuthorizationRead) HasPointPolicy() bool {
	return r != nil && r.pointPolicy
}

// IssueWriteAuthorizationRead owns authorization headers, not a mutation
// preimage. Callers must not use Data as a complete workspace projection.
type IssueWriteAuthorizationRead struct {
	Data                    domain.Bootstrap
	ResolvedPathID          string
	owner                   *ResourceRead
	installed               *InstalledMetadataRead
	query                   IssueRecordQuery
	projectionScope         ViewerProjectionScope
	fullPermissions         bool
	commentActionValidation bool
	recurrenceTiming        bool
	pointPolicy             bool
	commentPolicy           *commentCreationPolicy
	pointPolicyNeutral      bool
	pointStamp              copyStamp
	pointEpoch              string
	pointCredential         bool
	snapshot                bool
	pointPathCandidate      string
	once                    sync.Once
}

func (r *IssueWriteAuthorizationRead) Close() {
	if r != nil {
		r.once.Do(func() {
			r.Data = domain.Bootstrap{}
			r.query = IssueRecordQuery{}
			r.projectionScope = ViewerProjectionScope{}
			r.owner.Close()
			r.installed.Close()
		})
	}
}

// ReleaseHeaders gives back the issue headers once the request is authorized,
// for a write that reads its issues again. Kept until the response, they would
// look like other requests' work and turn a write too large for the budget into
// a retryable refusal.
func (r *IssueWriteAuthorizationRead) ReleaseHeaders() {
	if r != nil {
		r.Data = domain.Bootstrap{}
		r.owner.Close()
	}
}

func (r *IssueWriteAuthorizationRead) Context(ctx context.Context) (context.Context, error) {
	if r.snapshot {
		return ctx, ctx.Err() // The caller owns the pinned transaction.
	}
	ctx, err := r.installed.Context(ctx)
	if err == nil && r.HasPointPolicy() && r.pointEpoch != "" {
		ctx = context.WithValue(ctx, issuePointWritePolicyKey{}, r)
	}
	if err == nil && r.commentPolicy != nil {
		ctx = context.WithValue(ctx, commentCreationPolicyKey{}, *r.commentPolicy)
	}
	return ctx, err
}

type commentCreationPolicyKey struct{}

var errCommentPolicySourceStale = errors.New("comment authorization source behind")

// Keep only immutable bindings across the handler handoff and write retries.
// The issue grant itself is still evaluated by the normal child authorization.
type commentCreationPolicy struct {
	store                                        *SQLiteStore
	workspace, workspaceID, viewer, issue, epoch string
	// credential: an API key authorized the comment, not a cookie session.
	credential bool
	journal    commentCursor
}

type issuePointWritePolicyKey struct{}

// IssueUpdatePolicyNeutral reports whether a point edit leaves the team and parent unchanged.
func IssueUpdatePolicyNeutral(update domain.IssueUpdateInput) bool {
	return update.TeamID == nil && update.ParentID == nil
}

// Lock the policy through commit. A revoked preflight can be repeated before
// the mutation callback runs, including when a peer committed the revocation.
// A policy-neutral write holds the epoch shared, so such writes on other
// issues commit side by side; a team or parent move holds it exclusively,
// as its own trigger then bumps the epoch.
func (s *SQLiteStore) validateIssuePointWrite(ctx context.Context, tx *sqlTx, workspace string, priority *issuePriorityInputs) error {
	read, _ := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
	if read == nil {
		return nil
	}
	if s != read.owner.store || workspace != read.query.Workspace {
		return ErrAuthForbidden
	}
	workspaceID := read.pointStamp.workspaceID
	mode := authzEpochExclusive
	if read.pointPolicyNeutral {
		mode = authzEpochShared
	}
	lock := authzEpochLockClause(s.dialect, mode)
	var locked int64
	err := tx.QueryRowContext(ctx, `SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?`+lock, workspaceID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) && s.dialect != "sqlite" {
		_, err = tx.ExecContext(ctx, `INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT DO NOTHING`, workspaceID)
		// A concurrent initializer may have inserted zero first. A conflict
		// alone does not hold that row through this transaction on PostgreSQL.
		if err == nil {
			err = tx.QueryRowContext(ctx, `SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?`+lock, workspaceID).Scan(&locked)
		}
	}
	if err != nil && !(s.dialect == "sqlite" && errors.Is(err, sql.ErrNoRows)) {
		return err
	}
	epoch, err := s.issuePointEpoch(ctx, tx, read, priority)
	if err == nil && epoch != read.pointEpoch &&
		(s.dialect != "sqlite" || read.pointCredential || readSQLiteSessionPolicyEpoch(ctx, tx, workspaceID, read.pointEpoch) != epoch) {
		return issuePointPolicyChanged(!read.pointCredential && s.dialect == "sqlite")
	}
	return beforeCommitReadError(ctx, err)
}

func (r *IssueWriteAuthorizationRead) TransferOutput(ctx context.Context) error {
	if r == nil || !registerMetadataOutputClose(ctx, r.Close) {
		r.Close()
		return recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
	}
	return nil
}

// ValidatePointPolicy checks the authority again after the issue and target
// reads, and before the handler reuses the authorization inputs.
func (r *IssueWriteAuthorizationRead) ValidatePointPolicy(ctx context.Context) error {
	if !r.HasPointPolicy() {
		return ErrBoundedMetadataCoverage
	}
	s := r.owner.store
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db {
		// A borrower cannot validate against live SQL on SQLite's sole connection.
		if s.db.Stats().MaxOpenConnections == 1 {
			return ErrRecordJournalUnavailable
		}
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{})
	}
	// This live, single-statement check must not queue behind the
	// transaction whose snapshot we just left.
	stamp, epoch, err := s.accessStampAndEpoch(s.db.withCriticalReads(ctx), r.query.Workspace)
	if err != nil {
		return err
	}
	if stamp.workspaceID != r.pointStamp.workspaceID || epoch == "" && stamp != r.pointStamp ||
		epoch != r.pointEpoch && (r.pointCredential || s.sessionPolicyEpoch(ctx, stamp.workspaceID, r.pointEpoch) == "") {
		return issuePointPolicyChanged(!r.pointCredential && s.dialect == "sqlite")
	}
	return ctx.Err()
}

func (s *SQLiteStore) BeginIssueWriteAuthorizationRead(ctx context.Context, userID string, key *domain.APIKey, request IssueWriteAuthorizationRequest) (_ *IssueWriteAuthorizationRead, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	if len(request.IDs) > 1000 {
		return nil, ErrIssueQuery
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	if request.Snapshot {
		return s.beginIssueSnapshotAuthorization(ctx, userID, key, request)
	}
	read := &IssueWriteAuthorizationRead{owner: &ResourceRead{store: s}, query: request.Query, fullPermissions: request.FullPermissions, commentActionValidation: request.CommentActionValidation, pointPolicy: request.PointPolicy, pointPolicyNeutral: request.PointPolicy && request.PolicyNeutral}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if request.CommentActionValidation && issueRecordSQLSnapshot(ctx) {
		binding, _, err := s.directorySnapshot(ctx, read.query.Workspace, userID)
		if err != nil {
			return nil, err
		}
		read.snapshot = true
		fields := []string{"workspace", "workspaceSettings", "teams", "teamSettings", "users", "userSettings", "commentActions", "states", "labels"}
		if err := read.owner.recoverSnapshotSource(ctx, binding.reader, binding.workspace, binding.stamp, fields); err != nil {
			return nil, err
		}
	} else {
		installed, found, err := s.BeginInstalledMetadataRead(ctx, request.Query.Workspace)
		if err != nil || !found {
			if err == nil {
				err = ErrAuthForbidden
			}
			return nil, err
		}
		read.installed = installed
		read.owner.source, err = installed.retainSource(ctx, installed.workspace)
		if err != nil {
			return nil, err
		}
		if read.query.Workspace == "" {
			read.query.Workspace = installed.workspace
		}
	}
	if err = read.owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	cost := uint64(len(request.IDs))*32 + 4096
	for _, id := range request.IDs {
		if uint64(len(id)) > (uint64(metadataWorkBytes())-cost)/8 {
			return nil, ErrMetadataWorkBudget
		}
		cost += uint64(len(id)) * 8
	}
	if err = read.owner.reserve(ctx, cost); err != nil {
		return nil, err
	}
	read.query.Filter = IssueFilter{Field: "id", Values: slices.Clone(request.IDs)}
	read.query.Archived, read.query.Limit, read.query.Cursor = "all", 500, ""
	read.query.GroupValue, read.query.GroupValues = nil, nil
	read.query.TeamIDs, read.query.ProjectIDs, read.query.StateIDs = nil, nil, nil
	read.query.Text = ""
	if request.CommentCreationIssueID != "" && s.metadataResidency.requireCoverage {
		if userID == "" || request.PointPolicy || !slices.Contains(request.IDs, request.CommentCreationIssueID) {
			return nil, ErrAuthForbidden
		}
		read.commentPolicy = &commentCreationPolicy{store: s, workspace: read.query.Workspace, viewer: userID, issue: request.CommentCreationIssueID, credential: key != nil}
	}
	if request.PointPolicy {
		if err = read.loadPointIssuePolicy(ctx, userID, key, request); err != nil {
			return nil, err
		}
		return read, nil
	}
	if err = read.loadPolicy(ctx, userID, key); err != nil {
		if errors.Is(err, errCommentPolicySourceStale) {
			// loadPolicy has closed its transaction. Never refresh a caller's
			// pinned view or carry the original visibility query across a reload.
			if _, pinned := ctx.Value(metadataLogicalReadKey{}).(metadataLogicalRead); pinned {
				return nil, issuePointPolicyChanged(false)
			}
			if read, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && read.reader != nil {
				return nil, issuePointPolicyChanged(false)
			}
			workspace := read.query.Workspace
			read.Close()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := s.refreshDiscussionCreation(ctx, workspace); err != nil {
				return nil, err
			}
			return nil, issuePointPolicyChanged(true)
		}
		return nil, err
	}
	read.Data.Comments = map[string][]domain.Comment{}
	if read.commentPolicy == nil {
		if err = read.loadIssueHeaders(ctx); err != nil {
			return nil, err
		}
	}
	if request.CommentID != "" {
		if err = read.loadCommentHeader(ctx, request.CommentIssueID, request.CommentID); err != nil {
			return nil, err
		}
	}
	return read, nil
}
