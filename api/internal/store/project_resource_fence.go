package store

import (
	"cmp"
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

type projectResourceCredentialKey struct{}
type projectResourceSessionKey struct{}
type projectResourceRunScopeKey struct{}

type projectResourceSession struct {
	token         string
	methodAllowed func(domain.Bootstrap, string, SessionAuthentication, bool, bool) bool
}

// WithProjectResourceSession carries the request's sign-in policy into each
// attempt. A retry can observe a stricter policy than the HTTP preflight.
func WithProjectResourceSession(ctx context.Context, token string, methodAllowed func(domain.Bootstrap, string, SessionAuthentication, bool, bool) bool) context.Context {
	return context.WithValue(ctx, projectResourceSessionKey{}, projectResourceSession{token, methodAllowed})
}

func (f *projectResourceFence) validateSession(ctx context.Context, a *smallRecordAttempt, session projectResourceSession, actor, role string) error {
	if session.token == "" || session.methodAllowed == nil {
		return ErrAuthForbidden
	}
	var auth SessionAuthentication
	var createdRaw string
	var err error
	joined := (f.summarySnapshot || f.sqliteCreate) && !strings.HasPrefix(actor, "app_")
	if joined {
		auth, createdRaw, err = f.summarySession(ctx, a, session.token, actor)
		if err != nil {
			return err
		}
	} else {
		valid, err := a.store.SessionValid(ctx, session.token, actor)
		if err != nil {
			return err
		}
		if !valid {
			return ErrAuthForbidden
		}
	}
	var policy domain.Bootstrap
	// Only a fully versioned source at this exact revision can supply
	// settings. The writer rechecks the settings counter and revision.
	var state *coldPublishState
	if f.sqliteCreate {
		state = a.source.fenceState.Load()
	}
	if f.sqliteCreate && f.createSettings.Valid && f.createSettings.Int64 > 0 &&
		state != nil && state.workspace == a.workspace && state.stamp == a.base && state.generation == f.generation &&
		state.fieldVersions["workspaceSettings"] == f.createSettings.Int64 && !a.source.behind.Load() {
		if err := portfolioReadFields(ctx, a.owner, a.source, &policy, "workspace", "workspaceSettings"); err != nil {
			return err
		}
		if policy.Workspace.ID != a.base.workspaceID {
			return ErrResourceAccessChanged
		}
	} else {
		var stamp copyStamp
		policy, stamp, _, err = a.store.readResidentWorkspacePolicy(ctx, a.tx, a.workspace, func(n uint64) error {
			return a.owner.reserve(ctx, n)
		}, true, "workspaceSettings")
		if err != nil {
			return err
		}
		if stamp.workspaceID != a.base.workspaceID {
			return ErrResourceAccessChanged
		}
	}
	normalizeStoredMetadata(&policy)
	if !joined {
		auth, err = a.store.SessionAuthentication(ctx, session.token)
		if err != nil {
			return err
		}
	}
	if policy.WorkspaceSettings.RequireTwoFactor && auth.MFAVerifiedAt == nil {
		return ErrAuthForbidden
	}
	policyCtx, release, err := a.store.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	enforced, matched, err := a.store.AuthenticationProviderPolicy(policyCtx, a.workspace, auth)
	release()
	if err != nil {
		return err
	}
	if !session.methodAllowed(policy, role, auth, enforced, matched) {
		return ErrAuthForbidden
	}
	var created time.Time
	if joined {
		created, err = time.Parse(time.RFC3339Nano, createdRaw)
	} else {
		created, err = a.store.SessionCreatedAt(ctx, session.token)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAuthForbidden
	}
	if err != nil {
		return err
	}
	days := policy.WorkspaceSettings.SessionDurationDays
	if days < 1 {
		days = 30
	}
	expires := created.Add(time.Duration(days) * 24 * time.Hour)
	if !time.Now().Before(expires) {
		return ErrAuthForbidden
	}
	f.expires = &expires
	return nil
}

type projectResourceCredential struct {
	key      domain.APIKey
	approved func(*domain.Bootstrap, string, []string) bool
}

// WithProjectResourceCredential binds the authenticated key to the resource
// writer. Key requests keep the exact-source path and must still match the
// live key, subject and effective scope on every attempt.
func WithProjectResourceCredential(ctx context.Context, key domain.APIKey, approved func(*domain.Bootstrap, string, []string) bool) context.Context {
	key.TeamIDs = slices.Clone(key.TeamIDs)
	key.Scopes = slices.Clone(key.Scopes)
	return context.WithValue(ctx, projectResourceCredentialKey{}, projectResourceCredential{key, approved})
}

type projectResourceRunScope struct {
	key       *domain.APIKey
	requester string
}

// WithProjectResourceRunScope marks a write of an agent run, whose limits are
// in no stored key. The writer reads the live access of the run's actor and of
// the person it acts for, and applies the run's team limit to both. It does so
// in addition to the check of a session or a stored key.
func WithProjectResourceRunScope(ctx context.Context, key domain.APIKey, requester string) context.Context {
	return context.WithValue(ctx, projectResourceRunScopeKey{}, projectResourceRunScope{resourceAccessCredential(&key), requester})
}

// An application or delegated actor needs a stored key, a session or a
// declared agent run. Its identity alone proves no credential.
func projectWriterCredentialed(ctx context.Context, actor domain.User) bool {
	if !actor.App && actor.Via == nil && actor.OAuthClientID == "" {
		return true
	}
	for _, key := range []any{projectResourceCredentialKey{}, projectResourceSessionKey{}, projectResourceRunScopeKey{}} {
		if ctx.Value(key) != nil {
			return true
		}
	}
	return false
}

type projectRegistrationFence struct {
	home, workspaceID, client string
	epoch                     sql.NullInt64
}

type projectResourceFence struct {
	summarySnapshot          bool
	sqliteCreate, singleTeam bool
	createSettings           sql.NullInt64
	summaryAccount           *summaryAccount
	member                   *summaryMemberWrite
	checkActorTeams          bool
	checkSummaryProfile      bool
	registration             *projectRegistrationFence
	revision                 int64
	expires                  *time.Time
	generation               string
	root, version            int64
	epoch                    sql.NullInt64
	project                  domain.Project
	order                    int
	blob                     bool
}

// READ COMMITTED can move between statements. Bind the bounded SQL header,
// the shape of the root and the counters protecting them in one statement.
func (a *smallRecordAttempt) beginProjectResourceFence(ctx context.Context, id string) (*projectResourceFence, error) {
	return a.readProjectResourceFence(ctx, id, false)
}

// Only summary preparation supplies a base read from this same transaction.
// In particular a document merge can supply a stamp from an earlier snapshot.
func (a *smallRecordAttempt) readProjectResourceFence(ctx context.Context, id string, summary bool) (*projectResourceFence, error) {
	if a.source.Stamp().workspaceID != a.base.workspaceID {
		return nil, ErrResourceAccessChanged
	}
	s := a.store
	key, versionKey := s.metadataRecordKeyEquals("record_key", "?"), s.metadataRecordKeyEquals("v.record_key", "?")
	storage := "0"
	revision := "(SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind=?)"
	args := []any{a.workspace, cacheKindMetadata}
	reuse := summary && a.tx.repeatableRead
	if reuse {
		revision = "0"
		args = nil
	}
	args = append(args, metadataWorkBytes()/16, a.base.workspaceID, a.workspace, id)
	if s.dialect == "sqlite" {
		key, versionKey = "record_key IN (?,?)", "v.record_key IN (?,?)"
		storage = "CASE WHEN typeof(record_key)='blob' THEN 1 ELSE 0 END"
		args = append(args, []byte(id), id, []byte(id))
	} else {
		args = append(args, id)
	}
	query := "SELECT m.generation,b.version,e.epoch," + revision + "," + s.jsonText("w.data", metadataCollectionsKey+".projects") +
		",CASE WHEN " + journalNoInlineArraySQL(s.dialect, "w.data", "projects") + ` THEN 1 ELSE 0 END,
		v.version,v.deleted,p.collection_order,p.blob_key,CASE WHEN ` + metadataByteLength(s.dialect, "p.header") + `<=? THEN p.header END
		FROM workspace_states w JOIN record_versions b ON b.workspace_key=w.workspace_key
		  AND b.field='@core' AND b.record_key='root' AND b.deleted=0
		LEFT JOIN workspace_authz_epochs e ON e.workspace_id=?
		LEFT JOIN (SELECT workspace_key,collection_order,` + storage + ` AS blob_key,` + projectRecordWithoutProgressSQL(s.dialect) + ` AS header
		  FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND ` + key + `) p ON p.workspace_key=w.workspace_key
		LEFT JOIN record_versions v ON v.workspace_key=w.workspace_key AND v.field='projects' AND ` + versionKey + `
		CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND w.workspace_id=? AND m.id=1 AND m.enabled=1 AND m.capturing=1`
	rows, err := a.tx.QueryContext(ctx, query, append(args, a.workspace, a.base.workspaceID)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var f projectResourceFence
	var shape sql.NullString
	var split int
	var version, deleted, order, blob sql.NullInt64
	var raw []byte
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrRecordJournalCoverage
	}
	if err := rows.Scan(&f.generation, &f.root, &f.epoch, &f.revision, &shape, &split, &version, &deleted, &order, &blob, &raw); err != nil {
		return nil, err
	}
	if reuse {
		f.revision = a.base.revision
	}
	// Duplicate SQLite TEXT/BLOB identities are ambiguous.
	if rows.Next() || f.generation == "" || f.root <= 0 {
		return nil, ErrRecordJournalCoverage
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if state := a.source.fenceState.Load(); state != nil && state.generation != f.generation {
		return nil, ErrRecordJournalCoverage
	}
	if shape.String != "array" || split != 1 {
		return nil, ErrMetadataFieldInline
	}
	if !order.Valid {
		if version.Valid && (version.Int64 <= 0 || deleted.Int64 != 1) {
			return nil, ErrRecordJournalCoverage
		}
		return nil, nil
	}
	if version.Int64 <= 0 || deleted.Int64 != 0 {
		return nil, ErrRecordJournalCoverage
	}
	if raw == nil {
		return nil, ErrMetadataWorkBudget
	}
	work, err := metadataAggregatePayloadJSONWork(ctx, raw)
	if err != nil {
		return nil, err
	}
	if err := a.owner.reserve(ctx, work); err != nil {
		return nil, err
	}
	if err := unmarshalMetadataRecord(raw, &f.project); err != nil {
		return nil, err
	}
	if f.project.ID != id {
		return nil, ErrRecordJournalCoverage
	}
	// Preserve the installed representation of legacy links when the
	// physical header predates the pinned-team list.
	for i := range f.project.Resources {
		if f.project.Resources[i].PinnedTeamIDs == nil {
			f.project.Resources[i].PinnedTeamIDs = []string{}
		}
	}
	f.version, f.order, f.blob = version.Int64, int(order.Int64), blob.Int64 != 0
	return &f, nil
}

func (f *projectResourceFence) authorize(ctx context.Context, a *smallRecordAttempt, data *domain.Bootstrap) error {
	actor, found := actorFromContext(ctx)
	credential, keyed := ctx.Value(projectResourceCredentialKey{}).(projectResourceCredential)
	admitted, session := ctx.Value(projectResourceSessionKey{}).(projectResourceSession)
	if !found {
		if keyed || session {
			return ErrAuthForbidden
		}
		return nil
	}
	// All credential, team and ancestor lookups use this attempt's reader.
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
	var access resourceAccessPolicy
	if f.sqliteCreate {
		return f.authorizeSQLiteCreate(ctx, a, data, actor, admitted)
	}
	if keyed {
		key := credential.key
		if key.ID == "" || key.SecretHash == "" || credential.approved == nil {
			return ErrAuthForbidden
		}
		keyCtx, release, err := a.store.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		if err != nil {
			return err
		}
		live, err := a.store.apiKeyAuthenticationByID(keyCtx, a.workspace, key.ID, credential.approved, func(home, client string) error {
			stamp, err := readMetadataStamp(keyCtx, a.tx, home)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrConcurrentWrite
			}
			if err != nil {
				return err
			}
			foreign := smallRecordAttempt{tx: a.tx, base: stamp}
			epoch, err := foreign.authorizationEpoch(keyCtx, "")
			if err != nil {
				return err
			}
			f.registration = &projectRegistrationFence{home: home, workspaceID: stamp.workspaceID, client: client, epoch: epoch}
			return nil
		})
		release()
		if err != nil {
			return err
		}
		if live.User.ID != actor.ID || live.Workspace.ID != a.base.workspaceID || subtle.ConstantTimeCompare([]byte(live.Key.SecretHash), []byte(key.SecretHash)) != 1 ||
			!reflect.DeepEqual(resourceAccessCredential(&live.Key), resourceAccessCredential(&key)) {
			return ErrAuthForbidden
		}
		data.Viewer, data.ViewerRole = live.User, live.Role
		// The stored credential does not know which application sent the request.
		data.Viewer.Via = mutationInputActor(actor).Via
		f.expires = live.Key.ExpiresAt
		access.key = resourceAccessCredential(&live.Key)
	} else {
		if err := a.readActorRole(ctx, data, actor, ""); err != nil {
			return PreWriteDatabaseError(err)
		}
		if session {
			if err := f.validateSession(ctx, a, admitted, actor.ID, data.ViewerRole); err != nil {
				return err
			}
		} else {
			if err := a.requireActiveAccount(ctx, actor.ID); err != nil {
				return err
			}
		}
	}
	// A run can have a stored key as well, that of the request which started
	// it. Then both must allow the team.
	if run, ok := ctx.Value(projectResourceRunScopeKey{}).(projectResourceRunScope); ok {
		access.key = narrowCredentialTeams(access.key, run.key)
		if err := f.authorizeRunRequester(ctx, a, actor, run.requester, access); err != nil {
			return err
		}
	} else if !keyed && !session && ctx.Value(serverViewerKey{}) == actor.ID {
		// Without sign-in no edit is limited to the viewer's teams. The
		// callback still refuses a team that does not exist.
		return nil
	}
	return f.authorizeTeams(ctx, a, *data, access)
}

// authorizeRunRequester checks the live access of the person a run acts for.
// An application runs only for a person: a comment, a delegation and a queued
// session all name one, and a scheduled automation acts as its owner instead
// of the application. An application whose person is unknown is refused.
func (f *projectResourceFence) authorizeRunRequester(ctx context.Context, a *smallRecordAttempt, actor domain.User, requester string, access resourceAccessPolicy) error {
	application := actor.App || strings.HasPrefix(actor.ID, "app_")
	if requester == "" || requester == actor.ID {
		if application {
			return ErrAuthForbidden
		}
		return nil
	}
	if strings.HasPrefix(requester, "app_") {
		return ErrAuthForbidden
	}
	person := domain.Bootstrap{}
	if err := a.readActorRole(ctx, &person, domain.User{ID: requester}, ""); err != nil {
		return PreWriteDatabaseError(err)
	}
	if err := a.requireActiveAccount(ctx, requester); err != nil {
		return err
	}
	return f.authorizeTeams(ctx, a, person, access)
}

// narrowCredentialTeams limits a credential to the teams a second one allows
// too. It never widens either.
func narrowCredentialTeams(key, limit *domain.APIKey) *domain.APIKey {
	if key == nil || limit == nil {
		return cmp.Or(key, limit)
	}
	outer, inner := resourceAccessPolicy{key: key}, resourceAccessPolicy{key: limit}
	if !inner.selected() {
		return key
	}
	narrowed := resourceAccessCredential(key)
	teams := slices.Clone(limit.TeamIDs)
	if outer.selected() {
		teams = slices.DeleteFunc(teams, func(id string) bool { return !slices.Contains(key.TeamIDs, id) })
	}
	narrowed.TeamRestriction, narrowed.TeamIDs = "selected", teams
	return narrowed
}

func (a *smallRecordAttempt) requireActiveAccount(ctx context.Context, id string) error {
	var active int
	err := a.tx.QueryRowContext(ctx, "SELECT active FROM auth_users WHERE id=? AND deleted_at IS NULL", id).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) || err == nil && active != 1 {
		return ErrAuthForbidden
	}
	return err
}

// authorizeTeams checks the project's teams for one principal, whose identity
// and role the caller has read in this attempt.
func (f *projectResourceFence) authorizeTeams(ctx context.Context, a *smallRecordAttempt, principal domain.Bootstrap, access resourceAccessPolicy) error {
	if len(f.project.TeamIDs) == 0 {
		// Existing resources follow projectAllowed. Creation has no stored
		// project yet, and a run also carries its own team limit.
		_, run := ctx.Value(projectResourceRunScopeKey{}).(projectResourceRunScope)
		if access.selected() && (f.project.ID == "" || run) {
			return ErrAuthForbidden
		}
		return nil
	}
	inline, err := a.store.authorizationInlineFields(ctx, a.tx, a.workspace, []string{"teams", "teamSettings"})
	if err != nil {
		return err
	}
	principal.Workspace = domain.Workspace{ID: a.base.workspaceID, URLKey: a.workspace}
	policy := projectDetailTeamPolicy{owner: a.owner, principal: principal, inline: inline, point: true, snapshot: a.tx, rows: map[string]projectDetailTeamRow{}}
	teams, err := policy.load(ctx, f.project.TeamIDs...)
	if err != nil {
		return err
	}
	visible := visibleTeamSet(&teams, principal.Viewer.ID, principal.ViewerRole)
	access.teams = viewerTeamScope(teams, visible, principal.Viewer.ID, principal.ViewerRole)
	if !access.projectAllowed(f.project) {
		return ErrAuthForbidden
	}
	return nil
}

// Lock the project's epoch and any foreign registration in workspace ID
// order. Creation and directory insertion can advance the local epoch.
func (f *projectResourceFence) lockProjectEpochs(ctx context.Context, a *smallRecordAttempt, exclusive bool) error {
	homeFirst := f.registration != nil && f.registration.workspaceID < a.base.workspaceID
	if homeFirst {
		if err := f.lockRegistration(ctx, a); err != nil {
			return err
		}
	}
	if !f.epoch.Valid {
		if err := a.reserveAuthorizationEpoch(ctx, exclusive); err != nil {
			return err
		}
		f.epoch.Valid = true
	}
	lock := a.shareLock
	if exclusive {
		lock = a.lock
	}
	epoch, err := a.authorizationEpoch(ctx, lock)
	if err != nil {
		return err
	}
	if !epoch.Valid && f.project.ID != "" {
		return ErrRecordJournalCoverage
	}
	if epoch != f.epoch {
		return ErrConcurrentWrite
	}
	if !homeFirst {
		return f.lockRegistration(ctx, a)
	}
	return nil
}

// A registration can be owned by another workspace. Its policy changes
// independently of the project. Fail fast on lock contention so opposite
// cross-workspace operations cannot wait on each other's policy rows.
func (f *projectResourceFence) lockRegistration(ctx context.Context, a *smallRecordAttempt) error {
	r := f.registration
	if r == nil {
		return nil
	}
	foreign := smallRecordAttempt{tx: a.tx, base: copyStamp{workspaceID: r.workspaceID}}
	lock := a.shareLock
	if lock != "" {
		lock += " NOWAIT"
	}
	epoch, err := foreign.authorizationEpoch(ctx, lock)
	if code := DatabaseErrorCode(err); code == "mysql_3572" || code == "postgres_55P03" {
		return ErrConcurrentWrite
	}
	if err != nil {
		return err
	}
	if !epoch.Valid && !r.epoch.Valid {
		// INSERT has no NOWAIT. Release this attempt's locks, reserve zero
		// only for a live home, then recheck the registration on retry.
		if err := a.tx.Rollback(); err != nil {
			return err
		}
		short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		if _, err := a.tx.database.ExecContext(short, `INSERT INTO workspace_authz_epochs(workspace_id,epoch)
			SELECT workspace_id,0 FROM workspace_states WHERE workspace_id=? ON CONFLICT(workspace_id) DO NOTHING`, r.workspaceID); err != nil && short.Err() == nil {
			return err
		}
		return ErrConcurrentWrite
	}
	if epoch != r.epoch {
		return ErrConcurrentWrite
	}
	check, release, err := a.store.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	check = context.WithValue(check, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: r.home, reader: a.tx})
	home, ok, err := a.store.LookupOAuthApplicationHome(check, r.client)
	if err != nil {
		return err
	}
	if !ok {
		return ErrAuthForbidden
	}
	if home != r.home {
		return ErrConcurrentWrite
	}
	stamp, err := readMetadataStamp(check, a.tx, home)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConcurrentWrite
	}
	if err != nil {
		return err
	}
	if stamp.workspaceID != r.workspaceID {
		return ErrConcurrentWrite
	}
	return nil
}

type lockedProjectSession struct {
	hash, actor string
	expiry      time.Time
}

func (tx *sqlTx) projectSessionExpiry(token, actor string) (time.Time, bool) {
	held := tx.projectSession
	if held == nil || tx.commitStarted || tx.context().Err() != nil || token == "" || actor == "" || held.actor != actor || held.hash != tokenHash(token) {
		return time.Time{}, false
	}
	return held.expiry, true
}

// lockActor starts every lock sequence of the fence: the journal mode, then
// the account, its session and its memberships. Each of their writers moves
// the authorization epoch, so none of them may be locked after it.
func (f *projectResourceFence) lockActor(ctx context.Context, a *smallRecordAttempt, actor domain.Bootstrap) error {
	a.tx.projectSession = nil
	if a.tx.dialect == "sqlite" {
		if _, err := a.startSQLiteProjectWrite(ctx); err != nil {
			return err
		}
	}
	if err := a.lockJournalMode(ctx, f.generation); err != nil {
		return err
	}
	if f.checkSummaryProfile {
		if err := a.checkSummaryAccount(ctx, actor.Viewer, a.shareLock); err != nil {
			return err
		}
		if session, ok := ctx.Value(projectResourceSessionKey{}).(projectResourceSession); ok {
			expires, err := lockEditorSessionExpiry(ctx, a.tx, session.token, actor.Viewer.ID)
			if errors.Is(err, ErrAuthExpired) {
				// A logout during the callback refuses the edit, as it does
				// before the callback.
				return ErrAuthForbidden
			}
			if err != nil {
				return err
			}
			if (a.tx.dialect == "sqlite" || a.shareLock != "") && !actor.Viewer.App && !isApplicationUserID(actor.Viewer.ID) {
				a.tx.projectSession = &lockedProjectSession{tokenHash(session.token), actor.Viewer.ID, expires}
			}
		}
	}
	return a.lockProjectActor(ctx, actor, f.checkActorTeams, false)
}

// lockJournalMode shares the global mode row. Never lock it exclusively for
// one workspace's write.
func (a *smallRecordAttempt) lockJournalMode(ctx context.Context, expected string) error {
	return a.tx.measureWriteLock(ctx, func() error {
		var generation string
		err := a.tx.QueryRowContext(ctx, `SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1`+a.shareLock).Scan(&generation)
		if errors.Is(err, sql.ErrNoRows) || err == nil && generation != expected {
			return ErrResourceAccessChanged
		}
		return err
	})
}

// lockRootVersion locks the version of the workspace's root record.
func (a *smallRecordAttempt) lockRootVersion(ctx context.Context, lock string) (int64, error) {
	var root int64
	err := a.tx.QueryRowContext(ctx, `SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0`+lock, a.workspace).Scan(&root)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrRecordJournalCoverage
	}
	return root, err
}

func (f *projectResourceFence) lock(ctx context.Context, a *smallRecordAttempt, actor domain.Bootstrap) error {
	if err := f.lockRecords(ctx, a, actor); err != nil {
		return err
	}
	return f.lockPolicy(ctx, a, actor)
}

// lockRecords locks the actor, the canonical rows and then their versions.
// Journal capture takes a version while its writer holds the row, so waiting
// for a row here with the version held would close a cycle.
func (f *projectResourceFence) lockRecords(ctx context.Context, a *smallRecordAttempt, actor domain.Bootstrap) error {
	if err := f.lockActor(ctx, a, actor); err != nil {
		return err
	}
	return a.tx.measureWriteLock(ctx, func() error {
		key := RecordKey{Kind: "projects", ID: f.project.ID}
		var actual string
		err := a.tx.QueryRowContext(ctx, "SELECT "+a.store.jsonText("data", "id")+" FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?"+a.lock, a.workspace, f.physicalKey()).Scan(&actual)
		// A missing row is judged by its version: its deletion may have won.
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return err
		}
		root, err := a.lockRootVersion(ctx, a.shareLock)
		if err != nil {
			return err
		}
		if root != f.root {
			return ErrConcurrentWrite
		}
		locked, err := a.tx.reserveAndLockVersions(a.workspace, []RecordKey{key}, nil, true)
		if err != nil {
			return err
		}
		row, ok := locked[key]
		if !ok || row.version <= 0 {
			return ErrRecordJournalCoverage
		}
		if row.deleted || row.version != f.version {
			return &errRecordVersionConflict{keys: []metadataRecordKey{{key.Kind, key.ID}}}
		}
		if missing || actual != key.ID {
			return ErrRecordJournalCoverage
		}
		if f.member != nil && f.member.insert {
			return a.reserveDirectoryMember(ctx, actor.Viewer)
		}
		return nil
	})
}

// lockPolicy locks the authorization epochs last and checks what they cover.
func (f *projectResourceFence) lockPolicy(ctx context.Context, a *smallRecordAttempt, actor domain.Bootstrap) error {
	return a.tx.measureWriteLock(ctx, func() error {
		inserting := f.member != nil && f.member.insert
		if authority := writeAuthorityFrom(ctx); f.summarySnapshot && authority != nil {
			mode := authzEpochShared
			if inserting {
				mode = authzEpochExclusive
			}
			if err := a.store.lockWriteAuthority(ctx, a.tx, authority, mode); err != nil {
				return err
			}
		} else if err := f.lockProjectEpochs(ctx, a, inserting); err != nil {
			return err
		}
		// Time-based expiry need not advance the epoch while the callback
		// runs or while this attempt waits for the project lock.
		if f.expires != nil && !f.expires.After(time.Now()) {
			return ErrAuthForbidden
		}
		if admitted, session := ctx.Value(projectResourceSessionKey{}).(projectResourceSession); session {
			if expires, ok := a.tx.projectSessionExpiry(admitted.token, actor.Viewer.ID); ok {
				if !expires.After(time.Now()) {
					return ErrAuthForbidden
				}
				return checkRecordJournalCoverage(ctx, a.tx, a.workspace)
			}
			snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
			valid, err := a.store.SessionValid(snapshot, admitted.token, actor.Viewer.ID)
			if err != nil {
				return err
			}
			if !valid {
				return ErrAuthForbidden
			}
		}
		return checkRecordJournalCoverage(ctx, a.tx, a.workspace)
	})
}

func (f *projectResourceFence) physicalKey() any {
	if f.blob {
		return []byte(f.project.ID)
	}
	return f.project.ID
}
