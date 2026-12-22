package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// The snapshot stamp is only an installation hint. The write depends on
// these record versions and the authority epoch, never on the workspace sum.
type documentSaveFence struct {
	stamp    copyStamp
	versions map[RecordKey]int64
	raw      []byte
	order    int
	create   *documentCreateFence
	issues   map[string]storedIssueRecord
	reverse  []string
	projects documentProjectStamp
	settings map[string]int64
	defaults map[string]bool
	grants   []domain.DocumentPermission
}

func (e *residentDocumentEdit) saveStamp() copyStamp {
	if e.saveFence != nil {
		return e.saveFence.stamp
	}
	return e.stored.Stamp()
}

func (e *residentDocumentEdit) saveAccessStamp(ctx context.Context) (copyStamp, string, error) {
	s := e.store
	stamp, epoch, err := s.accessStampAndEpoch(s.db.withCriticalReads(ctx), e.workspace)
	return stamp, epoch, PreWriteDatabaseError(err)
}

func (e *residentDocumentEdit) prepareSQL(ctx context.Context, payload any, mutate func(*domain.Bootstrap) (string, error), webhook bool) error {
	// The short authorization pool bounds admission before taking a
	// business connection. Do not carry a revision check across the reads.
	initial, _, err := e.saveAccessStamp(ctx)
	if err != nil {
		return err
	}
	tx, err := e.store.db.BeginTx(ctx, metadataReadOptions(e.store.dialect))
	if err != nil {
		return PreWriteDatabaseError(err)
	}
	defer tx.Rollback()
	e.base = &documentPointBase{best: -1, documentsPresent: true, projectsPresent: true}
	e.saveFence = &documentSaveFence{versions: make(map[RecordKey]int64)}
	if err := e.readSaveSnapshot(ctx, tx); err != nil {
		return err
	}
	if initial.workspaceID != e.saveFence.stamp.workspaceID {
		return ErrAuthForbidden
	}
	if authority := writeAuthorityFrom(ctx); authority != nil {
		if authority.workspace != e.workspace || authority.workspaceID != initial.workspaceID || authority.actor != e.actor.ID || e.profile.request.EditorSessionToken == "" {
			return ErrAuthForbidden
		}
		if authority.epoch != e.authzEpoch {
			return ErrResourceAccessChanged
		}
	}
	if e.store.webhookConfigured() {
		a := newSmallRecordAttempt(e.store, tx, e.owner, e.workspace, e.saveFence.stamp, nil)
		webhook, err = a.receiverDecision(ctx, true)
		if err != nil {
			return err
		}
	}
	// Keep the notification directory separate from the actor's own
	// membership rows, which determine the editor's grant.
	policy := e.base.data
	if e.profile.request.PrepareEditorSave != nil && e.eventType == "document.updated" {
		if err := e.readSaveMemberships(ctx, tx, &policy); err != nil {
			return err
		}
	}
	if err := tx.Rollback(); err != nil {
		return err
	}
	data := &e.base.data
	if prepare := e.profile.request.PrepareEditorSave; prepare != nil {
		if err := prepare(ctx, policy); err != nil {
			return err
		}
	}
	traceMark(ctx, "point_read")
	return e.runCallback(ctx, payload, mutate, webhook, data.ViewerRole, data.ViewerTeamIDs, e.actor.ID != "")
}

func (e *residentDocumentEdit) readSaveSnapshot(ctx context.Context, tx *sqlTx) error {
	s, b, f := e.store, e.base, e.saveFence
	reserve := func(size uint64) error { return e.owner.reserve(ctx, size) }
	if err := reserve(128 << 10); err != nil {
		return err
	}
	var err error
	b.data, f.stamp, _, err = s.readResidentWorkspacePolicy(ctx, tx, e.workspace, reserve, true, "teams", "teamSettings", "workspaceSettings", "teamParents")
	if err != nil {
		return err
	}
	e.authzEpoch, err = readAuthzEpoch(ctx, tx, f.stamp.workspaceID)
	if err != nil {
		return err
	}
	// Workspace feature switches are stored separately from the epoch.
	// Read their counter in the same snapshot as the policy.
	var version int64
	err = tx.QueryRowContext(ctx, "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='workspaceSettings'", e.workspace).Scan(&version)
	if err == nil {
		f.settings = map[string]int64{"workspaceSettings": version}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	a := newSmallRecordAttempt(s, tx, e.owner, e.workspace, f.stamp, nil)
	if actor, ok := actorFromContext(ctx); ok {
		e.actor = mutationInputActor(actor)
		b.data.Viewer = e.actor
		pinned := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: e.workspace, reader: tx})
		_, role, teams, err := s.resourceAccessPrincipal(pinned, f.stamp.workspaceID, actor.ID, reserve)
		if err != nil {
			return err
		}
		b.data.ViewerRole, b.data.TeamMembers = role, teams
		for _, membership := range teams {
			b.data.ViewerTeamIDs = append(b.data.ViewerTeamIDs, membership.TeamID)
		}
	}
	if e.eventType == "document.created" {
		f.create, err = a.beginDocumentCreateFence(ctx)
		if err != nil {
			return err
		}
		if f.create == nil {
			return ErrMetadataFieldInline
		}
	} else {
		id, err := s.documentSaveTarget(ctx, tx, e.workspace, e.profile.request.Ref)
		if err != nil {
			return err
		}
		if id != "" {
			row, err := e.readSaveRecord(ctx, tx, "documents", id)
			if err != nil {
				return err
			}
			f.raw, f.order = row.Data, row.Order
			raw, err := s.resolveStoredDocument(ctx, tx, e.workspace, "documents", f.raw, e.owner)
			if err != nil {
				return err
			}
			var doc domain.Document
			if err := unmarshalMetadataRecord(raw, &doc); err != nil {
				return err
			}
			if doc.ID != id {
				return ErrRecordJournalCoverage
			}
			f.grants = slices.Clip(doc.Permissions)
			normalizeDocumentPermissions(&doc)
			b.selectedID, b.best = id, 0
			b.documents = []documentPointRecord[domain.Document]{{0, doc}}
			b.data.Documents = []domain.Document{doc}
		}
		if err := e.readSaveRecipients(ctx, tx); err != nil {
			return err
		}
	}
	if err := e.readSaveLinks(ctx, tx); err != nil {
		return err
	}
	// Normalization supplies settings for teams without a stored row.
	// Keep that distinction for the row locks. A new settings row still
	// has to pass the authorization epoch check.
	for _, team := range b.data.Teams {
		if _, stored := b.data.TeamSettings[team.ID]; !stored {
			if f.defaults == nil {
				f.defaults = make(map[string]bool)
			}
			f.defaults[team.ID] = true
		}
	}
	normalizeStoredMetadata(&b.data)
	return nil
}

// A complete catalog proves an ID has no competing current slug. Resolve
// imported aliases in collection order with current names before old names.
func (s *SQLiteStore) documentSaveTarget(ctx context.Context, tx *sqlTx, workspace, ref string) (string, error) {
	a := smallRecordAttempt{tx: tx, workspace: workspace}
	if direct, err := a.attachmentIDUnambiguous(ctx, ref); err != nil || direct {
		return ref, err
	}
	slug := s.jsonText("data", "slugId")
	match := "(record_key=? OR " + slug + "=?)"
	var id string
	err := tx.QueryRowContext(ctx, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND ("+
		match+" OR "+s.searchJSONArrayMember("data", "previousSlugIds")+") ORDER BY CASE WHEN "+match+
		" THEN 0 ELSE 1 END,collection_order,record_key LIMIT 1", workspace, ref, ref, ref, ref, ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (e *residentDocumentEdit) readSaveRecord(ctx context.Context, tx *sqlTx, field, id string) (metadataCacheRow, error) {
	row := metadataCacheRow{Field: field, Key: id}
	var version, size int64
	length := metadataByteLength(tx.dialect, "r.data")
	err := tx.QueryRowContext(ctx, "SELECT r.collection_order,v.version,"+length+",CASE WHEN "+length+"<=? THEN r.data END"+
		" FROM workspace_metadata_records r JOIN record_versions v ON v.workspace_key=r.workspace_key AND v.field=r.field AND v.record_key=r.record_key AND v.deleted=0"+
		" WHERE r.workspace_key=? AND r.field=? AND r.record_key=?", metadataWorkBytes()/3, e.workspace, field, id).Scan(&row.Order, &version, &size, &row.Data)
	if err != nil {
		return row, err
	}
	if version <= 0 {
		return row, ErrRecordJournalCoverage
	}
	if row.Data == nil || int64(len(row.Data)) != size {
		return row, ErrMetadataWorkBudget
	}
	work, err := metadataAggregatePayloadJSONWork(ctx, row.Data)
	if err != nil {
		return row, err
	}
	if err := e.owner.reserve(ctx, work+uint64(size)*2+4096); err != nil {
		return row, err
	}
	e.saveFence.versions[RecordKey{field, id}] = version
	return row, nil
}

func (e *residentDocumentEdit) readSaveMemberships(ctx context.Context, tx *sqlTx, data *domain.Bootstrap) error {
	rows, err := tx.QueryContext(ctx, workspaceMembersSQL+" AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL", data.Workspace.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	data.Members = nil
	for rows.Next() {
		member, err := scanWorkspaceMember(rows)
		if err != nil {
			return err
		}
		if err := e.owner.reserve(ctx, uint64(len(member.User.Email)+len(member.User.DisplayName)+len(member.User.Name)+len(member.User.AvatarURL))+2048); err != nil {
			return err
		}
		data.Members = append(data.Members, member)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	teams, err := tx.QueryContext(ctx, "SELECT user_id,team_id FROM team_memberships WHERE workspace_id=?", data.Workspace.ID)
	if err != nil {
		return err
	}
	defer teams.Close()
	data.TeamMembers = nil
	for teams.Next() {
		var member domain.TeamMember
		if err := teams.Scan(&member.UserID, &member.TeamID); err != nil {
			return err
		}
		if err := e.owner.reserve(ctx, uint64(len(member.UserID)+len(member.TeamID))+256); err != nil {
			return err
		}
		data.TeamMembers = append(data.TeamMembers, member)
	}
	return teams.Err()
}

func (e *residentDocumentEdit) readSaveRecipients(ctx context.Context, tx *sqlTx) error {
	b := e.base
	// Display, mentions and delivery preferences use the same snapshot as
	// the document. No unrelated document or project bodies are selected.
	length := metadataByteLength(tx.dialect, "data")
	rows, err := tx.QueryContext(ctx, "SELECT field,record_key,CASE WHEN "+length+"<=? THEN data END FROM workspace_metadata_records"+
		" WHERE workspace_key=? AND (field IN ('users','notificationPreferences','pushSubscriptions') OR (field='subscriptions' AND "+
		e.store.jsonText("data", "resourceType")+"='document' AND "+e.store.jsonText("data", "resourceId")+"=?)) ORDER BY field,collection_order,record_key",
		MetadataRecordPageMaxBytes, e.workspace, b.selectedID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row metadataCacheRow
		if err := rows.Scan(&row.Field, &row.Key, &row.Data); err != nil {
			return err
		}
		if row.Data == nil {
			return ErrMetadataWorkBudget
		}
		work, err := metadataAggregatePayloadJSONWork(ctx, row.Data)
		if err != nil {
			return err
		}
		if err := e.owner.reserve(ctx, work+2048); err != nil {
			return err
		}
		shape := "array"
		if row.Field == "notificationPreferences" {
			shape = "map"
		}
		if err := appendResidentMetadataRow(&b.data, row, shape); err != nil {
			return err
		}
	}
	b.subscriptions = b.data.Subscriptions
	return rows.Err()
}

// An equal sum within a journal generation rules out a new reverse link.
// Project versions increase even on deletion. Only zero reservations vanish.
// Pin the settled journal head in the same statement as the sum so a change
// which was waiting for a sequence cannot stand in for a later project edit.
type documentProjectStamp struct {
	sum, head int64
}

func (e *residentDocumentEdit) projectStamp(ctx context.Context, tx *sqlTx) (documentProjectStamp, error) {
	var stamp documentProjectStamp
	id := e.saveFence.stamp.workspaceID
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(version),0),
		COALESCE((SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?
			AND NOT EXISTS (SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL)), -1)
		FROM record_versions WHERE workspace_key=? AND field='projects'`, id, id, e.workspace).Scan(&stamp.sum, &stamp.head)
	return stamp, err
}

// A single settled transaction can identify the only project to recheck.
// A missing, pruned or ambiguous delta leaves the full lookup in place.
func (e *residentDocumentEdit) changedProject(ctx context.Context, tx *sqlTx, now documentProjectStamp) (string, error) {
	f := e.saveFence
	if f.projects.head < 0 || now.head-f.projects.head != 1 || now.sum-f.projects.sum != 1 {
		return "", nil
	}
	release, err := e.owner.retain(ctx, 8*recordJournalMaxBytes)
	if err != nil {
		return "", ctx.Err()
	}
	defer release()
	var key string
	err = walkProjectJournal(ctx, tx, f.stamp.workspaceID, f.projects.head, now.head, func(id string, _ int64, epoch string, raw []byte) error {
		var change CommittedChange
		if epoch != e.authzEpoch || json.Unmarshal(raw, &change) != nil || change.TxID != id || change.AuthzEpoch != epoch || len(change.Invalidations) != 0 {
			return nil
		}
		for _, record := range change.Records {
			if record.Key.Kind != "projects" {
				continue
			}
			if key != "" || record.Key.ID == "" || !validMetadataKey(record.Key) {
				return coldPublishInexact("ambiguous project delta")
			}
			key = record.Key.ID
		}
		return nil
	})
	if errors.Is(err, errColdPublishInexact) {
		return "", nil
	}
	return key, err
}

// Imported resources can reference a document without a matching ProjectIDs
// entry. Select only their keys. A peer adding a reverse link invalidates
// this document's resource list, an unrelated project edit does not.
func (e *residentDocumentEdit) reverseProjects(ctx context.Context, tx *sqlTx, only string) ([]string, error) {
	id := e.base.selectedID
	resources := e.store.jsonText("p.data", "resources")
	// History can dwarf the resource list. Only decode a project that
	// contains the ID bytes or a JSON escape that could encode them.
	// CASE keeps the expensive predicate behind the byte test even if
	// the optimizer reorders the WHERE terms.
	var candidate, match string
	switch tx.dialect {
	case "mysql":
		candidate = "LOCATE(?,p.data)>0 OR LOCATE(CHAR(92),p.data)>0"
		match = "JSON_CONTAINS(" + resources + ",JSON_OBJECT('id',?))"
	case "postgres":
		candidate = "POSITION(convert_to(CAST(? AS text),'UTF8') IN p.data)>0 OR POSITION(decode('5c','hex') IN p.data)>0"
		match = "(" + resources + ")::jsonb @> jsonb_build_array(jsonb_build_object('id',CAST(? AS text)))"
	default:
		candidate = "instr(CAST(p.data AS BLOB),CAST(? AS BLOB))>0 OR instr(CAST(p.data AS BLOB),x'5c')>0"
		match = "EXISTS (SELECT 1 FROM json_each(p.data,'$.resources') r WHERE json_extract(r.value,'$.id')=?)"
	}
	query := "SELECT p.record_key FROM workspace_metadata_records p WHERE p.workspace_key=? AND p.field='projects' AND "
	args := []any{e.workspace}
	if only != "" {
		query += "p.record_key=? AND "
		args = append(args, only)
	}
	rows, err := tx.QueryContext(ctx, query+"CASE WHEN "+candidate+" THEN "+match+" ELSE FALSE END ORDER BY p.record_key", append(args, id, id)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if err := e.owner.reserve(ctx, uint64(len(key))+32); err != nil {
			return nil, err
		}
		ids = append(ids, key)
	}
	return ids, rows.Err()
}

func (e *residentDocumentEdit) readSaveLinks(ctx context.Context, tx *sqlTx) error {
	b := e.base
	ids := slices.Clone(e.profile.request.ProjectIDs)
	issues := slices.Clone(e.profile.scope.IssueIDs)
	if doc, ok := b.selectedDocument(); ok {
		projects, err := e.projectStamp(ctx, tx)
		if err != nil {
			return err
		}
		e.saveFence.projects = projects
		reverse, err := e.reverseProjects(ctx, tx, "")
		if err != nil {
			return err
		}
		e.saveFence.reverse = reverse
		ids = append(ids, reverse...)
		ids = append(ids, doc.ProjectIDs...)
		if e.profile.request.ReadExistingIssue && doc.IssueID != "" {
			issues = append(issues, doc.IssueID)
		}
	}
	if len(issues) != 0 {
		rows := e.store.newIssueMutationRows(tx, e.workspace)
		e.owner.release = append(e.owner.release, rows.Close)
		records, err := rows.load(ctx, issues, false)
		if err != nil {
			return err
		}
		e.saveFence.issues = records
		for _, record := range records {
			b.data.Issues = append(b.data.Issues, record.issue)
		}
	}
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		row, err := e.readSaveRecord(ctx, tx, "projects", id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		var project domain.Project
		if err := unmarshalMetadataRecord(row.Data, &project); err != nil {
			return err
		}
		if project.ID != id {
			return ErrRecordJournalCoverage
		}
		for i := range project.Resources {
			if project.Resources[i].PinnedTeamIDs == nil {
				project.Resources[i].PinnedTeamIDs = []string{}
			}
		}
		b.projects = append(b.projects, documentPointRecord[domain.Project]{row.Order, project})
		b.data.Projects = append(b.data.Projects, project)
	}
	return nil
}

func (e *residentDocumentEdit) editorLookups(ctx context.Context, tx *sqlTx, workspaceID, doc string) (*issueEditorLookups, error) {
	if !e.optimistic {
		return newIssueEditorLookups(ctx, &issueHotInputs{store: e.store, source: e.stored}, tx, e.workspace, workspaceID,
			domain.Issue{DocumentContent: &domain.DocumentContent{ID: doc}})
	}
	r := &issueEditorLookups{ctx: ctx, store: e.store, tx: tx, workspace: e.workspace, workspaceID: workspaceID, documentID: doc, liveMembers: true}
	return r, r.reserve(4096)
}

func (e *residentDocumentEdit) encodeSQLChanges(ctx context.Context) error {
	f := e.saveFence
	var tx *sqlTx
	for i := range e.changes {
		c := &e.changes[i]
		if c.field == "projects" {
			if tx == nil {
				var err error
				tx, err = e.store.db.BeginTx(ctx, metadataReadOptions(e.store.dialect))
				if err != nil {
					return err
				}
				defer tx.Rollback()
			}
			if err := e.rebaseRecord(ctx, tx, newIssueReferences(domain.Bootstrap{Users: e.users}), c); err != nil {
				return err
			}
			continue
		}
		c.order = f.order
		if e.store.db.canPackFullDocument() && (len(f.raw) >= packedFullDocumentMin || e.packDocument || isPackedDocumentRecord(c.field, f.raw)) {
			c.packDocument, e.packDocument = true, true
			e.writesPolicy = true
			continue
		}
		doc := c.after.(domain.Document)
		// Old rows can omit the implicit owner. Keep the normalized grant
		// in the response and publication, but do not turn an ordinary
		// edit into a policy write by persisting that synthetic grant.
		if f.create == nil && reflect.DeepEqual(doc.Permissions, e.before.Documents[0].Permissions) {
			doc.Permissions = f.grants
		}
		raw, release, err := e.store.encodeMetadataMutationPayload(ctx, doc)
		if err != nil {
			return err
		}
		e.owner.release = append(e.owner.release, release)
		c.raw, c.previous = raw, f.raw
		e.writesPolicy = e.writesPolicy || !editorPolicyUnchanged(c.field, f.raw, StripJSONNUL(raw))
	}
	return nil
}

func (e *residentDocumentEdit) checkSaveFence(ctx context.Context, tx *sqlTx, base copyStamp) error {
	f := e.saveFence
	if f.create == nil && base != f.stamp {
		id, err := e.store.documentSaveTarget(ctx, tx, e.workspace, e.profile.request.Ref)
		if err != nil {
			return err
		}
		if id != e.base.selectedID {
			return ErrConcurrentWrite
		}
		projects, err := e.projectStamp(ctx, tx)
		if err != nil {
			return err
		}
		if projects.sum != f.projects.sum {
			key, err := e.changedProject(ctx, tx, projects)
			if err != nil {
				return err
			}
			reverse, err := e.reverseProjects(ctx, tx, key)
			if err != nil {
				return err
			}
			want := f.reverse
			if key != "" {
				want = nil
				if slices.Contains(f.reverse, key) {
					want = []string{key}
				}
			}
			if !slices.Equal(reverse, want) {
				return ErrConcurrentWrite
			}
		}
	}
	// The document is already locked. Take each linked project in key
	// order, using an exclusive lock only for a resource list we change.
	for _, key := range e.saveKeys() {
		if key.Kind != "projects" {
			continue
		}
		locked, err := lockRecordRows(ctx, tx, e.workspace, []RecordKey{key}, e.changesKey(key))
		if err != nil {
			return err
		}
		if !locked[key] {
			return ErrConcurrentWrite
		}
	}
	var refs []RecordKey
	doc := e.data.Documents[0]
	for _, team := range e.base.data.Teams {
		if slices.Contains(doc.TeamIDs, team.ID) || slices.Contains(doc.InheritedTeamIDs, team.ID) {
			refs = append(refs, RecordKey{"teams", team.ID})
			if !f.defaults[team.ID] {
				refs = append(refs, RecordKey{"teamSettings", team.ID})
			}
		}
	}
	if missing, err := lockReferencedRecords(ctx, tx, e.workspace, refs); err != nil {
		return err
	} else if len(missing) != 0 {
		return ErrConcurrentWrite
	}
	if len(f.issues) != 0 {
		rows := e.store.newIssueMutationRows(tx, e.workspace)
		defer rows.Close()
		current, err := rows.load(ctx, sortedKeys(f.issues), true)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, f.issues) {
			return ErrConcurrentWrite
		}
	}
	return nil
}

func (e *residentDocumentEdit) saveKeys() []RecordKey {
	keys := make([]RecordKey, 0, len(e.saveFence.versions))
	for key := range e.saveFence.versions {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, compareRecordKeys)
	return keys
}

func (e *residentDocumentEdit) changesKey(key RecordKey) bool {
	return slices.ContainsFunc(e.changes, func(c residentRecordChange) bool {
		return c.field == key.Kind && c.id == key.ID
	})
}

func (e *residentDocumentEdit) lockSaveVersions(ctx context.Context, tx *sqlTx) error {
	f := e.saveFence
	if f.create != nil {
		a := newSmallRecordAttempt(e.store, tx, e.owner, e.workspace, f.stamp, nil)
		if err := f.create.reserve(ctx, a, e.data.Documents[0]); err != nil {
			return err
		}
	}
	for _, key := range e.saveKeys() {
		actual, err := tx.lockRecordVersions(e.workspace, []RecordKey{key}, e.changesKey(key))
		if err != nil {
			return err
		}
		if actual[key] != (lockedRecordVersion{version: f.versions[key]}) {
			return ErrConcurrentWrite
		}
	}
	if f.create != nil {
		if err := fenceFieldVersions(tx, e.workspace, []string{"teams"}, f.create.teams); err != nil {
			return err
		}
	}
	return fenceFieldVersions(tx, e.workspace, []string{"workspaceSettings"}, f.settings)
}

func (e *residentDocumentEdit) commitEditorSave(ctx context.Context, tx *sqlTx, base copyStamp, outcome *residentWriteOutcome) error {
	capture := tx.captureMetadataCommitStampFrom(e.workspace, base)
	capture.recordFenced = true
	err := tx.commitChecked(func() error {
		outcome.written = true
		if !e.installSave(ctx, capture) {
			e.store.markUnpublished(e.workspace)
		}
		return nil
	}, func() error {
		if err := checkDocumentDeadline(e.deadline); err != nil {
			return err
		}
		if authority := writeAuthorityFrom(ctx); authority != nil {
			return authority.CheckDeadline()
		}
		return nil
	})
	traceMark(ctx, "commit")
	return err
}

// Build the overlay after commit, outside all locks. Losing the race to a
// peer or running out of framing work cannot undo an acknowledged edit.
func (e *residentDocumentEdit) installSave(ctx context.Context, capture *metadataCommitStamp) bool {
	s := e.store
	final, ready := capture.result()
	if !ready || capture.missedPeer || capture.ownAdvance != 1 || ctx.Err() != nil {
		return false
	}
	source, err := s.retainMetadataLogicalSource(ctx, e.workspace)
	if err != nil {
		return false
	}
	defer source.Release()
	if source.behind.Load() || source.Stamp() != *capture.base {
		return false
	}
	if s.dialect != "sqlite" {
		if stamp, err := readMetadataStamp(ctx, s.db, e.workspace); err != nil || stamp != final {
			return false
		}
	}
	candidate, err := e.saveCandidate(ctx, source)
	if err != nil || candidate == nil {
		return false
	}
	if candidate.setPublicationStamp(final, final) != nil || !s.writeMu.TryLock() {
		candidate.Release()
		return false
	}
	retired := s.swapLogicalCandidate(e.workspace, candidate, source, nil, true, true)
	s.writeMu.Unlock()
	if retired != nil {
		retired.Release()
	}
	return retired != candidate
}

func (e *residentDocumentEdit) saveCandidate(ctx context.Context, source *metadataLogicalSource) (*metadataLogicalSource, error) {
	var projects *documentProjectIndex
	var links []residentRecordChange
	next, err := source.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		switch name {
		case "documents":
			for _, change := range e.changes {
				if change.field != name {
					continue
				}
				node := legacyMetadataWriteNativeRecord{value: reflect.ValueOf(change.after)}
				if e.saveFence.create != nil {
					return portfolioCollection{base: original, first: []metadataAggregateNode{node}}, true, nil
				}
				index, err := buildDocumentPointIndex(ctx, original, nil, nil)
				if err != nil || index == nil || len(index.byID[change.id]) != 1 {
					return nil, false, ErrBoundedMetadataCoverage
				}
				return documentUpdateCollection{base: original, documents: index, ordinals: index.byID[change.id], nodes: []metadataAggregateNode{node}}, true, nil
			}
		case "projects":
			for _, change := range e.changes {
				if change.field != name {
					continue
				}
				if projects == nil {
					var err error
					projects, err = buildDocumentProjectIndex(ctx, source, nil, nil, false)
					if err != nil || projects == nil {
						return nil, false, ErrBoundedMetadataCoverage
					}
				}
				ordinals := projects.projects[change.id]
				if len(ordinals) != 1 {
					return nil, false, ErrBoundedMetadataCoverage
				}
				// SQL collection order need not equal the installed offset.
				change.ordinal = ordinals[0]
				links = append(links, change)
			}
			if projects != nil {
				slices.SortFunc(links, func(a, b residentRecordChange) int { return a.ordinal - b.ordinal })
				collection := documentUpdateCollection{base: original, projects: projects}
				for _, link := range links {
					resources := link.after.(domain.Project).Resources
					collection.ordinals = append(collection.ordinals, link.ordinal)
					collection.nodes = append(collection.nodes, legacyDiscussionNativeDelta{
						base:    projects.rows[link.ordinal].node,
						changed: map[string]reflect.Value{"Resources": reflect.ValueOf(resources)},
					})
				}
				return collection, true, nil
			}
		}
		return metadataAggregateStoredNode{value: original}, false, nil
	})
	if err != nil {
		return nil, err
	}
	// Carry unchanged rows across the publication so the next link edit
	// need not decode every unrelated project to find its ordinal.
	if projects != nil {
		if _, err := buildDocumentProjectIndex(ctx, next, projects, links, false); err != nil {
			next.Release()
			return nil, err
		}
	}
	return next, nil
}
