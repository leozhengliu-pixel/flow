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

// A write that waited in the process queue was authorized before it waited.
// queuedWriteAccess remembers the policy counter (workspace_authz_epochs) that
// decision was made at. The writer locks the counter for share as its last row
// lock and compares:
//
//   - unmoved: the decision still holds, commit;
//   - moved: decide again under the lock, from rows committed before it was
//     granted. The transaction must read committed rows for that
//     (queuedWriteTxOptions);
//   - moved and the write notifies others: ErrConcurrentWrite runs the
//     attempt again, since their access may have changed as well.
//
// ErrAuthForbidden always means that access is gone, never that the counter
// moved for another reason. No read here takes a second connection, and none
// waits for the process queue, a coordinator or a refresh.
type queuedWriteAccess struct {
	mode  authzEpochLock // Shared unless the write can advance the counter itself.
	fence projectResourceFence
	epoch string // As readAuthzEpoch returns it.
	seen  string // The counter this attempt started from.
	// decide reads the access of this write through ctx and a.tx alone.
	decide func(context.Context, *smallRecordAttempt) error
}

type processQueueKey struct{}

// WithProcessQueue makes a scoped record write wait its turn behind the other
// writes of this process. Only a server without a coordinator asks for it:
// between servers the queue would not order anything.
func WithProcessQueue(ctx context.Context) context.Context {
	return context.WithValue(ctx, processQueueKey{}, true)
}

func processQueue(ctx context.Context) bool {
	queued, _ := ctx.Value(processQueueKey{}).(bool)
	return queued
}

// queuedWriteTxOptions makes a queued writer read committed rows. On MySQL a
// repeatable snapshot would keep showing the access from before the wait. A
// SQLite transaction keeps its first snapshot, but cannot write once another
// connection has changed the database after it.
func (s *SQLiteStore) queuedWriteTxOptions() *sql.TxOptions {
	if s.dialect == "sqlite" {
		return nil
	}
	return recordWriteTxOptions
}

// authenticate reads the actor and the session or key of the request.
func (q *queuedWriteAccess) authenticate(ctx context.Context, a *smallRecordAttempt) (domain.Bootstrap, resourceAccessPolicy, error) {
	var principal domain.Bootstrap
	q.fence = projectResourceFence{}
	access, err := q.fence.authenticate(ctx, a, &principal)
	return principal, access, err
}

// observe reads the counter as the first statement of an attempt. All the
// attempt reads later is at least that new, so confirm notices whatever
// changes in between, also under the people it chose to notify.
func (q *queuedWriteAccess) observe(ctx context.Context, tx *sqlTx, workspaceID string) error {
	epoch, err := readAuthzEpoch(ctx, tx, workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden // The workspace is gone.
	}
	q.seen = epoch
	return err
}

// recheck decides again when the counter moved between the last decision and
// this attempt. It holds nothing: confirm compares once more.
func (q *queuedWriteAccess) recheck(ctx context.Context, a *smallRecordAttempt) error {
	if q.seen == q.epoch {
		return nil
	}
	if err := q.decide(a.readContext(ctx), a); err != nil {
		return err
	}
	q.epoch = q.seen
	return nil
}

// confirm holds the policy until the transaction ends. Call it after every
// other row lock and before the event. others tells that the write notifies
// somebody besides its actor.
func (q *queuedWriteAccess) confirm(ctx context.Context, a *smallRecordAttempt, others bool) error {
	return a.tx.measureWriteLock(ctx, func() error {
		var epoch string
		var err error
		if a.tx.dialect == "sqlite" {
			// The transaction has written, so nothing else can.
			epoch, err = readAuthzEpoch(ctx, a.tx, a.base.workspaceID)
		} else {
			epoch, err = lockAuthzEpochRow(ctx, a.tx, a.base.workspaceID, q.mode)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAuthForbidden // The workspace is gone.
		}
		if err != nil {
			return err
		}
		if epoch != q.epoch {
			if others {
				return ErrConcurrentWrite
			}
			if err := q.decide(a.readContext(ctx), a); err != nil {
				return err
			}
			q.epoch = epoch
		}
		return q.checkLifetime(ctx, a)
	})
}

// checkLifetime catches what ends without moving the counter: the expiry of
// the session or key, and a registration owned by another workspace.
func (q *queuedWriteAccess) checkLifetime(ctx context.Context, a *smallRecordAttempt) error {
	if err := q.fence.lockRegistration(ctx, a); err != nil {
		return err
	}
	expires := q.fence.expires
	if credential, keyed := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential); keyed && expires == nil {
		expires = credential.key.ExpiresAt
	}
	if expires != nil && !expires.After(time.Now()) {
		return ErrAuthForbidden
	}
	if admitted, session := ctx.Value(projectResourceSessionKey{}).(projectResourceSession); session {
		actor, _ := actorFromContext(ctx)
		valid, err := a.store.SessionValid(a.readContext(ctx), admitted.token, actor.ID)
		if err != nil {
			return err
		}
		if !valid {
			return ErrAuthForbidden
		}
	}
	return nil
}

type queuedCommentKey struct{}

// WithQueuedComment makes the creation of a comment wait its turn in the
// process queue. check decides the issue's comment access again. It runs
// inside the writer's transaction and may read only through its context.
func WithQueuedComment(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, queuedCommentKey{}, check)
}

// queuedCommentAccess starts from the decision of the request's
// authorization read. It returns nil for a comment which did not ask for the
// queue: that one keeps comparing the counter only.
func queuedCommentAccess(ctx context.Context, policy commentCreationPolicy) *queuedWriteAccess {
	check, _ := ctx.Value(queuedCommentKey{}).(func(context.Context) error)
	if check == nil || !queuedWriteCredential(ctx) {
		return nil
	}
	q := &queuedWriteAccess{epoch: policy.epoch}
	if credential, _ := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential); credential.key.OAuthClientID != "" {
		// The application may be registered in another workspace, whose
		// changes do not move this counter. Deciding finds that one.
		q.epoch = ""
	}
	q.decide = func(ctx context.Context, a *smallRecordAttempt) error {
		if _, _, err := q.authenticate(ctx, a); err != nil {
			return err
		}
		read, release, err := a.issueReadContext(ctx)
		if err != nil {
			return err
		}
		defer release()
		return check(read)
	}
	return q
}

// issueReadContext gives issue reads this attempt's transaction, with the
// team policy it sees, like the context of an IssueReadSnapshot.
func (a *smallRecordAttempt) issueReadContext(ctx context.Context) (context.Context, func(), error) {
	read := &IssueReadSnapshot{store: a.store, live: ctx, tx: a.tx, work: &ResourceRead{store: a.store}}
	release := func() {
		read.tx = nil // The writer ends its own transaction.
		read.Close()
	}
	if _, _, err := read.bind(ctx, a.workspace, func() {}); err != nil {
		release()
		return nil, nil, err
	}
	return read.ctx, release, nil
}

// queuedWriteCredential reports whether the request bound its session or
// stored key. Any other caller decided the access itself.
func queuedWriteCredential(ctx context.Context) bool {
	_, keyed := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential)
	_, session := ctx.Value(projectResourceSessionKey{}).(projectResourceSession)
	return keyed || session
}

// queuedWriteFailure answers a write that used up its attempts. Nothing is
// stored and nobody edited the same record, so it is the server's to retry
// later, not a conflict.
func queuedWriteFailure(err error) error {
	if errors.Is(err, ErrConcurrentWrite) {
		return errors.Join(ErrDatabaseWriteBusy, err)
	}
	return err
}

// issueCreateAccess decides a queued issue creation: the teams of its new
// issues and the project named in the request.
type issueCreateAccess struct {
	queuedWriteAccess
	teams   []string
	project string
}

// decideIssueCreate decides before the writer joins the queue, so that a write
// whose policy did not move holds the queue for few more statements. A new
// issue has no sharing rows, so the creation itself never moves the counter.
func (s *SQLiteStore) decideIssueCreate(ctx context.Context, workspace string, input domain.IssueCreateInput) (*issueCreateAccess, error) {
	owner := &ResourceRead{store: s}
	defer owner.Close()
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stamp, err := readMetadataStamp(ctx, tx, workspace)
	if err != nil {
		return nil, err
	}
	a := newSmallRecordAttempt(s, tx, owner, workspace, stamp, nil)
	epoch, err := readAuthzEpoch(ctx, tx, stamp.workspaceID)
	if err != nil {
		return nil, err
	}
	create := &issueCreateAccess{teams: []string{input.TeamID}}
	if input.ProjectID != nil {
		create.project = *input.ProjectID
	}
	create.epoch, create.decide = epoch, create.check
	return create, create.check(a.readContext(ctx), a)
}

func (c *issueCreateAccess) check(ctx context.Context, a *smallRecordAttempt) error {
	principal, access, err := c.authenticate(ctx, a)
	if err != nil {
		return err
	}
	teams := c.teams
	project := domain.Project{ID: c.project}
	if c.project != "" {
		if project.TeamIDs, err = a.readProjectTeams(ctx, c.project); err != nil {
			return err
		}
		// One allowed team admits the project, and all of c.teams must be.
		if !slices.ContainsFunc(project.TeamIDs, func(id string) bool { return slices.Contains(c.teams, id) }) {
			teams = slices.Concat(teams, project.TeamIDs)
		}
	}
	if err := a.readTeamAccess(ctx, principal, &access, teams); err != nil {
		return err
	}
	if slices.ContainsFunc(c.teams, func(id string) bool { return !access.teamAllowed(id) }) || !access.projectAllowed(project) {
		return ErrAuthForbidden
	}
	return nil
}

// confirmIssues also decides teams the callback chose, for example those of a
// template's sub-issues.
//
// People to notify were chosen from the installed image. When that image lacks
// a commit it may still show somebody's old access, so refresh it first.
func (c *issueCreateAccess) confirmIssues(ctx context.Context, a *smallRecordAttempt, data domain.Bootstrap, previous map[string]domain.Issue) error {
	others := len(data.Notifications) > 0 || len(data.NotificationDeliveries) > 0
	added := false
	for _, issue := range data.Issues {
		if _, exists := previous[issue.ID]; exists {
			continue
		}
		others = others || issueReachesOthers(issue, data.Viewer.ID)
		if !slices.Contains(c.teams, issue.Team.ID) {
			c.teams, added = append(c.teams, issue.Team.ID), true
		}
	}
	if others && a.source.lacksCommit(a.base) {
		return errMutationCopyStale
	}
	if added {
		if err := c.check(a.readContext(ctx), a); err != nil {
			return err
		}
	}
	return c.confirm(ctx, a, others)
}

func issueReachesOthers(issue domain.Issue, actor string) bool {
	return issue.Assignee != nil && issue.Assignee.ID != actor || issue.Delegate != nil && issue.Delegate.ID != actor ||
		slices.ContainsFunc(issue.SubscriberIDs, func(id string) bool { return id != actor })
}

// readProjectTeams returns the project's current teams. A new issue cannot
// name a project that is gone.
func (a *smallRecordAttempt) readProjectTeams(ctx context.Context, id string) ([]string, error) {
	inline, err := a.store.authorizationInlineFields(ctx, a.tx, a.workspace, []string{"projects"})
	if err != nil {
		return nil, err
	}
	policy := projectDetailTeamPolicy{owner: a.owner, inline: inline, snapshot: a.tx,
		principal: domain.Bootstrap{Workspace: domain.Workspace{ID: a.base.workspaceID, URLKey: a.workspace}}}
	var project domain.Project
	err = policy.readHeaders(ctx, "projects", id, a.store.projectDetailHeader("id", "teamIds"), reflect.TypeFor[domain.Project](),
		[]string{"ID", "TeamIDs"}, func(value reflect.Value) error {
			project = value.Interface().(domain.Project)
			return nil
		})
	if err == nil && project.ID != id {
		err = ErrAuthForbidden
	}
	return project.TeamIDs, err
}
