package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// Creation consumes the ordered project collection: fractional positions
// make the next position order-dependent and the new row precedes the first.
// Validate journal deltas at commit, including new rows absent at preparation.
type projectCreateFence struct {
	auth       projectResourceFence
	fields     coldPublishState
	order      projectCreateOrder
	point      bool
	initialize bool
	actor      domain.Bootstrap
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
	if err := a.changeProjectCreateTx(ctx, metadataReadOptions(a.tx.dialect)); err != nil {
		return nil, data, 0, err
	}
	stamp, err := readMetadataStampWithCoverage(ctx, a.tx, a.workspace)
	if err != nil {
		return nil, data, 0, err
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
	checkpoint, err := readMetadataCatalogCheckpoint(ctx, a.tx, a.workspace, "projects")
	if err != nil {
		return nil, data, 0, err
	}
	s := a.store
	var shape sql.NullString
	var split int
	err = a.tx.QueryRowContext(ctx, "SELECT m.generation,v.version,e.epoch,"+s.jsonText("w.data", metadataCollectionsKey+".projects")+
		",CASE WHEN "+journalNoInlineArraySQL(s.dialect, "w.data", "projects")+` THEN 1 ELSE 0 END
        FROM workspace_states w JOIN record_versions v ON v.workspace_key=w.workspace_key
            AND v.field='@core' AND v.record_key='root' AND v.deleted=0
        LEFT JOIN workspace_authz_epochs e ON e.workspace_id=w.workspace_id
        CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND w.workspace_id=? AND m.id=1 AND m.enabled=1 AND m.capturing=1`, a.workspace, stamp.workspaceID).Scan(&f.auth.generation, &f.auth.root, &f.auth.epoch, &shape, &split)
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
	if err := f.auth.authorize(ctx, a, &f.actor); err != nil {
		return nil, data, 0, err
	}
	if err := a.readMemberTeams(ctx, f.actor.Viewer.ID, func(id string) { f.actor.ViewerTeamIDs = append(f.actor.ViewerTeamIDs, id) }); err != nil {
		return nil, data, 0, err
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
	if f.point {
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
	if err := a.lockJournalMode(ctx, f.auth.generation); err != nil {
		return err
	}
	if a.tx.dialect != "mysql" {
		if err := a.lockProjectActor(ctx, f.actor, true, false); err != nil {
			return err
		}
	}
	return a.tx.measureWriteLock(ctx, func() error {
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
		// Inserting a project may advance this epoch. Avoid a shared lock
		// upgrade when two creators race for the same first position.
		if !f.auth.epoch.Valid {
			if err := a.reserveAuthorizationEpoch(ctx, true); err != nil {
				return err
			}
			f.auth.epoch.Valid = true
		}
		epoch, err := a.authorizationEpoch(ctx, a.lock)
		if err != nil {
			return err
		}
		if epoch != f.auth.epoch {
			return ErrConcurrentWrite
		}
		if err := f.auth.lockRegistration(ctx, a); err != nil {
			return err
		}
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
		return checkRecordJournalCoverage(ctx, a.tx, a.workspace)
	})
}
