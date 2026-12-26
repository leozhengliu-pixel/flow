package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// Creation consumes the ordered project collection: fractional positions
// make the next position order-dependent and the new row precedes the first.
// Validate journal deltas at commit, including new rows absent at preparation.
type projectCreateFence struct {
	auth        projectResourceFence
	fields      coldPublishState
	order       projectCreateOrder
	point       bool
	exactSQLite bool
	initialize  bool
	actor       domain.Bootstrap
}

// The fence authorizes the requested team before the callback runs. A callback
// that got no team and chose a default one needs the full inputs instead.
var errProjectCreateDefaultTeam = errors.New("project create chose a default team")

func simpleProjectCreate(ctx context.Context, input domain.ProjectMutationInput) bool {
	actor, ok := actorFromContext(ctx)
	return ok && actor.ID != "" && len(input.TeamIDs) <= 1 && input.LabelIDs == nil && input.LeadID == nil &&
		len(input.DependencyIDs)+len(input.DependencyRelations)+len(input.MemberIDs)+len(input.Initiatives)+len(input.Customers) == 0
}

func (a *smallRecordAttempt) changeProjectCreateTx(ctx context.Context, opts *sql.TxOptions) error {
	if err := a.tx.Rollback(); err != nil {
		return err
	}
	tx, err := a.store.db.BeginTx(ctx, opts)
	if err == nil {
		a.tx = tx
	}
	return err
}

// Use one repeatable snapshot even on databases whose write transactions
// are READ COMMITTED. Release it before the callback and all locking reads.
func (a *smallRecordAttempt) prepareProjectCreate(ctx context.Context, input domain.ProjectMutationInput, keyed bool) (*projectCreateFence, domain.Bootstrap, float64, error) {
	var data domain.Bootstrap
	standalone := a.tx.preparation
	stamp := a.base
	var err error
	if !standalone {
		if err := a.changeProjectCreateTx(ctx, a.store.writeSnapshotOptions()); err != nil {
			return nil, data, 0, err
		}
		stamp, err = readMetadataStampWithCoverage(ctx, a.tx, a.workspace)
		if err != nil {
			return nil, data, 0, err
		}
	}
	if stamp.workspaceID != a.base.workspaceID || stamp.workspaceID != a.source.Stamp().workspaceID {
		return nil, data, 0, ErrResourceAccessChanged
	}
	a.base = stamp
	exact := a.source.Stamp() == stamp && !a.source.behind.Load()
	if keyed && !exact {
		return nil, data, 0, errMutationCopyStale
	}
	f := &projectCreateFence{}
	f.auth.project.TeamIDs = slices.Clone(input.TeamIDs)
	// An exact source already has the ordered collection. On SQLite a
	// second check of its entire revision under the writer covers both
	// existing ranks and absent keys, including fractional positions.
	f.exactSQLite = standalone && exact && !keyed
	var checkpoint metadataCatalogCheckpoint
	if !f.exactSQLite {
		checkpoint, err = readMetadataCatalogCheckpoint(ctx, a.tx, a.workspace, "projects")
		if err != nil {
			return nil, data, 0, err
		}
	}
	s := a.store
	var shape sql.NullString
	var split int
	var singleTeam bool
	extra := ""
	var args []any
	dest := []any{&f.auth.generation, &f.auth.root, &f.auth.epoch}
	if f.exactSQLite {
		extra = `,COALESCE((SELECT phase FROM metadata_catalog_collections WHERE workspace_key=w.workspace_key AND field='projects'),0),
   (SELECT version FROM metadata_field_versions WHERE workspace_key=w.workspace_key AND field='workspaceSettings')`
		dest = append(dest, &checkpoint.phase, &f.auth.createSettings)
	}
	if f.exactSQLite && len(input.TeamIDs) == 1 {
		// The direct membership check below still needs a canonical,
		// unambiguous team header. Leave legacy shapes to the full resolver.
		extra += ",CASE WHEN " + s.jsonText("w.data", metadataCollectionsKey+".teams") + "='array' AND " + journalNoInlineArraySQL(s.dialect, "w.data", "teams") + `
            AND (SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' AND record_key IN (?,?))=1
            THEN 1 ELSE 0 END`
		args = []any{a.workspace, input.TeamIDs[0], []byte(input.TeamIDs[0])}
		dest = append(dest, &singleTeam)
	}
	dest = append(dest, &shape, &split)
	err = a.tx.QueryRowContext(ctx, "SELECT m.generation,v.version,e.epoch"+extra+","+s.jsonText("w.data", metadataCollectionsKey+".projects")+
		",CASE WHEN "+journalNoInlineArraySQL(s.dialect, "w.data", "projects")+` THEN 1 ELSE 0 END
        FROM workspace_states w JOIN record_versions v ON v.workspace_key=w.workspace_key
            AND v.field='@core' AND v.record_key='root' AND v.deleted=0
        LEFT JOIN workspace_authz_epochs e ON e.workspace_id=?
        CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND w.workspace_id=? AND m.id=1 AND m.enabled=1 AND m.capturing=1`, append(args, stamp.workspaceID, a.workspace, stamp.workspaceID)...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, data, 0, ErrRecordJournalCoverage
	}
	if err != nil {
		return nil, data, 0, err
	}
	if f.auth.generation == "" || f.auth.root <= 0 {
		return nil, data, 0, ErrRecordJournalCoverage
	}
	if state := a.source.fenceState.Load(); state != nil && state.generation != f.auth.generation {
		return nil, data, 0, ErrRecordJournalCoverage
	}
	_, session := ctx.Value(projectResourceSessionKey{}).(projectResourceSession)
	_, run := ctx.Value(projectResourceRunScopeKey{}).(projectResourceRunScope)
	actor, _ := actorFromContext(ctx)
	f.auth.sqliteCreate = f.exactSQLite && session && !run && !actor.App && actor.Via == nil && actor.OAuthClientID == "" && !isApplicationUserID(actor.ID)
	f.auth.singleTeam = singleTeam
	if err := f.auth.authorize(ctx, a, &f.actor); err != nil {
		return nil, data, 0, err
	}
	if !f.auth.sqliteCreate {
		if err := a.readMemberTeams(ctx, f.actor.Viewer.ID, func(id string) { f.actor.ViewerTeamIDs = append(f.actor.ViewerTeamIDs, id) }); err != nil {
			return nil, data, 0, err
		}
	}
	source := a.source
	f.initialize = shape.String != "array"
	f.point = !keyed && checkpoint.phase == 2 && shape.String == "array" && split == 1
	if !exact {
		if !f.point {
			return nil, data, 0, errMutationCopyStale
		}
		read := &ResourceRead{store: s}
		defer read.Close()
		parser := context.WithValue(ctx, authorizationSnapshotKey{}, authorizationSnapshotScope{})
		fields := []string{"workspace", "viewer", "teams", "projectStatuses"}
		key, _ := snapshotRecoveryKeyFor(parser, a.workspace, stamp, fields, true)
		if err := read.recoverDirectorySourceAlone(parser, a.tx, fields, key); err != nil {
			return nil, data, 0, err
		}
		source = read.source
	}
	var index *documentProjectIndex
	var position float64
	if exact {
		index, err = buildDocumentProjectIndex(ctx, source, nil, nil, false)
		if err != nil {
			return nil, data, 0, err
		}
		if index == nil || !index.recordIDs {
			return nil, data, 0, ErrMetadataFieldInline
		}
		position = index.nextPosition
	}
	if err := portfolioReadFields(ctx, a.owner, source, &data, "workspace", "viewer", "teams", "projectStatuses"); err != nil {
		return nil, data, 0, err
	}
	data.Viewer, data.ViewerRole, data.ViewerTeamIDs = f.actor.Viewer, f.actor.ViewerRole, slices.Clone(f.actor.ViewerTeamIDs)
	if len(data.ProjectStatuses) == 0 {
		// With no status directory the default can come from the first
		// project's embedded status, not just its rank. Keep that rare
		// fallback on the exact-source guard, including an empty collection.
		if !exact {
			return nil, data, 0, errMutationCopyStale
		}
		f.point = false
		if err := a.projectCreateFirstStatus(ctx, index, &data); err != nil {
			return nil, data, 0, err
		}
	}
	if f.point && !f.exactSQLite {
		if err := f.fields.readFieldVersions(ctx, a.tx, a.workspace); err != nil {
			return nil, data, 0, err
		}
		f.order.catalog = checkpoint.omissions == 0
		position, err = f.order.prepare(ctx, a, index)
		if err != nil {
			return nil, data, 0, err
		}
		// Pre-admit the maximum retained journal payload and its decoded
		// form. A race must never wait for work admission while holding locks.
		if err := a.owner.reserve(ctx, recordJournalMaxBytes*8); err != nil {
			return nil, data, 0, err
		}
	}
	if err := (&boundedDiscussionAttempt{owner: a.owner}).reserveCallback(ctx, data, input); err != nil {
		return nil, data, 0, err
	}
	if standalone {
		return f, data, position, a.tx.Rollback()
	}
	if err := a.changeProjectCreateTx(ctx, s.recordTxOptions()); err != nil {
		return nil, data, 0, err
	}
	return f, data, position, nil
}

func (a *smallRecordAttempt) projectCreateFirstStatus(ctx context.Context, index *documentProjectIndex, data *domain.Bootstrap) error {
	if len(index.rows) == 0 {
		return nil
	}
	value, err := a.owner.projectNode(ctx, index.rows[0].node, "Status")
	if err != nil {
		return err
	}
	data.ProjectStatuses = []domain.ProjectStatus{value.Interface().(domain.Project).Status}
	return nil
}

func (f *projectCreateFence) validate(p domain.Project, data domain.Bootstrap) error {
	if len(data.Projects) != 1 || len(data.ProjectRelations) != 0 || !utf8.ValidString(p.ID) || !validMetadataKey(RecordKey{Kind: "projects", ID: p.ID}) ||
		!slices.Equal(p.TeamIDs, f.auth.project.TeamIDs) || len(p.DependencyIDs)+len(p.MemberIDs)+len(p.LabelIDs)+len(p.Initiatives)+len(p.Customers) != 0 || p.Lead != nil {
		return ErrBoundedMetadataCoverage
	}
	return nil
}

func (f *projectCreateFence) lock(ctx context.Context, a *smallRecordAttempt, id string) error {
	if a.tx.dialect == "sqlite" {
		if _, err := a.startSQLiteProjectWrite(ctx); err != nil {
			return err
		}
	}
	if !f.exactSQLite {
		if err := a.lockJournalMode(ctx, f.auth.generation); err != nil {
			return err
		}
	}
	if a.tx.dialect != "mysql" {
		if err := a.lockProjectActor(ctx, f.actor, true, false); err != nil {
			return err
		}
	}
	return a.tx.measureWriteLock(ctx, func() error {
		if f.exactSQLite {
			return f.lockExactSQLite(ctx, a, id)
		} else {
			rootLock := a.shareLock
			if f.initialize && a.tx.dialect != "sqlite" {
				// Installing the first array shape also writes the root version.
				if err := lockRows(ctx, a.tx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?"+a.lock, a.workspace); err != nil {
					return err
				}
				rootLock = a.lock
			}
			root, err := a.lockRootVersion(ctx, rootLock)
			if err != nil {
				return err
			}
			if root != f.auth.root {
				return ErrConcurrentWrite
			}
			// The new key has no canonical row to lock before its version.
			key := RecordKey{Kind: "projects", ID: id}
			keys := []RecordKey{key}
			actual, err := a.tx.reserveAndLockVersions(a.workspace, keys, keys, true)
			if err != nil {
				return err
			}
			if row, exists := actual[key]; exists && !row.deleted {
				return ErrConcurrentWrite
			}
			where, args := recordFencePredicate(a.workspace, keys, a.tx.dialect == "sqlite")
			var present int
			err = a.tx.QueryRowContext(ctx, "SELECT 1 FROM workspace_metadata_records WHERE "+where, args...).Scan(&present)
			if err == nil {
				return ErrRecordJournalCoverage
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if f.point {
				if err := fenceFieldVersions(a.tx, a.workspace, []string{"teams", "teamSettings", "projectStatuses"}, f.fields.fieldVersions); err != nil {
					return err
				}
			}
			if err := f.auth.lockProjectEpochs(ctx, a, true); err != nil {
				return err
			}
		}
		if err := f.checkSession(ctx, a); err != nil {
			return err
		}
		return checkRecordJournalCoverage(ctx, a.tx, a.workspace)
	})
}

func (f *projectCreateFence) checkSession(ctx context.Context, a *smallRecordAttempt) error {
	if f.auth.expires != nil && !time.Now().Before(*f.auth.expires) {
		return ErrAuthForbidden
	}
	if admitted, ok := ctx.Value(projectResourceSessionKey{}).(projectResourceSession); ok {
		snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: a.store.db, workspace: a.workspace, reader: a.tx})
		valid, err := a.store.SessionValid(snapshot, admitted.token, f.actor.Viewer.ID)
		if err != nil {
			return err
		}
		if !valid {
			return ErrAuthForbidden
		}
	}
	return nil
}

// SQLite's journal write already excludes other commits. Check the full
// predecessor, both key representations and the live policy before insert.
// A changed revision starts a fresh attempt with a new order calculation.
func (f *projectCreateFence) lockExactSQLite(ctx context.Context, a *smallRecordAttempt, id string) error {
	if !f.auth.epoch.Valid {
		if err := a.reserveAuthorizationEpoch(ctx, true); err != nil {
			return err
		}
		f.auth.epoch.Valid = true
	}
	coverage, values := recordJournalCoverageSQL(a.tx, a.workspace)
	where, keys := recordFencePredicate(a.workspace, []RecordKey{{"projects", id}}, true)
	args := append([]any{a.workspace, cacheKindMetadata}, values...)
	args = append(args, keys...)
	args = append(args, keys...)
	var live copyStamp
	var gaps, occupied, present int
	var generation sql.NullString
	var root sql.NullInt64
	var epoch, settings sql.NullInt64
	err := a.tx.QueryRowContext(ctx, `SELECT `+metadataStampColumns+`,(`+coverage+`),m.generation,
 (SELECT version FROM record_versions WHERE workspace_key=w.workspace_key AND field='@core' AND record_key='root' AND deleted=0),
 (SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=w.workspace_id),
 (SELECT version FROM metadata_field_versions WHERE workspace_key=w.workspace_key AND field='workspaceSettings'),
 (SELECT CASE WHEN COUNT(*)>1 THEN 2 ELSE COUNT(CASE WHEN deleted=0 THEN 1 END) END FROM record_versions WHERE `+where+`),
 EXISTS(SELECT 1 FROM workspace_metadata_records WHERE `+where+`)
 FROM workspace_states w LEFT JOIN record_journal_mode m ON m.id=1 AND m.enabled=1 AND m.capturing=1
 WHERE w.workspace_key=?`, append(args, a.workspace)...).Scan(&live.workspaceID, &live.revision, &gaps, &generation, &root, &epoch, &settings, &occupied, &present)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRecordJournalCoverage
	}
	if err != nil {
		return err
	}
	if !generation.Valid || generation.String != f.auth.generation || live.workspaceID != a.base.workspaceID {
		return ErrResourceAccessChanged
	}
	if !root.Valid {
		return ErrRecordJournalCoverage
	}
	if root.Int64 != f.auth.root {
		return ErrConcurrentWrite
	}
	if occupied > 1 {
		return ErrRecordJournalCoverage
	}
	if occupied != 0 {
		return ErrConcurrentWrite
	}
	if present != 0 {
		return ErrRecordJournalCoverage
	}
	// Ending the session can also advance the epoch. Resolve the session
	// before retrying the snapshot or reporting a journal gap.
	if err := f.checkSession(ctx, a); err != nil {
		return err
	}
	if live != a.base || epoch != f.auth.epoch || settings != f.auth.createSettings {
		return ErrConcurrentWrite
	}
	if gaps != 0 {
		return ErrRecordJournalCoverage
	}
	return nil
}

// Direct members have content access to an active team even when it is
// private. Use the same visibility functions as the full ancestor walk.
// A missing or legacy key, or access through an ancestor, takes that walk.
func (f *projectResourceFence) authorizeSQLiteCreate(ctx context.Context, a *smallRecordAttempt, data *domain.Bootstrap, actor domain.User, session projectResourceSession) error {
	live, role, members, err := a.store.readResourcePrincipal(ctx, a.base.workspaceID, actor.ID, true, func(n uint64) error { return a.owner.reserve(ctx, n) })
	if err != nil {
		return err
	}
	if live.ID != actor.ID || !live.Active || live.Deleted {
		return ErrAuthForbidden
	}
	data.Viewer, data.ViewerRole = mutationInputActor(actor), role
	if err := f.validateSession(ctx, a, session, actor.ID, role); err != nil {
		return err
	}
	f.summaryAccount = nil
	for _, m := range members {
		data.ViewerTeamIDs = append(data.ViewerTeamIDs, m.TeamID)
	}
	var access resourceAccessPolicy
	if f.singleTeam {
		id := f.project.TeamIDs[0]
		for _, m := range members {
			if m.TeamID != id || m.Role == "" {
				continue
			}
			value, err := a.owner.canonicalAuthorizationHeader(ctx, a.tx, a.workspace, "teams", metadataRecoveryRowKey{id: id}, telemetry.AuthorizationTeam, reflect.TypeFor[domain.Team](), []string{"ID", "Key", "ExternalSource", "Private", "ArchivedAt", "RetiredAt"})
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return err
			}
			team := value.Interface().(domain.Team)
			if team.ID != id {
				break
			}
			policy := *data
			policy.Teams, policy.TeamMembers = []domain.Team{team}, []domain.TeamMember{m}
			access.teams = viewerTeamScope(policy, visibleTeamSet(&policy, actor.ID, role), actor.ID, role)
			if access.projectAllowed(f.project) {
				return nil
			}
			break
		}
	}
	return f.authorizeTeams(ctx, a, *data, access)
}
