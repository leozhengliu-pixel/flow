package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"reflect"
	"time"

	"flow/api/internal/domain"
)

// The preflight grant can outlive the installed projection that supplied it.
// Retain its identity across retries and recompute the team grant in SQL.
type issueCreateSessionKey struct{}
type issueCreateSession struct {
	store                                      *SQLiteStore
	workspace, workspaceID, actor, team, epoch string
	session                                    projectResourceSession
	target                                     issueCreateProjectTarget
	credential                                 projectResourceCredential
	serialized                                 bool
}

func simpleIssueCreate(input domain.IssueCreateInput) bool {
	return input.TeamID != "" && reflect.DeepEqual(input, domain.IssueCreateInput{
		TeamID: input.TeamID, Title: input.Title, Description: input.Description, StateID: input.StateID,
	})
}

// WithIssueCreateSession binds a session or personal key create to the original
// workspace and policy generation before the handler checks its destination.
func (s *SQLiteStore) WithIssueCreateSession(ctx context.Context, workspace, workspaceID, token string, input domain.IssueCreateInput, allowed func(domain.Bootstrap, string, SessionAuthentication, bool, bool) bool) (context.Context, error) {
	if !s.BoundedMetadataEnabled() || !s.RecordJournalReady() || IssueCreationKey(ctx) != "" {
		return ctx, nil
	}
	target, project := projectIssueCreate(input)
	if !project && !simpleIssueCreate(input) {
		return ctx, nil
	}
	credential, keyed := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential)
	validSession := !keyed && token != ""
	validKey := keyed && !project && credential.key.ID != "" && credential.approved != nil && token == ""
	actor, ok := actorFromContext(ctx)
	if !ok || actor.ID == "" || actor.App || actor.Via != nil || actor.OAuthClientID != "" || !validSession && !validKey || allowed == nil || workspace == "" || workspaceID == "" {
		return ctx, ErrAuthForbidden
	}
	stamp, epoch, err := s.accessStampAndEpoch(ctx, workspace)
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
	return context.WithValue(ctx, issueCreateSessionKey{}, issueCreateSession{
		store: s, workspace: workspace, workspaceID: workspaceID, actor: actor.ID, team: input.TeamID, epoch: epoch, target: target, credential: credential,
		session: projectResourceSession{token: token, methodAllowed: allowed},
	}), nil
}

func (b issueCreateSession) verify(ctx context.Context, a *smallRecordAttempt, data *domain.Bootstrap) (time.Time, error) {
	if a.base.workspaceID != b.workspaceID {
		return time.Time{}, ErrAuthForbidden
	}
	if !b.serialized && (a.base != a.source.Stamp() || a.source.behind.Load()) {
		return time.Time{}, errMutationCopyStale
	}
	// All session, workspace and team reads use this transaction. SQL
	// memberships can change independently of installed metadata.
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
	live, role, members, err := a.store.readResourcePrincipal(ctx, b.workspaceID, b.actor, true, func(cost uint64) error {
		return a.owner.reserve(ctx, cost)
	})
	if err != nil {
		return time.Time{}, err
	}
	if !live.Active || live.Deleted || live.App || live.ID != b.actor {
		return time.Time{}, ErrAuthForbidden
	}
	policy := *data
	if b.serialized {
		policy, err = a.owner.readAuthorizationTeamDirectory(ctx, a.tx, b.workspace)
		if err != nil {
			return time.Time{}, err
		}
	}
	if err := a.owner.reserve(ctx, uint64(len(policy.Teams))*4096+64<<10); err != nil {
		return time.Time{}, err
	}
	policy.TeamMembers, policy.Viewer, policy.ViewerRole = members, live, role
	teams := visibleTeamSet(&policy, b.actor, role)
	scope := viewerTeamScope(policy, teams, b.actor, role)
	if !scope.Content[b.team] {
		return time.Time{}, ErrAuthForbidden
	}
	if key := b.credential.key; key.ID != "" {
		current, err := a.store.AuthenticateAPIKeyRecord(ctx, b.workspace, key.SecretHash, b.credential.approved)
		if err != nil {
			return time.Time{}, err
		}
		access := resourceAccessPolicy{teams: scope, key: &current.Key}
		if current.User.ID != b.actor || current.Workspace.ID != b.workspaceID || !access.teamAllowed(b.team) ||
			current.Key.OAuthClientID != "" || current.Key.AuthorizationID != "" || current.Key.GrantType != "" ||
			!reflect.DeepEqual(resourceAccessCredential(&current.Key), resourceAccessCredential(&key)) {
			return time.Time{}, ErrAuthForbidden
		}
		data.ViewerRole = role
		if current.Key.ExpiresAt != nil {
			return *current.Key.ExpiresAt, nil
		}
		return time.Time{}, nil
	}
	var auth projectResourceFence
	if err := auth.validateSession(ctx, a, b.session, b.actor, role); err != nil {
		return time.Time{}, err
	}
	if auth.expires == nil {
		return time.Time{}, ErrAuthForbidden
	}
	if b.target.project != "" {
		if err := b.verifyProject(data, scope); err != nil {
			return time.Time{}, err
		}
	}
	data.ViewerRole = role
	return *auth.expires, nil
}

// Only the event and the transaction's own journal flush remain after this
// check. In particular, no policy-changing statement follows the shared lock.
func (b issueCreateSession) lock(ctx context.Context, a *smallRecordAttempt, actor domain.User, expires time.Time) error {
	if b.credential.key.ID != "" {
		a.tx.familyDeadline = expires
		authority := WriteAuthority{workspaceID: b.workspaceID, epoch: b.epoch, deadline: expires}
		err := a.store.lockWriteAuthority(ctx, a.tx, &authority, authzEpochShared)
		if errors.Is(err, ErrResourceAccessChanged) {
			return issuePointPolicyChanged(false)
		}
		return err
	}
	// Both ordinary and project creates can already hold metadata locks.
	lock := issueCreateIdentityLock(a.tx)
	if err := a.checkSummaryAccount(ctx, actor, lock); err != nil {
		if errors.Is(err, ErrResourceAccessChanged) {
			// Only the same active account's profile drifted. The caller
			// rolls back before returning. A new request reloads its actor.
			return errors.Join(ErrDatabaseWriteBusy, err)
		}
		return workflowLockError(a.tx, err)
	}
	// Session updates take the session row before advancing the epoch.
	if err := b.checkLifetime(ctx, a.tx, expires, lock); err != nil {
		return err
	}
	if err := a.store.lockBodyPolicy(ctx, a.tx, a.workspace, b.epoch, authzEpochLockClause(a.tx.dialect, authzEpochShared)); err != nil {
		return err
	}
	epoch, err := readAuthzEpoch(ctx, a.tx, b.workspaceID)
	if err != nil {
		return beforeCommitReadError(ctx, err)
	}
	if epoch != b.epoch {
		return issuePointPolicyChanged(true)
	}
	return nil
}

func issueCreateIdentityLock(tx *sqlTx) string {
	if tx.dialect == "sqlite" {
		return ""
	}
	return " FOR SHARE NOWAIT"
}

// A session can expire without an epoch change while the journal is
// flushed. Recheck both the policy deadline and the locked session row.
func (b issueCreateSession) checkLifetime(ctx context.Context, tx *sqlTx, expires time.Time, lock string) error {
	if b.credential.key.ID != "" {
		return (&WriteAuthority{deadline: expires}).CheckDeadline()
	}
	_, err := readLockedSessionExpiry(ctx, tx, b.session.token, b.actor, lock)
	if errors.Is(err, ErrAuthExpired) || err == nil && !time.Now().Before(expires) {
		return ErrAuthForbidden
	}
	return workflowLockError(tx, err)
}

var errIssueCreateUncertain = errors.New("issue creation outcome unknown, check the issue list before retrying")

// commitChecked calls install only after SQL success. A connection error
// during Commit must not reach automatic retries or the HTTP busy mapper.
func (b issueCreateSession) commitFailure(ctx context.Context, committed bool, cause error) error {
	r := b.store.metadataResidency
	r.mu.Lock()
	if current := r.logical[b.workspace]; current != nil && current.Stamp().workspaceID == b.workspaceID {
		// A record write from this copy can replace it and its flag.
		current.behind.Store(true)
		r.markUnpublishedLocked(b.workspace, unpublishedWrite{open: !committed})
	}
	r.mu.Unlock()
	if !committed {
		slog.ErrorContext(ctx, "issue creation commit outcome unknown", "workspace", b.workspace, "cause", DatabaseErrorCode(cause))
		return errors.Join(ErrCommitOutcomeUnknown, errIssueCreateUncertain)
	}
	// The durable event and issue exist. Keep the success response and
	// publish once. The next reader must recover the missing installation.
	slog.ErrorContext(ctx, "issue created but metadata installation failed", "workspace", b.workspace, "error", cause)
	return nil
}
