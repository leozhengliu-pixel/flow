package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"weak"

	"flow/api/internal/domain"
)

// The stamp can certify a prepared lookup. The write still depends on
// record versions and the authority epoch.
type documentSaveFence struct {
	stamp    copyStamp
	versions map[RecordKey]int64
	raw      []byte
	order    int
	create   *documentCreateFence
	issues   map[string]storedIssueRecord
	reverse  []string
	projects int64
	settings map[string]int64
	// Teams with no settings row in the SQL snapshot.
	defaultSettings []bool
	// The save was prepared from the installed copy at this stamp.
	installed bool
}

func (e *residentDocumentEdit) saveStamp() copyStamp {
	if e.saveFence != nil {
		return e.saveFence.stamp
	}
	return e.stored.Stamp()
}

type documentSaveStamp struct {
	id                  string
	settings            sql.NullInt64
	document, projects  int64
	live, gaps, markers int
	fields              WriteCollections
}

var ErrDocumentSaveWorkspaceMissing = errors.New("workspace not found")

func (e *residentDocumentEdit) saveAccessStamp(ctx context.Context, save *documentSaveStamp) (copyStamp, string, error) {
	s := e.store
	ctx = s.db.withCriticalReads(ctx)
	var fields *WriteCollections
	var gaps *int
	read := func(fields *WriteCollections) (copyStamp, string, error) {
		stamp, epoch, err := s.readAccessStampForWrite(ctx, s.db, e.workspace, gaps, fields, save)
		if errors.Is(err, sql.ErrNoRows) && !MayHaveCommitted(err) {
			// The stamp also joins journal mode. Confirm which row is absent
			// before reporting a missing workspace.
			_, missing := readMetadataStamp(ctx, s.db, e.workspace)
			switch {
			case errors.Is(missing, sql.ErrNoRows):
				err = ErrDocumentSaveWorkspaceMissing
			case missing != nil:
				err = missing
			default:
				err = ErrDatabaseUnavailable
			}
		}
		return stamp, epoch, PreWriteDatabaseError(err)
	}
	if save != nil {
		gaps = &save.gaps
		source := e.owner.source
		if source != nil && source.certifiesSplitSave(source.Stamp()) && s.RecordJournalCapture() == RecordJournalCaptureTriggers {
			stamp, epoch, err := read(nil)
			if err != nil || source.certifiesSplitSave(stamp) {
				return stamp, epoch, err
			}
			// A different revision needs a complete decision, including
			// fresh versions, journal coverage and policy in the same read.
		}
		save.fields.Documents, save.fields.Projects = true, true
		fields = &save.fields
	}
	return read(fields)
}

func (e *residentDocumentEdit) prepareSQL(ctx context.Context, payload any, mutate func(*domain.Bootstrap) (string, error), webhook bool) error {
	var save *documentSaveStamp
	if e.profile.request.InstalledCopy && e.eventType != "document.created" && e.store.RecordJournalReady() {
		if source, err := e.takeSaveCopy(ctx); err == nil {
			field, _, _ := metadataLogicalField("documents")
			index, err := buildDocumentPointIndex(ctx, source.fields[field], nil, nil)
			if err == nil && index != nil {
				if best, ordinals := index.resolve(e.profile.request.Ref); best >= 0 && len(ordinals) == 1 {
					save = &documentSaveStamp{id: index.rows[best].id}
				}
			}
			if save == nil {
				source.Release()
			} else {
				e.owner.source = source
			}
		}
	}
	// The short authorization pool bounds admission before taking a
	// business connection. Do not carry a revision check across the reads.
	initial, epoch, err := e.saveAccessStamp(ctx, save)
	if err != nil {
		e.owner.Close()
		return err
	}
	if save != nil {
		prepared, err := e.prepareInstalled(ctx, initial, epoch, save, payload, mutate)
		if errors.Is(err, ErrMetadataWorkBudget) {
			// The callback may already have staged changes. Start a fresh edit.
			return residentFallback(residentCopyBudget)
		}
		if prepared || err != nil {
			return err
		}
	}
	tx, err := e.store.db.BeginTx(ctx, e.store.preparationOptions())
	if err != nil {
		return PreWriteDatabaseError(err)
	}
	defer tx.Rollback()
	e.base = &documentPointBase{best: -1, documentsPresent: true, projectsPresent: true}
	e.saveFence = &documentSaveFence{versions: make(map[RecordKey]int64)}
	err = e.readSaveSnapshot(ctx, tx)
	inline := errors.Is(err, ErrMetadataFieldInline)
	if inline && writeAuthorityFrom(ctx) != nil {
		return ErrResourceAccessChanged
	}
	if err != nil && !inline {
		return err
	}
	if initial.workspaceID != e.saveFence.stamp.workspaceID {
		return ErrAuthForbidden
	}
	if err := e.checkSaveAuthority(ctx); err != nil {
		return err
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
	if inline {
		// The inline snapshot returns before the usual normalization. Check
		// the credential against the same defaults as the installed writer.
		normalizeStoredMetadata(&policy)
	}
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
		if err := prepare(ctx, policy, ""); err != nil {
			return err
		}
	}
	if inline {
		// A standalone edit also checks its credential before switching writers.
		// No mutation callback or write transaction has started.
		if e.profile.request.InlineFallback {
			e.owner.Close()
			return ErrDocumentSaveInline
		}
		return ErrConcurrentWrite
	}
	traceMark(ctx, "point_read")
	return e.runCallback(ctx, nil, payload, mutate, webhook, data.ViewerRole, data.ViewerTeamIDs, e.actor.ID != "")
}

func (e *residentDocumentEdit) checkSaveAuthority(ctx context.Context) error {
	authority := writeAuthorityFrom(ctx)
	if authority == nil {
		return nil
	}
	if authority.workspace != e.workspace || authority.workspaceID != e.saveFence.stamp.workspaceID || authority.actor != e.actor.ID || e.profile.request.EditorSessionToken == "" {
		return ErrAuthForbidden
	}
	if authority.epoch != e.authzEpoch {
		return ErrResourceAccessChanged
	}
	return nil
}

// prepareInstalled takes everything but the document's row and the actor's
// access from the installed copy, which holds the stored records while its
// stamp is current. The transaction checks the same inputs as a SQL save. False:
// nothing is decided, and the records are read with SQL.
func (e *residentDocumentEdit) prepareInstalled(ctx context.Context, stamp copyStamp, epoch string, save *documentSaveStamp, payload any, mutate func(*domain.Bootstrap) (string, error)) (prepared bool, err error) {
	s, source, mark := e.store, e.owner.source, len(e.owner.release)
	defer func() {
		if !prepared {
			e.releaseFrom(mark)
			e.owner.source = nil
			source.Release()
		}
	}()
	if epoch == "" || save.document <= 0 || save.fields.NeedsInstalledWrite() || save.gaps != 0 || save.markers != 0 || !s.RecordJournalReady() {
		return false, nil
	}
	// Check coverage before decoding any inputs from the copy.
	index, _ := savedProjectIndex(source, nil, stamp)
	if index == nil || len(index.rows) != save.live {
		return false, nil
	}
	base, err := readDocumentPointBase(ctx, e.owner, source, e.profile.request, true)
	if errors.Is(err, ErrBoundedMetadataCoverage) {
		return false, nil // SQL reads less of the workspace.
	}
	if err != nil {
		return false, err
	}
	if len(base.documents) != 1 || base.selectedID != save.id || base.data.Workspace.ID != stamp.workspaceID {
		return false, nil
	}
	e.base, e.authzEpoch = base, epoch
	e.saveFence = &documentSaveFence{
		stamp: stamp, projects: save.projects, installed: true,
		versions: map[RecordKey]int64{{"documents", save.id}: save.document},
	}
	reverse, _, reason, err := e.indexedSaveProjects(ctx, source, nil)
	if err != nil || reason != "project-index.hit" {
		return false, err
	}
	e.saveFence.reverse = reverse
	if save.settings.Valid {
		e.saveFence.settings = map[string]int64{"workspaceSettings": save.settings.Int64}
	}
	// The directory needs a live epoch read, which can require the only
	// connection. Resolve it before opening the reader used by the callback.
	load := e.profile.request.LoadEditorDirectory
	if load != nil {
		if err := load(ctx, stamp.workspaceID, epoch); errors.Is(err, ErrBoundedMetadataCoverage) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	tx, err := s.db.BeginTx(ctx, s.preparationOptions())
	if err != nil {
		return false, PreWriteDatabaseError(err)
	}
	defer tx.Rollback()
	if err := e.readSavePrincipal(ctx, tx); err != nil {
		return false, err
	}
	if err := e.readSaveDocument(ctx, tx, base.selectedID); errors.Is(err, sql.ErrNoRows) || errors.Is(err, errMutationCopyStale) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	webhook := false
	if s.webhookConfigured() {
		webhook, err = newSmallRecordAttempt(s, tx, e.owner, e.workspace, stamp, source).receiverDecision(ctx, false)
		if err != nil {
			return false, err
		}
	}
	reader := tx
	if load == nil && e.profile.request.PrepareEditorSave != nil {
		// Standalone authorization can still need a separate connection.
		if err := tx.Rollback(); err != nil {
			return false, err
		}
		reader = nil
	}
	if err := e.checkSaveAuthority(ctx); err != nil {
		return false, err
	}
	if prepare := e.profile.request.PrepareEditorSave; prepare != nil {
		if err := prepare(ctx, base.data, e.authzEpoch); errors.Is(err, ErrBoundedMetadataCoverage) {
			return false, nil // SQL supplies the notification directory.
		} else if err != nil {
			return false, err
		}
	}
	countSaveLookup("installed-copy.used")
	traceMark(ctx, "point_read")
	return true, e.runCallback(ctx, reader, payload, mutate, webhook, base.data.ViewerRole, base.data.ViewerTeamIDs, e.actor.ID != "")
}

func (e *residentDocumentEdit) readSaveSnapshot(ctx context.Context, tx *sqlTx) error {
	s, b, f := e.store, e.base, e.saveFence
	reserve := func(size uint64) error { return e.owner.reserve(ctx, size) }
	if err := reserve(128 << 10); err != nil {
		return err
	}
	var source *metadataLogicalSource
	var sourceErr error
	if e.eventType != "document.created" {
		source, sourceErr = e.takeSaveCopy(ctx)
		if sourceErr == nil {
			defer source.Release()
		}
	}
	var err error
	// The root and recipient rows must come from the same snapshot.
	var needsInstalled bool
	var stream inlineRecordStream
	selection := rootRecordSelection{needsInstalled: &needsInstalled}
	if e.eventType != "document.created" {
		selection.stream = &stream
		defer func() { stream.root.Close() }()
		selection.inline = []string{"users", "subscriptions", "notificationPreferences", "pushSubscriptions"}
		selection.required = []string{"documents", "projects"}
	} else if len(e.profile.request.ProjectIDs) > 0 {
		selection.required = []string{"projects"}
	}
	b.data, f.stamp, _, err = s.readSelectedWorkspacePolicy(ctx, tx, e.workspace, reserve, true, selection, "teams", "teamSettings", "workspaceSettings", "teamParents")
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
	if err := e.readSavePrincipal(ctx, tx); err != nil {
		return err
	}
	if needsInstalled {
		return ErrMetadataFieldInline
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
			if err := e.readSaveDocument(ctx, tx, id); err != nil {
				return err
			}
		}
		if err := e.readInlineSaveRecipients(ctx, stream); err != nil {
			return err
		}
		if err := e.readSaveRecipients(ctx, tx); err != nil {
			return err
		}
	}
	if err := e.readSaveLinks(ctx, tx, source, sourceErr); err != nil {
		return err
	}
	// Normalization supplies defaults for the callback. Only stored
	// settings can be locked. A first settings write moves the epoch.
	for i, team := range b.data.Teams {
		if _, ok := b.data.TeamSettings[team.ID]; !ok {
			if f.defaultSettings == nil {
				if err := reserve(uint64(len(b.data.Teams))); err != nil {
					return err
				}
				f.defaultSettings = make([]bool, len(b.data.Teams))
			}
			f.defaultSettings[i] = true
		}
	}
	normalizeStoredMetadata(&b.data)
	return nil
}

type documentFoldActorKey struct{}

// WithDocumentFoldActor attributes accepted updates to their last author.
// Only the worker folding this document supplies the receipt context.
func WithDocumentFoldActor(ctx context.Context, head DocumentBodyDeltaHead, actor domain.User) context.Context {
	return context.WithValue(ContextWithActor(ctx, actor), documentFoldActorKey{}, head)
}

func (e *residentDocumentEdit) readSavePrincipal(ctx context.Context, tx *sqlTx) error {
	actor, ok := actorFromContext(ctx)
	if !ok {
		return nil
	}
	data := &e.base.data
	pinned := context.WithValue(e.owner.metadataOutputContext(ctx), workspaceReadKey{}, workspaceRead{database: e.store.db, workspace: e.workspace, reader: tx})
	if head, fold := ctx.Value(documentFoldActorKey{}).(DocumentBodyDeltaHead); fold &&
		e.eventType == "document.updated" && head.Workspace == e.workspace && head.RecordID == e.profile.request.Ref &&
		writeAuthorityFrom(ctx) == nil && e.profile.request.EditorSessionToken == "" && e.profile.request.CheckEditorRole == nil {
		// Attribution confers no grants. Read erasure in the same snapshot
		// as the notice directory and the epoch checked at commit.
		if erased, err := e.store.ErasedFromWorkspace(pinned, e.saveFence.stamp.workspaceID, actor.ID); err != nil {
			return err
		} else if erased {
			actor = domain.DeletedUserIdentity(actor.ID)
		}
		e.actor = mutationInputActor(actor)
		data.Viewer, data.ViewerRole, data.ViewerTeamIDs, data.TeamMembers = e.actor, "", nil, nil
		return nil
	}
	user, role, teams, err := e.store.resourceAccessPrincipal(pinned, e.saveFence.stamp.workspaceID, actor.ID, func(size uint64) error { return e.owner.reserve(ctx, size) })
	if e.profile.request.LocalViewer && user.ID == "" && errors.Is(err, ErrAuthForbidden) {
		user, role = actor, data.ViewerRole
	} else if err != nil {
		return err
	}
	// A browser actor needs both a current account and an active membership.
	if e.profile.request.EditorSessionToken != "" && (!user.Active || user.Deleted || user.ID != actor.ID) {
		return ErrAuthForbidden
	}
	user.Via = actor.Via
	e.actor = mutationInputActor(user)
	data.Viewer, data.ViewerRole, data.TeamMembers, data.ViewerTeamIDs = e.actor, role, teams, nil
	for _, membership := range teams {
		data.ViewerTeamIDs = append(data.ViewerTeamIDs, membership.TeamID)
	}
	return nil
}

func (e *residentDocumentEdit) readSaveDocument(ctx context.Context, tx *sqlTx, id string) error {
	b, f := e.base, e.saveFence
	row, err := e.readSaveRecord(ctx, tx, "documents", id)
	if err != nil {
		return err
	}
	f.raw, f.order = row.Data, row.Order
	var doc domain.Document
	if isPackedDocumentRecord("documents", f.raw) {
		// Decode the body once. The latest revision can refer to that same
		// body, and runCallback copies the inputs before editing them.
		doc, err = decodePackedDocument(ctx, tx, e.workspace, f.raw, func(size int) error {
			return e.owner.reserve(ctx, uint64(size)*7+8<<20)
		})
		if err != nil {
			return err
		}
	} else {
		raw, err := resolveDocumentMarkersOwned(ctx, e.owner, "documents", f.raw)
		if err != nil {
			return err
		}
		if err := unmarshalMetadataRecord(raw, &doc); err != nil {
			return err
		}
	}
	if doc.ID != id {
		return ErrRecordJournalCoverage
	}
	normalizeDocumentPermissions(&doc)
	b.selectedID, b.best = id, 0
	b.documents = []documentPointRecord[domain.Document]{{0, doc}}
	b.data.Documents = []domain.Document{doc}
	return nil
}

// A complete catalog proves an ID has no competing current slug. Resolve
// imported aliases in collection order with current names before old names.
func (s *SQLiteStore) documentSaveTarget(ctx context.Context, tx *sqlTx, workspace, ref string) (string, error) {
	if !utf8.ValidString(ref) {
		return "", nil
	}
	a := smallRecordAttempt{tx: tx, workspace: workspace}
	if direct, err := a.attachmentIDUnambiguous(ctx, ref); err != nil || direct {
		return ref, err
	}
	return s.resolveDocumentSaveTarget(ctx, tx, workspace, ref)
}

func (s *SQLiteStore) documentSlugMatch(column string) string {
	if s.dialect == "mysql" {
		// Compare JSON strings by their UTF-8 bytes, including trailing
		// spaces. The string "null" is a slug distinct from JSON null.
		return "JSON_CONTAINS(CONVERT(" + column + " USING utf8mb4),JSON_QUOTE(?),'$.slugId')"
	}
	return s.jsonText(column, "slugId") + "=?"
}

func (s *SQLiteStore) resolveDocumentSaveTarget(ctx context.Context, tx *sqlTx, workspace, ref string) (string, error) {
	if !utf8.ValidString(ref) {
		return "", nil
	}
	match := "(record_key=? OR " + s.documentSlugMatch("data") + ")"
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
	query := "SELECT r.collection_order,v.version," + length + ",CASE WHEN " + length + "<=? THEN r.data END"
	args := []any{metadataWorkBytes() / 3}
	dest := []any{&row.Order, &version, &size, &row.Data}
	const from = " FROM workspace_metadata_records r JOIN record_versions v ON v.workspace_key=r.workspace_key AND v.field=r.field AND v.record_key=r.record_key AND v.deleted=0" +
		" WHERE r.workspace_key=? AND r.field=? AND r.record_key=?"
	var projects []documentPointRecord[domain.Project]
	var sum int64
	if e.saveFence.installed && field == "documents" && len(e.base.projects) != 0 {
		projects = e.base.projects
		query += ", (" + projectVersionSumSQL + ")"
		args = append(args, e.workspace)
		dest = append(dest, &sum)
	}
	// Read linked versions with the document, without repeating its body.
	// Additional batches stay in this same repeatable snapshot.
	for {
		n := min(len(projects), recordFenceBatch)
		versions := make([]int64, n)
		query += strings.Repeat(", COALESCE((SELECT version FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=? AND deleted=0),0)", n)
		for i, p := range projects[:n] {
			args = append(args, e.workspace, p.value.ID)
			dest = append(dest, &versions[i])
		}
		if err := tx.QueryRowContext(ctx, query+from, append(args, e.workspace, field, id)...).Scan(dest...); err != nil {
			return row, err
		}
		if e.saveFence.installed && version != e.saveFence.versions[RecordKey{field, id}] {
			return row, errMutationCopyStale
		}
		if n != 0 && sum != e.saveFence.projects {
			return row, errMutationCopyStale
		}
		for i, p := range projects[:n] {
			if versions[i] <= 0 {
				return row, errMutationCopyStale
			}
			e.saveFence.versions[RecordKey{"projects", p.value.ID}] = versions[i]
		}
		projects = projects[n:]
		if len(projects) == 0 {
			break
		}
		query, args, dest = "SELECT v.version", nil, []any{&version}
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
	if !e.saveFence.installed {
		e.saveFence.versions[RecordKey{field, id}] = version
	}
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
		// Notices skip applications before checking grants. Only the editor
		// needs the full application lookup, already done by readSavePrincipal.
		member.User.App = isApplicationUserID(member.User.ID)
		if err := e.owner.reserve(ctx, uint64(len(member.User.Email)+len(member.User.DisplayName)+len(member.User.Name)+len(member.User.AvatarURL))+2048); err != nil {
			return err
		}
		data.Members = append(data.Members, member)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	teams, err := tx.QueryContext(ctx, "SELECT user_id,team_id,role FROM team_memberships WHERE workspace_id=?", data.Workspace.ID)
	if err != nil {
		return err
	}
	defer teams.Close()
	data.TeamMembers = nil
	for teams.Next() {
		var member domain.TeamMember
		if err := teams.Scan(&member.UserID, &member.TeamID, &member.Role); err != nil {
			return err
		}
		if err := e.owner.reserve(ctx, uint64(len(member.UserID)+len(member.TeamID)+len(member.Role))+256); err != nil {
			return err
		}
		data.TeamMembers = append(data.TeamMembers, member)
	}
	return teams.Err()
}

// Large inline collections stay in the root spool. Reuse scratch for the
// largest entry and retain only the same recipients as the split query.
func (e *residentDocumentEdit) readInlineSaveRecipients(ctx context.Context, stream inlineRecordStream) error {
	if len(stream.fields) == 0 {
		return nil
	}
	root := stream.root
	scratch := streamedWork{owner: root.work}
	kept := streamedWork{owner: e.owner}
	for _, field := range stream.fields {
		scan := root.scanner(root.fields[field])
		if first, err := scan.peek(); err != nil {
			return err
		} else if first == 'n' {
			continue // null
		}
		visit := func(key, part metadataCollectionRange) error {
			size := 4*uint64(key.size+part.size) + 2048
			if size > scratch.used {
				if err := scratch.charge(ctx, size-scratch.used); err != nil {
					return err
				}
			}
			row := metadataCacheRow{Field: field, Data: make([]byte, part.size)}
			if _, err := root.source.ReadAt(row.Data, part.offset); err != nil {
				return err
			}
			if field == "subscriptions" {
				var sub struct {
					ResourceType string `json:"resourceType"`
					ResourceID   string `json:"resourceId"`
				}
				if err := json.Unmarshal(row.Data, &sub); err != nil {
					return err
				}
				if sub.ResourceType != "document" || sub.ResourceID != e.base.selectedID {
					return nil
				}
			}
			work, err := metadataAggregatePayloadJSONWork(ctx, row.Data)
			if err != nil {
				return err
			}
			if err := kept.charge(ctx, work+2048+uint64(key.size)); err != nil {
				return err
			}
			shape := "array"
			if field == "notificationPreferences" {
				shape = "map"
				raw := make([]byte, key.size)
				if _, err := root.source.ReadAt(raw, key.offset); err != nil {
					return err
				}
				if err := json.Unmarshal(raw, &row.Key); err != nil {
					return err
				}
			}
			return appendResidentMetadataRow(&e.base.data, row, shape)
		}
		if field == "notificationPreferences" {
			if err := scan.object(visit, 0); err != nil {
				return err
			}
		} else if err := scan.array(func(part metadataCollectionRange) error { return visit(metadataCollectionRange{}, part) }, 0); err != nil {
			return err
		}
	}
	return nil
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
	b.data.Subscriptions = slices.DeleteFunc(b.data.Subscriptions, func(sub domain.Subscription) bool {
		return sub.ResourceType != "document" || sub.ResourceID != b.selectedID
	})
	b.subscriptions = b.data.Subscriptions
	return rows.Err()
}

const projectVersionSumSQL = "SELECT COALESCE(SUM(version),0) FROM record_versions WHERE workspace_key=? AND field='projects'"

// Project versions increase on every change, including deletion. Only
// version-zero reservations disappear. An equal sum in the same journal
// generation rules out a new reverse link without parsing project histories
// again under the document lock. A changed sum only repeats the lookup.
func (e *residentDocumentEdit) projectVersionSum(ctx context.Context, tx *sqlTx) (int64, error) {
	var sum int64
	err := tx.QueryRowContext(ctx, projectVersionSumSQL, e.workspace).Scan(&sum)
	return sum, err
}

const postgresProjectMatch = `CASE WHEN
	POSITION(convert_to($2::text,'UTF8') IN p.data)>0 OR POSITION(decode('5c','hex') IN p.data)>0
	THEN (flow_utf8(p.data)::jsonb ->> 'resources')::jsonb @> jsonb_build_array(jsonb_build_object('id',$3::text))
	ELSE FALSE END`

const postgresProjectScan = `SELECT p.record_key,NULL::int,NULL::bytea
	FROM workspace_metadata_records p WHERE p.workspace_key=$1 AND p.field='projects' AND ` + postgresProjectMatch + ` ORDER BY p.record_key`

// Imported resources can reference a document without a matching ProjectIDs
// entry. A peer adding a reverse link invalidates this document's resource
// list, an unrelated project edit does not.
func (e *residentDocumentEdit) reverseProjects(ctx context.Context, tx *sqlTx) ([]string, error) {
	id := e.base.selectedID
	// History can dwarf the resource list. Only decode a project that
	// contains the ID bytes or a JSON escape that could encode them.
	// CASE keeps the expensive predicate behind the byte test even if
	// the optimizer reorders the WHERE terms.
	var candidate, match, query string
	switch tx.dialect {
	case "mysql":
		candidate = "LOCATE(?,p.data)>0 OR LOCATE(CHAR(92),p.data)>0"
		match = "JSON_CONTAINS(" + e.store.jsonText("p.data", "resources") + ",JSON_OBJECT('id',?))"
	case "postgres":
		if tx.database == nil || tx.database.projectLinkQuery == "" {
			return e.scanPostgresProjects(ctx, tx)
		}
		query = tx.database.projectLinkQuery
	default:
		candidate = "instr(CAST(p.data AS BLOB),CAST(? AS BLOB))>0 OR instr(CAST(p.data AS BLOB),x'5c')>0"
		match = "EXISTS (SELECT 1 FROM json_each(p.data,'$.resources') r WHERE json_extract(r.value,'$.id')=?)"
	}
	if query == "" {
		query = "SELECT p.record_key FROM workspace_metadata_records p WHERE p.workspace_key=? AND p.field='projects' AND CASE WHEN " +
			candidate + " THEN " + match + " ELSE FALSE END ORDER BY p.record_key"
	}
	rows, err := tx.QueryContext(ctx, query, e.workspace, id, id)
	if err != nil {
		return nil, err
	}
	return e.readProjectLinks(ctx, tx, rows)
}

func (e *residentDocumentEdit) readProjectLinks(ctx context.Context, tx *sqlTx, rows *sql.Rows) ([]string, error) {
	id := e.base.selectedID
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var key string
		if tx.dialect == "postgres" {
			var size sql.NullInt64
			var header sql.RawBytes
			if err := rows.Scan(&key, &size, &header); err != nil {
				return nil, err
			}
			if size.Valid {
				ok, err := e.matchProjectResources(ctx, rows, key, size.Int64)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			} else if strings.IndexByte(id, 0) >= 0 {
				// textArgs strips NUL. Only a Go comparison can match this ID.
				continue
			}
		} else if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if err := e.owner.reserve(ctx, uint64(len(key))+32); err != nil {
			return nil, err
		}
		ids = append(ids, key)
	}
	return ids, rows.Err()
}

// takeSaveCopy must run right before the read of the stamp that the copy is
// compared with. Every commit in the copy is then visible to that read. Only
// the same commits add up to the same revision, even if two servers both
// computed it. A copy taken later could hold a commit that the read lacks.
func (e *residentDocumentEdit) takeSaveCopy(ctx context.Context) (*metadataLogicalSource, error) {
	// Readers can tolerate pending key activity. Saves still use SQL.
	if r := e.store.metadataResidency; r != nil {
		if r.pending(e.workspace).optional() {
			return nil, errMutationCopyStale
		}
	}
	return e.store.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), e.workspace)
}

// savedProjectIndex returns the copy's index of the projects if the copy holds
// exactly the commits that the stamp counts, and otherwise the reason. The copy
// must have been taken before the stamp was read. It never builds an index.
func savedProjectIndex(source *metadataLogicalSource, sourceErr error, stored copyStamp) (*documentProjectIndex, string) {
	if errors.Is(sourceErr, errMetadataLogicalClosed) {
		return nil, "project-index.refused"
	}
	if source == nil {
		return nil, "project-index.no-source"
	}
	if source.behind.Load() {
		return nil, "project-index.behind"
	}
	if stamp := source.Stamp(); stamp.workspaceID == "" || stamp.revision < 0 || stamp != stored {
		return nil, "project-index.other-revision"
	}
	field, _, _ := metadataLogicalField("projects")
	frame := source.fields[field]
	index := frame.documentProjectIndex()
	if index == nil {
		return nil, "project-index.no-index"
	}
	if frame.blocked || frame.unavailable || frame.generic || index.frame.source != frame.source ||
		!index.present || !index.recordIDs || len(index.rows) != len(index.projects) {
		return nil, "project-index.incomplete"
	}
	return index, ""
}

// indexedSaveProjects copies IDs from the frame of the copy that was taken
// before the transaction's first read.
// On MySQL with application capture, SQL outside Flow may go unseen until resync is scheduled.
func (e *residentDocumentEdit) indexedSaveProjects(ctx context.Context, source *metadataLogicalSource, sourceErr error) ([]string, int, string, error) {
	stamp := e.saveFence.stamp
	index, reason := savedProjectIndex(source, sourceErr, stamp)
	if index == nil {
		return nil, 0, reason, nil
	}
	// SQL preparation preserves SQLite TEXT-before-BLOB order. Copy
	// preparation compares both lists in byte order instead.
	ordinals := index.resources[e.base.selectedID]
	var records map[string]coldPublishRecord
	if !e.saveFence.installed && len(ordinals) > 1 && e.store.dialect == "sqlite" {
		state := source.fenceState.Load()
		if state == nil || state.stamp != stamp || !state.fenceableCollection("projects") || len(state.records["projects"]) != len(index.rows) {
			return nil, 0, "project-index.incomplete", nil
		}
		records = state.records["projects"]
	}
	// Ordinals are appended in collection order, including adjacent duplicates.
	var ids []string
	for i, ordinal := range ordinals {
		if i > 0 && ordinal == ordinals[i-1] {
			continue
		}
		id := index.rows[ordinal].id
		if _, ok := records[id]; records != nil && !ok {
			return nil, 0, "project-index.incomplete", nil
		}
		if err := e.owner.reserve(ctx, uint64(len(id))+32); err != nil {
			return nil, 0, "", err
		}
		ids = append(ids, strings.Clone(id))
	}
	slices.SortFunc(ids, func(a, b string) int {
		if records == nil || records[a].physical == records[b].physical {
			return strings.Compare(a, b)
		}
		if records[a].physical {
			return 1
		}
		return -1
	})
	return ids, len(index.rows), "project-index.hit", nil
}

// Bind the index to the version sum's snapshot, including a pending workspace
// repair. Compare the live row count to reject inline or partial collections.
// The caller counts an indexed answer once it has read the projects it names.
func (e *residentDocumentEdit) prepareReverseProjects(ctx context.Context, tx *sqlTx, source *metadataLogicalSource, sourceErr error) (_ []string, indexed bool, _ error) {
	mark := len(e.owner.release)
	ids, n, reason, err := e.indexedSaveProjects(ctx, source, sourceErr)
	if err != nil {
		return nil, false, err
	}
	scan := func(reason string, haveSum bool) ([]string, bool, error) {
		// The scan owns its result. Return the index copy's budget first.
		e.releaseFrom(mark)
		countSaveLookup(reason)
		if !haveSum {
			sum, err := e.projectVersionSum(ctx, tx)
			if err != nil {
				return nil, false, err
			}
			e.saveFence.projects = sum
		}
		ids, err := e.reverseProjects(ctx, tx)
		return ids, false, err
	}
	if reason != "project-index.hit" {
		return scan(reason, false)
	}
	coverage, args := recordJournalCoverageSQL(tx, e.workspace)
	id := e.saveFence.stamp.workspaceID
	pending := indexedIdentityBind(tx.dialect, "p.workspace_id", id, &args)
	journal := indexedIdentityBind(tx.dialect, "j.workspace_id", id, &args)
	queue := ""
	if tx.dialect == "mysql" {
		queue = indexedIdentityBind(tx.dialect, "q.workspace_id", id, &args)
	}
	query := "SELECT COALESCE(SUM(version),0),COUNT(CASE WHEN deleted=0 THEN 1 END),(" + coverage +
		")+CASE WHEN " + e.store.recordJournalMarkersSQL(pending, journal, queue) + " THEN 1 ELSE 0 END"
	var live, gaps int
	dest := []any{&e.saveFence.projects, &live, &gaps}
	// PostgreSQL project keys use the database's default collation.
	var ordered []byte
	if len(ids) > 1 && tx.dialect == "postgres" {
		var work uint64
		for _, id := range ids {
			work += uint64(32*len(id) + 128)
		}
		_, release, err := e.store.tryMetadataWork(ctx, int(work), true)
		if errors.Is(err, ErrMetadataWorkBudget) {
			return scan("project-index.incomplete", false)
		}
		if err != nil {
			return nil, false, err
		}
		defer release()
		raw, err := json.Marshal(ids)
		if err != nil {
			return nil, false, err
		}
		query += ", (SELECT json_agg(id ORDER BY id) FROM json_array_elements_text(CAST(? AS json)) p(id))"
		args = append(args, string(raw))
		dest = append(dest, &ordered)
	}
	query += " FROM record_versions WHERE workspace_key=? AND field='projects'"
	if err := tx.QueryRowContext(ctx, query, append(args, e.workspace)...).Scan(dest...); err != nil {
		return nil, false, err
	}
	if gaps != 0 || !e.store.RecordJournalReady() || live != n {
		return scan("project-index.incomplete", true)
	}
	if ordered != nil {
		err = json.Unmarshal(ordered, &ids)
	}
	return ids, true, err
}

// releaseFrom returns what was reserved after mark.
func (e *residentDocumentEdit) releaseFrom(mark int) {
	for _, release := range e.owner.release[mark:] {
		release()
	}
	e.owner.release = e.owner.release[:mark]
}

func (e *residentDocumentEdit) readSaveLinks(ctx context.Context, tx *sqlTx, source *metadataLogicalSource, sourceErr error) error {
	b := e.base
	ids := slices.Clone(e.profile.request.ProjectIDs)
	issues := slices.Clone(e.profile.scope.IssueIDs)
	mark, indexed := len(e.owner.release), false
	if doc, ok := b.selectedDocument(); ok {
		var err error
		e.saveFence.reverse, indexed, err = e.prepareReverseProjects(ctx, tx, source, sourceErr)
		if err != nil {
			return err
		}
		ids = append(ids, doc.ProjectIDs...)
		if e.profile.request.ReadExistingIssue && doc.IssueID != "" {
			issues = append(issues, doc.IssueID)
		}
	}
	missing, err := e.readSaveProjects(ctx, tx, ids, indexed)
	if err != nil {
		return err
	}
	if missing {
		// The index names a project by its own ID and SQL by its record key.
		// The same snapshot has no such record, so the index does not fit.
		// Forget all that it led to and search as if there was none.
		countSaveLookup("project-index.incomplete")
		e.releaseFrom(mark)
		b.projects, b.data.Projects = nil, nil
		maps.DeleteFunc(e.saveFence.versions, func(key RecordKey, _ int64) bool { return key.Kind == "projects" })
		if e.saveFence.reverse, err = e.reverseProjects(ctx, tx); err != nil {
			return err
		}
		if _, err = e.readSaveProjects(ctx, tx, ids, false); err != nil {
			return err
		}
	} else if indexed {
		countSaveLookup("project-index.hit")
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
	return nil
}

// readSaveProjects reads the named and the linked projects. With indexed it
// stops at a linked project that has no record.
func (e *residentDocumentEdit) readSaveProjects(ctx context.Context, tx *sqlTx, named []string, indexed bool) (missing bool, _ error) {
	b := e.base
	ids := slices.Concat(named, e.saveFence.reverse)
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		row, err := e.readSaveRecord(ctx, tx, "projects", id)
		if errors.Is(err, sql.ErrNoRows) {
			if indexed && slices.Contains(e.saveFence.reverse, id) {
				return true, nil
			}
			continue
		}
		if err != nil {
			return false, err
		}
		var project domain.Project
		if err := unmarshalMetadataRecord(row.Data, &project); err != nil {
			return false, err
		}
		if project.ID != id {
			return false, ErrRecordJournalCoverage
		}
		for i := range project.Resources {
			if project.Resources[i].PinnedTeamIDs == nil {
				project.Resources[i].PinnedTeamIDs = []string{}
			}
		}
		b.projects = append(b.projects, documentPointRecord[domain.Project]{row.Order, project})
		b.data.Projects = append(b.data.Projects, project)
	}
	return false, nil
}

func (e *residentDocumentEdit) editorLookups(ctx context.Context, tx *sqlTx, workspaceID, doc string) (*issueEditorLookups, error) {
	if !e.optimistic {
		return newIssueEditorLookups(ctx, &issueHotInputs{store: e.store, source: e.stored}, tx, e.workspace, workspaceID,
			domain.Issue{DocumentContent: &domain.DocumentContent{ID: doc}})
	}
	r := &issueEditorLookups{ctx: ctx, store: e.store, tx: tx, workspace: e.workspace, workspaceID: workspaceID, documentID: doc,
		liveMembers: true, localMembers: e.profile.request.LocalViewer || e.actor.ID == ""}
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
				tx, err = e.store.db.BeginTx(ctx, e.store.preparationOptions())
				if err != nil {
					return err
				}
				defer tx.Rollback()
			}
			if f.installed {
				// Rebase only on the project observed with the document.
				var version int64
				err := tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=? AND deleted=0", e.workspace, c.id).Scan(&version)
				if errors.Is(err, sql.ErrNoRows) || err == nil && version != f.versions[RecordKey{c.field, c.id}] {
					return residentFallback(residentStampMoved)
				} else if err != nil {
					return err
				}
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

type documentSaveCheck struct {
	stamp    copyStamp
	direct   int
	projects int64
}

// The document is locked. Only a changed revision needs the catalog and
// project probes. Keeping both in the stamp read leaves the two reference
// locks in their usual order without another round trip for either probe.
func (e *residentDocumentEdit) readSaveCheck(ctx context.Context, tx *sqlTx) (documentSaveCheck, error) {
	var check documentSaveCheck
	var err error
	check.stamp, err = readMetadataStampWithCoverageLocked(ctx, tx, e.workspace, "")
	if err != nil || check.stamp.workspaceID != e.saveFence.stamp.workspaceID || check.stamp.revision == e.saveFence.stamp.revision {
		return check, err
	}
	// Only a moving stamp can change resolution or the reverse project set.
	probe, args := documentIDProbe(e.workspace, e.profile.request.Ref)
	err = tx.QueryRowContext(ctx, "SELECT "+probe+",("+projectVersionSumSQL+")", append(args, e.workspace)...).Scan(&check.direct, &check.projects)
	return check, err
}

func (e *residentDocumentEdit) checkSaveFence(ctx context.Context, tx *sqlTx, check documentSaveCheck) error {
	f := e.saveFence
	if f.create == nil && check.stamp != f.stamp {
		id := e.profile.request.Ref
		if check.direct == 0 {
			var err error
			id, err = e.store.resolveDocumentSaveTarget(ctx, tx, e.workspace, id)
			if err != nil {
				return err
			}
		}
		if id != e.base.selectedID {
			return ErrConcurrentWrite
		}
		if check.projects != f.projects {
			reverse, err := e.reverseProjects(ctx, tx)
			if err != nil {
				return err
			}
			// Copy lookups compare sets in byte order across collations
			// and SQLite storage classes. SQL lookups keep database order.
			if f.installed {
				slices.Sort(reverse)
			}
			if !slices.Equal(reverse, f.reverse) {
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
	if f.installed && check.stamp == f.stamp {
		// Each change of a team's access moves the epoch that the save locks,
		// and a save of the title or the text reads no linked issue.
		return nil
	}
	var refs []RecordKey
	doc := e.data.Documents[0]
	for i, team := range e.base.data.Teams {
		if slices.Contains(doc.TeamIDs, team.ID) || slices.Contains(doc.InheritedTeamIDs, team.ID) {
			refs = append(refs, RecordKey{"teams", team.ID})
			if _, ok := e.base.data.TeamSettings[team.ID]; ok && (f.defaultSettings == nil || !f.defaultSettings[i]) {
				refs = append(refs, RecordKey{"teamSettings", team.ID})
			}
		}
	}
	if missing, err := lockReferencedRecords(ctx, tx, e.workspace, refs); err != nil {
		return err
	} else if len(missing) != 0 {
		// Inline teams have no individual rows. Their policy is covered by
		// the root journal and the epoch checked after the version locks.
		for _, key := range missing {
			if key.Kind != "teams" {
				return ErrConcurrentWrite
			}
		}
		inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, e.workspace, "teams")
		if err != nil {
			return err
		}
		if !inline {
			return ErrConcurrentWrite
		}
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

// A weak link lets an in-flight editor find the one successor of its
// original source without holding the store locks or keeping a chain alive.
type saveSummaryProof struct {
	base      copyStamp
	id, epoch string
	source    weak.Pointer[metadataLogicalSource]
}

// Called after the final stamp read, before COMMIT. The confirmed summary
// cannot contain this save. The live check after COMMIT must still agree.
func (e *residentDocumentEdit) pinSavePredecessor(c *metadataCommitStamp) {
	f := e.saveFence
	if c.ownAdvance != 1 || c.base == nil || f == nil || !f.installed || f.create != nil ||
		e.viewerChanged || e.writesPolicy || e.authzEpoch == "" || e.store.RecordJournalCapture() != RecordJournalCaptureTriggers ||
		e.owner == nil || e.owner.source == nil || f.stamp != *c.base || f.stamp.revision < 0 || c.value.workspaceID != f.stamp.workspaceID ||
		c.value.revision != f.stamp.revision+2 || e.owner.source.behind.Load() || e.owner.source.Stamp() != f.stamp {
		return
	}
	if _, marked := e.store.metadataResidency.unpublished.Load(e.workspace); marked {
		return
	}
	proof := e.owner.source.nextSummary.Load()
	if proof == nil || proof.base != f.stamp || proof.epoch != e.authzEpoch || proof.id == "" ||
		slices.Contains(f.reverse, proof.id) || len(e.base.documents) != 1 || slices.Contains(e.base.documents[0].value.ProjectIDs, proof.id) ||
		len(e.data.Documents) != 1 || slices.Contains(e.data.Documents[0].ProjectIDs, proof.id) ||
		slices.Contains(e.profile.request.ProjectIDs, proof.id) {
		return
	}
	key := RecordKey{"projects", proof.id}
	if _, fenced := f.versions[key]; fenced || e.changesKey(key) {
		return
	}
	prev := c.value
	prev.revision--
	source := proof.source.Value()
	if source != nil && source.committedStamp() == prev && source.certifiesSplitSave(prev) && source.Retain() == nil {
		c.predecessor = source
	}
}

func (e *residentDocumentEdit) commitEditorSave(ctx context.Context, tx *sqlTx, base copyStamp, outcome *residentWriteOutcome) error {
	capture := tx.captureMetadataCommitStampFrom(e.workspace, base)
	capture.recordFenced = true
	capture.editor = e
	defer func() {
		capture.editor = nil
		if capture.predecessor != nil {
			capture.predecessor.Release()
			capture.predecessor = nil
		}
	}()
	if !e.profile.request.CopyFollowed {
		capture.saveCatchUp = e.store
	}
	tx.checkEditorDeadline = func() error {
		if err := checkDocumentDeadline(e.deadline); err != nil {
			return err
		}
		if authority := writeAuthorityFrom(ctx); authority != nil {
			return checkDocumentDeadline(authority.deadline)
		}
		return nil
	}
	defer func() { tx.checkEditorDeadline = nil }()
	err := tx.commitChecked(func() error {
		outcome.written = true
		if capture.predecessor != nil && !capture.behind {
			tx.checkCommittedMetadata(e.workspace, capture)
		}
		if lost := e.installSave(ctx, capture); lost != "" && !e.profile.request.CopyFollowed && e.store.installedLacksSave(ctx, e.workspace, capture) {
			countSaveLookup("save-unpublished." + lost)
			e.store.markSaveUnpublished(e.workspace, "", false)
		}
		return nil
	}, tx.checkEditorDeadline)
	if err != nil && tx.commitStarted && !e.profile.request.CopyFollowed {
		// The database did not answer. The save may be stored.
		countSaveLookup("save-unpublished.no-answer")
	}
	traceMark(ctx, "commit")
	return err
}

// Build the overlay after commit, outside all locks. Losing the race to a
// peer or running out of framing work cannot undo an acknowledged edit.
func (e *residentDocumentEdit) installSave(ctx context.Context, capture *metadataCommitStamp) (lost string) {
	s := e.store
	final, ready := capture.result()
	if !ready || ctx.Err() != nil {
		return "unknown"
	}
	source := capture.predecessor
	if capture.behind || capture.ownAdvance != 1 || capture.missedPeer && (source == nil || !capture.confirmed) {
		return "peer-commit"
	}
	expected := *capture.base
	if source == nil {
		var err error
		source, err = s.retainMetadataLogicalSource(ctx, e.workspace)
		if err != nil {
			return "not-installed"
		}
		defer source.Release()
	} else {
		expected = final
		expected.revision--
	}
	if source.behind.Load() || source.Stamp() != expected {
		return "other-revision"
	}
	if !capture.verified(s, e.workspace) && !s.committedStampCurrent(ctx, e.workspace, final) {
		return "stamp"
	}
	candidate, err := e.saveCandidate(ctx, source)
	if err != nil || candidate == nil {
		slog.WarnContext(ctx, "document save candidate failed", "workspace", e.workspace, "error", saveCandidateCause(err))
		return "candidate"
	}
	// The exact successor changed existing records only. Leave creation
	// and any viewer rewrite to a new root read.
	if e.saveFence.create == nil && !e.viewerChanged && source.certifiesSplitSave(expected) {
		candidate.splitSave = final
	}
	e.keepSaveIndexes(ctx, source, candidate)
	if candidate.setPublicationStamp(final, final, false, capture.confirmed) != nil || !s.writeMu.TryLock() {
		candidate.Release()
		return "lock"
	}
	retired := s.swapLogicalCandidate(e.workspace, candidate, source, nil, swapExact, true)
	s.writeMu.Unlock()
	if retired != nil {
		retired.Release()
	}
	if retired == candidate {
		return "displaced"
	}
	return ""
}

// Codec errors and their wrappers can quote document values. Only report
// system error messages, known store causes and static error types.
func saveCandidateCause(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	if reason := boundedAdmissionReason(err); reason != "error" {
		return reason
	}
	for _, cause := range []error{errMetadataLogicalClosed, ErrMetadataRecordQuery, io.ErrShortWrite, io.ErrUnexpectedEOF, io.EOF} {
		if errors.Is(err, cause) {
			return cause.Error()
		}
	}
	return fmt.Sprintf("%T", err)
}

// installedLacksSave reports whether the copy installed now may miss the save.
// It runs after the commit, and only if the save could not install its own copy.
func (s *SQLiteStore) installedLacksSave(ctx context.Context, workspace string, capture *metadataCommitStamp) bool {
	final, ready := capture.result()
	if s.dialect != "sqlite" && !capture.confirmed {
		// Other commits can have reached the save's revision while it was still
		// open, so a copy at that revision may lack it. A stamp read now counts it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		var err error
		final, err = readMetadataStamp(ctx, s.db, workspace)
		ready = err == nil
	}
	s.metadataResidency.mu.Lock()
	defer s.metadataResidency.mu.Unlock()
	source := s.metadataResidency.logical[workspace]
	if !ready || source == nil || source.behind.Load() {
		return true
	}
	stamp := source.Stamp()
	return stamp.workspaceID != final.workspaceID || stamp.revision < final.revision
}

// The candidate's changed collections start without lookup indexes. Derive
// them from the ones of the source it was built from, or the next save has to
// read every header again. A failure only leaves that work to the next save.
func (e *residentDocumentEdit) keepSaveIndexes(ctx context.Context, source, candidate *metadataLogicalSource) {
	field, _, _ := metadataLogicalField("projects")
	if prior := source.fields[field].documentProjectIndex(); prior != nil {
		// Copied rows are recognized by the origin of their frame. The
		// changed ones are read from the candidate itself.
		_, _ = buildDocumentProjectIndex(ctx, candidate, prior, nil, false)
	}
	field, _, _ = metadataLogicalField("documents")
	prior := source.fields[field].documentPointIndex()
	if prior == nil || e.saveFence.create != nil {
		// A new document moves the ordinals of all others.
		return
	}
	var changes []residentRecordChange
	for _, change := range e.changes {
		if change.field != "documents" {
			continue
		}
		// Saves name their rows by record key only.
		ordinals := prior.byID[change.id]
		if len(ordinals) != 1 {
			return
		}
		change.ordinal = ordinals[0]
		changes = append(changes, change)
	}
	_, _ = buildDocumentPointIndex(ctx, candidate.fields[field], prior, changes)
}

func (e *residentDocumentEdit) saveCandidate(ctx context.Context, source *metadataLogicalSource) (*metadataLogicalSource, error) {
	return source.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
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
			patches := map[int]map[string]reflect.Value{}
			for _, change := range e.changes {
				if change.field != name {
					continue
				}
				index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
				if err != nil || index == nil || len(index.projects[change.id]) != 1 {
					return nil, false, ErrBoundedMetadataCoverage
				}
				patches[index.projects[change.id][0]] = map[string]reflect.Value{"Resources": reflect.ValueOf(change.after.(domain.Project).Resources)}
			}
			if len(patches) > 0 {
				return portfolioCollection{base: original, fields: patches}, true, nil
			}
		}
		return metadataAggregateStoredNode{value: original}, false, nil
	})
}
