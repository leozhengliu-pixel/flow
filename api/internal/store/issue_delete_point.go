package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"flow/api/internal/domain"
)

type issueDeleteSessionKey struct{}

type issueDeleteSession struct {
	// Account, epoch and credential lifetime checks match session creation.
	// Deletion uses its own transactional issue permission check.
	issueCreateSession
	id string
	// Only this revision certified that trash has its own record rows.
	rowTrashAt copyStamp
}

// WithIssueDeleteSession retains the original target, caller and grant
// across retries. A record selector alone is not a session credential.
func (s *SQLiteStore) WithIssueDeleteSession(ctx context.Context, workspace, workspaceID, token string, selection IssueDeleteSelection, allowed func(domain.Bootstrap, string, SessionAuthentication, bool, bool) bool) (context.Context, error) {
	if !s.SmallRecordWritesEnabled() || !s.RecordJournalReady() || selection.Key != nil || selection.KeepChildren || selection.ID == "" {
		return ctx, nil
	}
	actor, ok := actorFromContext(ctx)
	if !ok || actor.ID != selection.Principal || actor.App || actor.Via != nil || actor.OAuthClientID != "" || token == "" || allowed == nil || workspace == "" || workspaceID == "" {
		return ctx, ErrAuthForbidden
	}
	if audit, present := AuditRequestFrom(ctx); present && (audit.ActorType != AuditActorUser || audit.ActorID != actor.ID || audit.UserID != actor.ID) {
		return ctx, ErrAuthForbidden
	}
	var trash sql.NullString
	stamp, epoch, err := s.readAccessStampForWrite(ctx, s.db, workspace, nil, &WriteCollections{trash: &trash}, nil)
	// The epoch query also joins the journal mode. Missing journal state
	// must not be mistaken for a revoked workspace.
	if errors.Is(err, sql.ErrNoRows) {
		current, lookupErr := readMetadataStamp(ctx, s.db, workspace)
		if errors.Is(lookupErr, sql.ErrNoRows) || lookupErr == nil && current.workspaceID != workspaceID {
			return ctx, ErrAuthForbidden
		}
		if lookupErr != nil {
			return ctx, lookupErr
		}
		return ctx, ErrRecordJournalCoverage
	}

	if err != nil {
		return ctx, err
	}
	if stamp.workspaceID != workspaceID || epoch == "" {
		return ctx, ErrAuthForbidden
	}
	var rowTrashAt copyStamp
	if trash.String == "array" {
		rowTrashAt = stamp
	}
	return context.WithValue(ctx, issueDeleteSessionKey{}, issueDeleteSession{
		id: selection.ID, rowTrashAt: rowTrashAt,
		issueCreateSession: issueCreateSession{
			store: s, workspace: workspace, workspaceID: workspaceID, actor: actor.ID, epoch: epoch,
			session: projectResourceSession{token: token, methodAllowed: allowed},
		},
	}), nil
}

func (b issueDeleteSession) matches(ctx context.Context, store *SQLiteStore, workspace string, p *issueDeleteImage) bool {
	actor, ok := actorFromContext(ctx)
	return ok && !actor.App && actor.Via == nil && actor.OAuthClientID == "" && actor.ID == b.actor &&
		store == b.store && workspace == b.workspace && store.SmallRecordWritesEnabled() && store.RecordJournalReady() &&
		p.selection.ID == b.id && p.selection.Principal == b.actor && !p.selection.KeepChildren && p.selection.Key == nil
}

func (b issueDeleteSession) verifySession(ctx context.Context, a *smallRecordAttempt, role string) (time.Time, error) {
	if a.base.workspaceID != b.workspaceID {
		return time.Time{}, ErrAuthForbidden
	}
	if err := lockDocumentJournalMode(ctx, a.tx); err != nil {
		return time.Time{}, err
	}
	epoch, err := readAuthzEpoch(ctx, a.tx, b.workspaceID)
	if err != nil {
		return time.Time{}, beforeCommitReadError(ctx, err)
	}
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
	var auth projectResourceFence
	if err := auth.validateSession(ctx, a, b.session, b.actor, role); err != nil {
		return time.Time{}, err
	}
	if auth.expires == nil {
		return time.Time{}, ErrAuthForbidden
	}
	if epoch != b.epoch {
		return time.Time{}, ErrResourceAccessChanged
	}
	return *auth.expires, nil
}

var errIssueDeleteComplex = errors.New("issue deletion requires the complete relationship writer")

func (b issueDeleteSession) standalone(ctx context.Context, a *smallRecordAttempt, p *issueDeleteImage, data domain.Bootstrap) error {
	if len(data.Issues) != 1 || len(p.deleting) != 1 || !p.deleting[b.id] || len(p.ordinals) != 0 {
		return errIssueDeleteComplex
	}
	issue := data.Issues[0]
	if issue.ID != b.id || issue.Creator.ID != b.actor || issue.Project != nil || issue.ParentID != nil || len(issue.SubIssueIDs) != 0 ||
		len(issue.Relations) != 0 || len(issue.Permissions) != 0 {
		return errIssueDeleteComplex
	}
	// A permission deletion would advance our own authorization epoch.
	// Check SQL too, even if the decoded header had no permissions.
	var one int
	err := a.tx.QueryRowContext(ctx, "SELECT 1 FROM issue_permission_records WHERE workspace_key=? AND issue_id=? LIMIT 1", a.workspace, b.id).Scan(&one)
	if err == nil {
		return errIssueDeleteComplex
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A peer can commit while we wait for the target lock. Recheck
	// the selected source and coverage together. A coverage gap alone
	// need not advance the workspace revision.
	if a.source.Stamp() != a.base || a.source.behind.Load() {
		return errMutationCopyStale
	}
	stamp, err := readMetadataStampWithCoverage(ctx, a.tx, a.workspace)
	if err != nil {
		return err
	}
	if stamp != a.base {
		return errMutationCopyStale
	}
	return nil
}

var errIssueDeleteUncertain = errors.New("issue deletion outcome unknown, check the issue list before retrying")

// commitChecked calls install only after SQL success. A connection error
// during Commit must not reach automatic retries or the HTTP busy mapper.
func (b issueDeleteSession) commitFailure(ctx context.Context, committed bool, cause error) error {
	r := b.store.metadataResidency
	r.mu.Lock()
	if current := r.logical[b.workspace]; current != nil && current.Stamp().workspaceID == b.workspaceID {
		// A record write from this copy can replace it and its flag.
		current.behind.Store(true)
		r.markUnpublishedLocked(b.workspace, unpublishedWrite{unknown: !committed})
	}
	r.mu.Unlock()
	if !committed {
		slog.ErrorContext(ctx, "issue deletion commit outcome unknown", "workspace", b.workspace, "cause", DatabaseErrorCode(cause))
		return errors.Join(ErrCommitOutcomeUnknown, errIssueDeleteUncertain)
	}
	// The durable event and trash entry exist. Keep the success response and
	// publish once. The next reader must recover the missing installation.
	slog.ErrorContext(ctx, "issue deleted but metadata installation failed", "workspace", b.workspace, "error", cause)
	return nil
}

// A sign-out can complete during the callback. The subsequent identity
// checks and the standalone child probe must never wait with issue locks held.
func deleteLockError(err error) error {
	if code := DatabaseErrorCode(err); code == "mysql_3572" || code == "postgres_55P03" {
		return ErrConcurrentWrite
	}
	return err
}

func (b issueDeleteSession) lockDelete(ctx context.Context, a *smallRecordAttempt, actor domain.User, mode authzEpochLock, expires time.Time) error {
	lock := a.shareLock
	if lock != "" {
		lock += " NOWAIT"
	}
	if err := a.checkSummaryAccount(ctx, actor, lock); err != nil {
		if errors.Is(err, ErrResourceAccessChanged) {
			return errors.Join(ErrDatabaseWriteBusy, err)
		}
		return deleteLockError(err)
	}
	until, err := readLockedSessionExpiry(ctx, a.tx, b.session.token, b.actor, lock)
	if errors.Is(err, ErrAuthExpired) || !time.Now().Before(expires) {
		return ErrAuthForbidden
	}
	if err != nil {
		return deleteLockError(err)
	}
	if until.Before(expires) {
		expires = until
	}
	a.tx.familyDeadline = expires
	if err := a.store.lockBodyPolicy(ctx, a.tx, a.workspace, b.epoch, authzEpochLockClause(a.tx.dialect, mode)); err != nil {
		return err
	}
	current, err := readAuthzEpoch(ctx, a.tx, b.workspaceID)
	if err != nil {
		return beforeCommitReadError(ctx, err)
	}
	if current != b.epoch {
		return ErrResourceAccessChanged
	}
	return nil
}

func (b issueDeleteSession) releaseFailure(ctx context.Context, err error) {
	slog.WarnContext(ctx, "issue deletion committed before coordinator release failure", "workspace", b.workspace, "error", err)
}
