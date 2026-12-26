package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"reflect"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// A standalone create reads the root and teams, plus the actor and live
// membership under the authorization epoch. Its only metadata write is a
// new ID, so there is no need for the rest of the document collection to
// be current. This projection belongs to the attempt, never to the installed
// source: that source may be missing commits from another replica.
type documentCreateFence struct {
	restore     *documentDeleteFence
	generation  string
	root        int64
	teams       map[string]int64
	order       int
	reuseInputs bool
	recreated   bool
	row         metadataLogicalNode // borrowed from requested until persistence
}

func (a *smallRecordAttempt) beginDocumentCreateFence(ctx context.Context) (*documentCreateFence, error) {
	f := &documentCreateFence{}
	var shape sql.NullString
	var split int
	var team sql.NullInt64
	var revision int64
	// Sample both counters and the revision in a single statement. Only
	// an exact match permits reusing the installed callback inputs.
	err := a.tx.QueryRowContext(ctx, `SELECT m.generation,v.version,t.version,
		(SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind=?),`+
		a.store.jsonText("w.data", metadataCollectionsKey+".documents")+
		",CASE WHEN "+journalNoInlineDocumentsSQL(a.tx.dialect, "w.data")+` THEN 1 ELSE 0 END
		FROM workspace_states w JOIN record_versions v ON v.workspace_key=w.workspace_key
		  AND v.field='@core' AND v.record_key='root' AND v.deleted=0
		LEFT JOIN metadata_field_versions t ON t.workspace_key=w.workspace_key AND t.field='teams'
		CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND w.workspace_id=?
		  AND m.id=1 AND m.enabled=1 AND m.capturing=1`,
		a.workspace, cacheKindMetadata, a.workspace, a.base.workspaceID).Scan(&f.generation, &f.root, &team, &revision, &shape, &split)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRecordJournalCoverage
	}
	if err != nil {
		return nil, err
	}
	if f.root <= 0 || f.generation == "" {
		return nil, ErrRecordJournalCoverage
	}
	// Keep collection conversions and ambiguous inline values on the
	// existing exact-image path, which owns the complete root transition.
	if split != 1 || shape.String != "array" {
		return nil, nil
	}
	f.teams = make(map[string]int64, 1)
	if team.Valid {
		f.teams["teams"] = team.Int64
	}
	f.reuseInputs = a.source != nil && revision == a.base.revision && a.source.Stamp() == a.base && !a.source.behind.Load()
	return f, nil
}

func (f *documentCreateFence) inputs(ctx context.Context, a *smallRecordAttempt, data *domain.Bootstrap) error {
	if f.reuseInputs {
		return nil
	}
	// Project only the callback's policy. Reading it after sampling the
	// counters also covers changes between the initial stamp and the sample.
	policy, stamp, _, err := a.store.readResidentWorkspacePolicy(ctx, a.tx, a.workspace, func(size uint64) error { return a.owner.reserve(ctx, size) }, true, "teams")
	if err != nil {
		return err
	}
	if stamp.workspaceID != a.base.workspaceID {
		return ErrResourceAccessChanged
	}
	data.Workspace, data.Viewer, data.Teams = policy.Workspace, policy.Viewer, policy.Teams
	return nil
}

// Document creates hold the exclusive authorization epoch through commit.
// lockEpoch takes it after the versions and the field counters, as journal
// capture does. Read the current order boundary only then, so concurrent
// prepends get distinct positions.
func (f *documentCreateFence) lock(ctx context.Context, a *smallRecordAttempt, doc domain.Document, lockEpoch func() error) error {
	if err := f.reserve(ctx, a, doc); err != nil {
		return err
	}
	if entry := f.restore; entry != nil {
		versions, err := a.tx.lockRecordVersions(a.workspace, []RecordKey{entry.key}, true)
		if err != nil {
			return err
		}
		if v, ok := versions[entry.key]; !ok || v.deleted || v.version != entry.version {
			return ErrConcurrentWrite
		}
	}
	if err := fenceFieldVersions(a.tx, a.workspace, []string{"teams"}, f.teams); err != nil {
		return err
	}
	if err := lockEpoch(); err != nil {
		return err
	}
	return f.prependOrder(ctx, a)
}

func (f *documentCreateFence) reserve(ctx context.Context, a *smallRecordAttempt, doc domain.Document) error {
	scope := MetadataRecordScope{
		Write: []RecordKey{{Kind: "documents", ID: doc.ID}},
	}
	if doc.ID == "" || !utf8.ValidString(doc.ID) || !validMetadataKey(scope.Write[0]) || a.source != nil && (len(doc.ProjectIDs) != 0 || doc.IssueID != "") {
		return ErrBoundedMetadataCoverage
	}
	root, err := a.lockRootVersion(ctx, a.shareLock)
	if err != nil {
		return err
	}
	if root != f.root {
		return ErrConcurrentWrite
	}
	locked, err := a.tx.reserveAndLockVersions(a.workspace, scope.Write, scope.Write, true)
	if err != nil {
		return err
	}
	if row, found := locked[scope.Write[0]]; found && !row.deleted {
		return &errRecordVersionConflict{keys: []metadataRecordKey{{"documents", doc.ID}}}
	} else if found && row.version > 0 {
		// A real tombstone, unlike our version-zero reservation,
		// requires removing any old local copy before installation.
		f.recreated = true
	} else if !found && a.tx.dialect != "sqlite" {
		return ErrRecordJournalCoverage
	}
	// A missing captured version must never turn an existing canonical
	// row into an upsert. Check the physical key as well (TEXT/BLOB on SQLite).
	predicate, args := recordFencePredicate(a.workspace, scope.Write, a.tx.dialect == "sqlite")
	var existing int
	err = a.tx.QueryRowContext(ctx, "SELECT 1 FROM workspace_metadata_records WHERE "+predicate, args...).Scan(&existing)
	if err == nil {
		return ErrRecordJournalCoverage
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

// Only the order boundary needs serialization with other prepends.
func (f *documentCreateFence) prependOrder(ctx context.Context, a *smallRecordAttempt) error {
	var first sql.NullInt64
	if err := a.tx.QueryRowContext(ctx, "SELECT MIN(collection_order) FROM workspace_metadata_records WHERE workspace_key=? AND field='documents'", a.workspace).Scan(&first); err != nil {
		return err
	}
	if first.Valid {
		if first.Int64 <= math.MinInt32 {
			return ErrBoundedMetadataCoverage
		}
		f.order = int(first.Int64 - 1)
	}
	if err := checkRecordJournalCoverage(ctx, a.tx, a.workspace); err != nil {
		return err
	}
	var generation string
	if err := a.tx.QueryRowContext(ctx, "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1").Scan(&generation); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRecordJournalCoverage
		}
		return err
	}
	if generation != f.generation {
		return ErrRecordJournalCoverage
	}
	return nil
}

// The first row of a standalone create must be its event aggregate.
func (f *documentCreateFence) selectRow(ctx context.Context, requested *metadataLogicalSource, id string) error {
	field, _ := metadataFieldByName("documents")
	err := requested.fields[field.index].Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
		key, err := issueHotField(ctx, item, "ID")
		if err != nil {
			return err
		}
		match, err := key.StringEqual(ctx, id)
		if err != nil {
			return err
		}
		if !match {
			return ErrBoundedMetadataCoverage
		}
		item.window = nil
		f.row = item
		return ErrMetadataIterationDone
	})
	if errors.Is(err, ErrMetadataIterationDone) {
		return nil
	}
	if err == nil {
		return ErrBoundedMetadataCoverage
	}
	return err
}

// Use the same offload, large-row and index writers as a first document.
func (f *documentCreateFence) persist(ctx context.Context, a *smallRecordAttempt, requested *metadataLogicalSource, id string) (*metadataLogicalSource, error) {
	field, _ := metadataFieldByName("documents")
	next := requested.fields[field.index]
	plan := legacyMetadataWritePlan{store: a.store, tx: a.tx, workspace: a.workspace, workspaceID: a.base.workspaceID, work: a.owner, actual: requested}
	documents := legacyMetadataWriteField{field: field, before: a.source.fields[field.index], next: next}
	if err := plan.writeLargeRowFirstRecords(ctx, &documents, []legacyMetadataWriteRow{{id: id, ordinal: f.order, next: f.row}}); err != nil {
		return nil, err
	}
	if err := requested.Retain(); err != nil {
		return nil, err
	}
	return requested, nil
}

// SQLite validates the row, its version and journal coverage in the
// writer's snapshot. Preserve both key encodings and reject duplicates
// just as lockRecordVersions does on its own.
type sqliteDocumentCheck struct {
	present              bool
	gaps, count, deleted int
	current              int64
}

func (c *sqliteDocumentCheck) query(a *smallRecordAttempt, key RecordKey) (string, []any, []any) {
	coverage, args := recordJournalCoverageSQL(a.tx, a.workspace)
	where, values := recordFencePredicate(a.workspace, []RecordKey{key}, true)
	query := ` FROM (SELECT (` + coverage + `) gaps,COUNT(*) n,COALESCE(MAX(version),0) version,COALESCE(MAX(deleted),0) deleted
		FROM record_versions WHERE ` + where + `) v
		LEFT JOIN workspace_metadata_records d ON d.workspace_key=? AND d.field=? AND d.record_key=?`
	args = append(append(args, values...), a.workspace, key.Kind, key.ID)
	return query, args, []any{&c.present, &c.gaps, &c.count, &c.current, &c.deleted}
}

const sqliteDocumentColumns = `SELECT d.record_key IS NOT NULL,v.gaps,v.n,v.version,v.deleted`

func (a *smallRecordAttempt) checkSQLiteDocument(ctx context.Context, key RecordKey, version int64) error {
	var c sqliteDocumentCheck
	from, args, dest := c.query(a, key)
	if err := a.tx.QueryRowContext(ctx, sqliteDocumentColumns+from, args...).Scan(dest...); err != nil {
		return err
	}
	return c.validate(ctx, a, key, version)
}

func (c *sqliteDocumentCheck) validate(ctx context.Context, a *smallRecordAttempt, key RecordKey, version int64) error {
	if !c.present {
		return a.missingArrayRecord(ctx, key.Kind)
	}
	if c.count > 1 {
		return ErrRecordJournalCoverage
	}
	if c.count == 0 || c.deleted != 0 || c.current != version {
		return ErrConcurrentWrite
	}
	if c.gaps != 0 {
		return ErrRecordJournalCoverage
	}
	return nil
}

// The callback uses the role and team IDs together. The left join keeps
// active members without teams. Uploads also require the active account and
// a version for the feature settings read in this snapshot.
func (a *smallRecordAttempt) readDocumentActor(ctx context.Context, data *domain.Bootstrap, actor domain.User, attachment *documentAttachmentFence) error {
	data.Viewer = mutationInputActor(actor)
	version, join := "NULL", ""
	args := []any{a.base.workspaceID, actor.ID}
	if attachment != nil {
		version = "v.version"
		join = ` JOIN auth_users u ON u.id=m.user_id AND u.active=1 AND u.deleted_at IS NULL
			LEFT JOIN metadata_field_versions v ON v.workspace_key=? AND v.field='workspaceSettings'`
		args = append([]any{a.workspace}, args...)
	}
	rows, err := a.tx.QueryContext(ctx, "SELECT m.role,m.status,t.team_id,"+version+" FROM workspace_memberships m"+join+`
		LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id
		WHERE m.workspace_id=? AND m.user_id=?`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var found bool
	var settings sql.NullInt64
	for rows.Next() {
		var status string
		var team sql.NullString
		if err := rows.Scan(&data.ViewerRole, &status, &team, &settings); err != nil {
			return err
		}
		if status != "active" {
			return ErrAuthForbidden
		}
		found = true
		if team.Valid {
			if err := a.owner.reserve(ctx, uint64(len(team.String))+64); err != nil {
				return err
			}
			data.ViewerTeamIDs = append(data.ViewerTeamIDs, team.String)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !found {
		return ErrAuthForbidden
	}
	if attachment != nil && settings.Valid {
		attachment.settings = map[string]int64{"workspaceSettings": settings.Int64}
	}
	return nil
}
