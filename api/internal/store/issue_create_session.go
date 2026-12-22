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
}

func simpleIssueCreate(input domain.IssueCreateInput) bool {
	return input.TeamID != "" && reflect.DeepEqual(input, domain.IssueCreateInput{
		TeamID: input.TeamID, Title: input.Title, Description: input.Description,
	})
}

// WithIssueCreateSession binds an ordinary session create to the original
// workspace and policy generation before the handler checks its destination.
func (s *SQLiteStore) WithIssueCreateSession(ctx context.Context, workspace, workspaceID, token string, input domain.IssueCreateInput, allowed func(domain.Bootstrap, string, SessionAuthentication, bool, bool) bool) (context.Context, error) {
	if !s.BoundedMetadataEnabled() || !s.RecordJournalReady() || IssueCreationKey(ctx) != "" {
		return ctx, nil
	}
	target, project := projectIssueCreate(input)
	if !project && !simpleIssueCreate(input) {
		return ctx, nil
	}
	actor, ok := actorFromContext(ctx)
	if !ok || actor.ID == "" || actor.App || actor.Via != nil || actor.OAuthClientID != "" || token == "" || allowed == nil || workspace == "" || workspaceID == "" {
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
	if hook, _ := ctx.Value(lifecycleFenceHookKey{}).(func()); hook != nil {
		hook()
	}
	return context.WithValue(ctx, issueCreateSessionKey{}, issueCreateSession{
		store: s, workspace: workspace, workspaceID: workspaceID, actor: actor.ID, team: input.TeamID, epoch: epoch, target: target,
		session: projectResourceSession{token: token, methodAllowed: allowed},
	}), nil
}

type issueCreatePrincipal struct {
	user    domain.User
	role    string
	members []domain.TeamMember
}

// Read the principal before reserving a number. SQLite reserves the writer
// with an upsert, which even a failed authorization read must not reach.
func (b issueCreateSession) principal(ctx context.Context, tx *sqlTx, owner *ResourceRead) (issueCreatePrincipal, error) {
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: b.store.db, workspace: b.workspace, reader: tx})
	user, role, members, err := b.store.readResourcePrincipal(ctx, b.workspaceID, b.actor, true, func(cost uint64) error {
		return owner.reserve(ctx, cost)
	})
	if err != nil {
		return issueCreatePrincipal{}, err
	}
	if !user.Active || user.Deleted || user.App || user.ID != b.actor {
		return issueCreatePrincipal{}, ErrAuthForbidden
	}
	return issueCreatePrincipal{user, role, members}, nil
}

func (b issueCreateSession) verify(ctx context.Context, a *smallRecordAttempt, data *domain.Bootstrap, principal issueCreatePrincipal) (time.Time, error) {
	if a.base.workspaceID != b.workspaceID {
		return time.Time{}, ErrAuthForbidden
	}
	if a.base != a.source.Stamp() || a.source.behind.Load() {
		return time.Time{}, errMutationCopyStale
	}
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
	role := principal.role
	if err := a.owner.reserve(ctx, uint64(len(data.Teams))*4096+64<<10); err != nil {
		return time.Time{}, err
	}
	policy := *data
	policy.TeamMembers, policy.Viewer, policy.ViewerRole = principal.members, principal.user, role
	teams := visibleTeamSet(&policy, b.actor, role)
	scope := viewerTeamScope(policy, teams, b.actor, role)
	if !scope.Content[b.team] {
		return time.Time{}, ErrAuthForbidden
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

// Hold both identity rows before any workspace, issue or sequence lock.
// The session cannot disappear under us, but time still advances during
// the callback and journal flush.
func (a *smallRecordAttempt) lockScopedSession(ctx context.Context, actor domain.User, token string) (time.Time, error) {
	if a.store.RecordJournalReady() {
		if err := lockDocumentJournalMode(ctx, a.tx); err != nil {
			return time.Time{}, err
		}
	}
	if err := a.checkSummaryAccount(ctx, actor, a.shareLock); err != nil {
		return time.Time{}, err
	}
	deadline, err := lockSessionLifetime(ctx, a.tx, a.workspace, token, actor.ID)
	if errors.Is(err, ErrAuthExpired) {
		return time.Time{}, ErrAuthForbidden
	}
	return deadline, err
}

func (b issueCreateSession) lockPrincipal(ctx context.Context, tx *sqlTx, actor domain.User) (time.Time, error) {
	a := newSmallRecordAttempt(b.store, tx, nil, b.workspace, copyStamp{}, nil)
	deadline, err := a.lockScopedSession(ctx, actor, b.session.token)
	if errors.Is(err, ErrResourceAccessChanged) {
		return time.Time{}, errors.Join(ErrDatabaseWriteBusy, err)
	}
	return deadline, err
}

func checkScopedSessionDeadline(expires time.Time) error {
	if !time.Now().Before(expires) {
		return ErrAuthForbidden
	}
	return nil
}

func (b issueCreateSession) lockEpoch(ctx context.Context, a *smallRecordAttempt) error {
	if err := a.store.lockBodyPolicy(ctx, a.tx, a.workspace, b.epoch, authzEpochLockClause(a.tx.dialect, authzEpochShared)); err != nil {
		return err
	}
	return b.checkEpoch(ctx, a.tx)
}

func (b issueCreateSession) checkEpoch(ctx context.Context, tx *sqlTx) error {
	epoch, err := readAuthzEpoch(ctx, tx, b.workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden
	}
	if err != nil {
		return err
	}
	if epoch != b.epoch {
		return ErrResourceAccessChanged
	}
	return nil
}

var errIssueCreateUncertain = errors.New("issue creation outcome unknown, check the issue list before retrying")

// commitChecked calls install only after SQL success. A connection error
// during Commit must not reach automatic retries or the HTTP busy mapper.
func (b issueCreateSession) commitFailure(ctx context.Context, committed bool, cause error) error {
	b.store.markUnpublished(b.workspace)
	r := b.store.metadataResidency
	r.mu.Lock()
	if current := r.logical[b.workspace]; current != nil && current.Stamp().workspaceID == b.workspaceID {
		current.behind.Store(true)
	}
	r.mu.Unlock()
	if !committed {
		slog.ErrorContext(ctx, "issue creation commit outcome unknown", "workspace", b.workspace, "cause", DatabaseErrorCode(cause))
		return errIssueCreateUncertain
	}
	// The durable event and issue exist. Keep the success response and
	// publish once. The next reader must recover the missing installation.
	slog.ErrorContext(ctx, "issue created but metadata installation failed", "workspace", b.workspace, "error", cause)
	return nil
}
