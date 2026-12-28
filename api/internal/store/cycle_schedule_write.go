package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type scopedImageWriteKind uint8

const (
	scopedImageDocumentUpdate scopedImageWriteKind = iota + 1
	scopedImageCycleSchedule
	scopedImageAdvancedSchedule
	scopedImageAgentReply
	scopedImageCommentActionResolve
	scopedImageRecurringOccurrence
	scopedImagePortfolioProject
	scopedImagePortfolioDocument
	scopedImageIssueDelete
)

// Only the closed declarations above enter this executor. Each owns its
// literal resolver and native occurrence overlay. Profiles that create issues
// (comment-action resolution, recurring occurrences) do it through the one
// scopedImageIssueFamily path: their family and the issue sequence resolve
// inside the transaction, and new rows are persisted with CreateIssues.
type scopedImageWriteProfile interface {
	kind() scopedImageWriteKind
	resolve(context.Context, *ResourceRead, *metadataLogicalSource) (MutationScope, error)
	inputs(context.Context, *ResourceRead, *metadataLogicalSource) (domain.Bootstrap, error)
	validate(domain.Bootstrap, domain.Bootstrap) error
	image(context.Context, *ResourceRead, *metadataLogicalSource, domain.Bootstrap, domain.Bootstrap) (*metadataLogicalSource, error)
	extraFields() []string
	reserveCallback(context.Context, *ResourceRead, domain.Bootstrap, any) error
}

// scopedImageIssueFamily is a profile whose declared scope also loads the
// status-automation family and may create issues. issueFamily runs inside the
// record transaction, after the direct IDs resolve and before any record
// loads, and returns every issue ID to load.
type scopedImageIssueFamily interface {
	issueFamily(ctx context.Context, tx *sqlTx, workspace string, owner *ResourceRead, rows *issueMutationRows, source *metadataLogicalSource, scope MutationScope, ids []string) ([]string, error)
	lockSequence(context.Context, *sqlTx, string, *ResourceRead, *metadataLogicalSource, []string, map[string]storedIssueRecord) error
}

// scopedImageDerivedAggregate is a profile whose callback derives its own
// aggregate (MutateWorkspaceWithAggregate callers, such as a created issue);
// every other profile must return the declared mutation aggregate.
type scopedImageDerivedAggregate interface {
	validateAggregate(before, after domain.Bootstrap, aggregate string) error
}

// scopedImagePointFields declares arrays eligible for point planning.
// A field can change rows in place or drop rows without editing survivors.
type scopedImagePointFields interface {
	pointFields() []string
}

// scopedImageFullInputs is a profile told that the over-limit full image
// writer, not the scoped transaction, prepares its inputs.
type scopedImageFullInputs interface {
	beginFull()
}

func scopedImageCheckAggregate(ctx context.Context, profile scopedImageWriteProfile, before, after domain.Bootstrap, aggregate string) error {
	if derived, ok := profile.(scopedImageDerivedAggregate); ok {
		return derived.validateAggregate(before, after, aggregate)
	}
	if aggregate != mutationAggregateID(ctx) {
		return ErrBoundedMetadataCoverage
	}
	return nil
}

type scopedImageAttempt struct {
	owner   *ResourceRead
	rows    *issueMutationRows
	content *issueChildContentRows
	lookups *issueEditorLookups
	data    domain.Bootstrap
	before  domain.Bootstrap
	once    sync.Once
}

func (r *scopedImageAttempt) Close() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		r.data, r.before = domain.Bootstrap{}, domain.Bootstrap{}
		if r.lookups != nil {
			r.lookups.close()
		}
		if r.content != nil {
			r.content.Close()
		}
		if r.rows != nil {
			r.rows.Close()
		}
		r.owner.Close()
	})
}

func (r *scopedImageAttempt) value(ctx context.Context, node metadataLogicalNode) (reflect.Value, error) {
	return cycleScheduleNativeValue(ctx, r.owner, node)
}

func scopedImageVisit(ctx context.Context, source *metadataLogicalSource, name string, visit func(int, metadataLogicalNode) error) error {
	index, _, ok := metadataLogicalField(name)
	if !ok || source == nil {
		return ErrMetadataRecordQuery
	}
	return source.fields[index].Children(ctx, func(ordinal reflect.Value, node metadataLogicalNode) error {
		return visit(int(ordinal.Int()), node)
	})
}

func scopedImageRestoreMetadata(ctx context.Context, source, stored *metadataLogicalSource) (*metadataLogicalSource, error) {
	return source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		switch name {
		case "viewerRole", "members", "teamMembers":
			index, _, _ := metadataLogicalField(name)
			return metadataAggregateStoredNode{value: stored.fields[index]}, true, nil
		}
		return metadataAggregateStoredNode{value: node}, false, nil
	})
}

// Compression receives complete native reference records. A profile's narrow
// callback headers must never become replacement canonical references.
func (r *scopedImageAttempt) persistenceInputs(ctx context.Context, source *metadataLogicalSource) (domain.Bootstrap, error) {
	data := r.data
	for _, name := range []string{"users", "teams", "states", "labels", "viewerRole", "members", "teamMembers"} {
		index, _, _ := metadataLogicalField(name)
		value, err := r.value(ctx, source.fields[index])
		if err != nil {
			return data, err
		}
		reflect.ValueOf(&data).Elem().Field(index).Set(value)
	}
	data.ViewerTeamIDs = nil
	data.Projects = nil
	index, _, _ := metadataLogicalField("projects")
	absent, err := source.fields[index].isNil(ctx)
	if err != nil {
		return data, err
	}
	if !absent {
		data.Projects = []domain.Project{}
	}
	// Issue record comparison resolves project display fields in both images.
	projectIDs := make(map[string]bool)
	for _, issues := range [][]domain.Issue{r.before.Issues, data.Issues} {
		for _, issue := range issues {
			if issue.Project != nil {
				projectIDs[issue.Project.ID] = true
			}
		}
	}
	err = source.fields[index].visitProjectIDs(ctx, projectIDs, func(_ int, node metadataLogicalNode) error {
		if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.Project]().Size())*2+64); err != nil {
			return err
		}
		value, err := cycleScheduleProjectNode(ctx, r.owner, node, "ID", "Name", "Icon", "Color")
		if err == nil {
			data.Projects = append(data.Projects, value.Interface().(domain.Project))
		}
		return err
	})
	return data, err
}

func (s *SQLiteStore) scopedImageIssueIDs(ctx context.Context, tx *sqlTx, workspace string, scope MutationScope, owner *ResourceRead, rollover bool) ([]string, error) {
	checked := scope
	checked.IssueIDs, checked.Resources, checked.IssueColumns, checked.Retires = nil, nil, nil, nil
	if !reflect.DeepEqual(checked, MutationScope{}) {
		return nil, ErrBoundedMetadataCoverage
	}
	if len(scope.IssueIDs) > maxScopedIssues {
		return nil, errScopeTooLarge
	}
	if err := owner.reserve(ctx, uint64(len(scope.IssueIDs))*256+64<<10); err != nil {
		return nil, err
	}
	if err := lockScopeRows(ctx, tx, workspace, scope.Retires, rollover); err != nil {
		return nil, err
	}
	direct := slices.Clone(scope.IssueIDs)
	selected := []string{}
	for _, column := range scope.IssueColumns {
		if column.Column != "cycle_id" {
			return nil, ErrBoundedMetadataCoverage
		}
		if uint64(len(column.Values)) > (uint64(metadataWorkBytes())-4096)/64 {
			return nil, ErrMetadataWorkBudget
		}
		if err := owner.reserve(ctx, uint64(len(column.Values))*64+4096); err != nil {
			return nil, err
		}
		values := slices.DeleteFunc(slices.Clone(column.Values), func(value string) bool { return value == "" })
		for start := 0; start < len(values); start += 500 {
			where, args := bindList(column.Column, values[start:min(start+500, len(values))])
			from := " FROM issue_records WHERE workspace_key=? AND " + where
			args = append([]any{workspace}, args...)
			var count, size int64
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM("+owner.byteLength("id")+"),0)"+from, args...).Scan(&count, &size); err != nil {
				return nil, err
			}
			if count < 0 || size < 0 {
				return nil, ErrMetadataRecordQuery
			}
			if count > int64(maxScopedIssues-len(selected)) {
				return nil, errScopeTooLarge
			}
			if uint64(size) > (uint64(metadataWorkBytes())-(64<<10)-uint64(count)*512)/8 {
				return nil, ErrMetadataWorkBudget
			}
			if err := owner.reserve(ctx, uint64(size)*8+uint64(count)*512+64<<10); err != nil {
				return nil, err
			}
			rows, err := tx.QueryContext(ctx, "SELECT id"+from, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return nil, err
				}
				selected = append(selected, id)
				if len(selected) > maxScopedIssues {
					rows.Close()
					return nil, errScopeTooLarge
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return nil, err
			}
		}
	}
	ids := append(direct, selected...)
	if len(ids) > maxScopedIssues {
		return nil, errScopeTooLarge
	}
	return ids, nil
}

func scopedImageEditorDocument(profile scopedImageWriteProfile, data domain.Bootstrap) string {
	if document, ok := profile.(interface{ editorDocument(domain.Bootstrap) string }); ok {
		return document.editorDocument(data)
	}
	return ""
}

func (r *scopedImageAttempt) issueRecords(ctx context.Context, ids []string, lock bool) (map[string]storedIssueRecord, error) {
	if err := r.owner.reserve(ctx, uint64(len(ids))*256+64<<10); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(ids))
	pending := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			pending = append(pending, id)
		}
	}
	if lock && len(pending) > 1000 {
		slices.Sort(pending)
	}
	records := map[string]storedIssueRecord{}
	for start := 0; start < len(pending); start += 1000 {
		batch, err := r.rows.load(ctx, pending[start:min(start+1000, len(pending))], lock)
		if err != nil {
			return nil, err
		}
		if len(pending) <= 1000 {
			records = batch
			break
		}
		unit := uint64(reflect.TypeFor[storedIssueRecord]().Size())*2 + 512
		if uint64(len(batch)) > (uint64(metadataWorkBytes())-(64<<10))/unit {
			return nil, ErrMetadataWorkBudget
		}
		if err := r.owner.reserve(ctx, uint64(len(batch))*unit+64<<10); err != nil {
			return nil, err
		}
		for id, record := range batch {
			records[id] = record
		}
	}
	if len(pending) > 1000 {
		r.owner.mu.Lock()
		r.owner.release = append(r.owner.release, func() { clear(records) })
		r.owner.mu.Unlock()
	}
	// Order, two issue slices and the callback's lookup maps precede its
	// independently admitted deep baseline clone.
	unit := uint64(reflect.TypeFor[domain.Issue]().Size())*8 + 2048
	if uint64(len(records)) > (uint64(metadataWorkBytes())-(64<<10))/unit {
		return nil, ErrMetadataWorkBudget
	}
	if err := r.owner.reserve(ctx, uint64(len(records))*unit+64<<10); err != nil {
		return nil, err
	}
	return records, nil
}

const portfolioDocumentWriteAttempts = 8

func (s *SQLiteStore) mutateBoundedScopedImage(ctx context.Context, workspace, eventType string, payload any, profile scopedImageWriteProfile, mutate func(*domain.Bootstrap) (string, error)) error {
	if s == nil || !s.BoundedMetadataEnabled() || profile == nil || mutate == nil || !metadataOutputOwnerPresent(ctx) ||
		(profile.kind() != scopedImageDocumentUpdate && profile.kind() != scopedImageCycleSchedule && profile.kind() != scopedImageAdvancedSchedule &&
			profile.kind() != scopedImageAgentReply && profile.kind() != scopedImageCommentActionResolve && profile.kind() != scopedImageRecurringOccurrence &&
			profile.kind() != scopedImagePortfolioProject && profile.kind() != scopedImagePortfolioDocument &&
			profile.kind() != scopedImageIssueDelete) ||
		UsesIssueRecordMutations(ctx) || issueRenumbering(ctx) {
		return ErrBoundedMetadataCoverage
	}
	deletion, deleting := profile.(*issueDeleteImage)
	deleteMutation := deleting || eventType == "document.deleted"
	sessionDelete := deleting && deletion.session != nil
	simpleDelete := sessionDelete && deletion.session.rowTrashAt.workspaceID != ""
	// The coordinator serializes link writers for both deletion paths.
	// Without it, keep the process lock through the transaction.
	optimisticDelete := deleting && s.coordinator != nil
	portfolioDocument, pointDocument := profile.(*portfolioDocumentImage)
	pointDocument = pointDocument && s.SmallRecordWritesEnabled()
	if pointDocument {
		portfolioDocument.point = true
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	ctx = withIssueRecordWriteAdmission(ctx, s)
	ctx, finishTimestamps, err := s.startMetadataTimestampInputs(ctx)
	if err != nil {
		return err
	}
	defer finishTimestamps()
	webhookEnabled := false
	document, updatingDocument := profile.(*documentUpdateImageProfile)
	if s.webhookConfigured() && !deleting && !(updatingDocument && document.request.EditorSave && s.DocumentPointSaveEnabled()) {
		webhookEnabled, err = s.boundedLegacyWebhookNeeded(ctx, workspace)
		if err != nil {
			return err
		}
	}
	if fold := checkpointDocumentWrite(ctx); fold != nil && webhookEnabled {
		if fold.options.Streams != nil {
			return ErrDocumentCheckpointNeedsBody
		}
		fold.fullPreimage = true
	}
	var committed domain.DomainEvent
	var realtime json.RawMessage
	var changedIssues []string
	written := false
	// One point declaration for every attempt (legacy_metadata_point_rows.go).
	var pointRequest *legacyMetadataPointRequest
	if point, ok := profile.(scopedImagePointFields); ok {
		pointRequest = newLegacyMetadataPointRequest(point.pointFields())
	}
	exactDelete := false
	apply := func(ctx context.Context) (err error) {
		if !pointDocument && !optimisticDelete {
			if err := s.writeMu.LockContext(ctx); err != nil {
				return err
			}
			defer s.writeMu.Unlock()
			traceLocked(ctx)
			defer traceUnlocked(ctx)
		}
		traceStart(ctx, "scoped")
		if !pointDocument && s.needsWriterRefresh(workspace) {
			if err := s.checkResidentMutationCopy(ctx, workspace); err != nil {
				return err
			}
		}
		if _, found := s.storedWorkspace(workspace); !found {
			return fmt.Errorf("workspace %q: not found", workspace)
		}
		unbind, err := s.bindMetadataTimestampInputs(ctx)
		if err != nil {
			return err
		}
		defer unbind()
		attempt := &scopedImageAttempt{owner: &ResourceRead{store: s}}
		transferred := false
		defer func() {
			// The next attempt must not wait for room this lost one still holds.
			if !transferred || !written && (deleting || errors.Is(err, ErrConcurrentWrite) || databaseDeadlock(err) || sqliteBusy(err) || MetadataWorkContended(err)) {
				attempt.Close()
			}
		}()
		if err := attempt.owner.reserve(ctx, 128<<10); err != nil {
			return err
		}
		stored, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		attempt.owner.source = stored
		installed := stored
		var deleteFence *documentDeleteFence
		var restoreFence *documentRestoreFence
		attemptWebhook := webhookEnabled
		if pointDocument && portfolioDocument.create == nil && !exactDelete {
			if portfolioDocument.restore != nil {
				restoreFence, err = s.beginDocumentRestore(ctx, attempt.owner, workspace, portfolioDocument)
				if restoreFence != nil {
					deleteFence = restoreFence.entry
				}
			} else {
				deleteFence, err = s.beginDocumentDelete(ctx, attempt.owner, workspace, portfolioDocument)
			}
			if err != nil {
				return err
			}
			if deleteFence != nil {
				stored = deleteFence.source
				defer stored.Release()
				attemptWebhook = deleteFence.webhook
			}
		}
		var cloned *metadataLogicalSource
		if pointDocument && portfolioDocument.standaloneCreate() {
			cloned, err = cloneStandaloneDocumentCreateSource(ctx, stored)
		} else {
			var current *metadataLogicalSource
			current, err = metadataLogicalInstalledCandidate(ctx, stored)
			if err != nil {
				return err
			}
			defer current.Release()
			cloned, err = cloneMetadataLogicalSnapshot(ctx, current)
		}
		if err != nil {
			return err
		}
		defer cloned.Release()
		var scope MutationScope
		// The restore already resolved the entry in its private snapshot.
		if restoreFence == nil {
			scope, err = profile.resolve(ctx, attempt.owner, cloned)
		}
		if err != nil {
			if portfolioDocument != nil && portfolioDocument.restore != nil && errors.Is(err, sql.ErrNoRows) {
				// A peer may have just committed the trash entry. Check the
				// source used for selection before returning a missing entry.
				stamp, stampErr := readMetadataStamp(ctx, s.db, workspace)
				if stampErr != nil {
					return PreWriteDatabaseError(stampErr)
				}
				if stored.Stamp() != stamp || stored.behind.Load() {
					return errMutationCopyStale
				}
			}
			return err
		}
		family, familyScope := profile.(scopedImageIssueFamily)
		if scope.Resolve != nil || scope.Expand != nil || (scope.StatusAutomation || scope.CreateIssues) && !familyScope {
			return ErrBoundedMetadataCoverage
		}
		createIssues := familyScope && scope.CreateIssues
		if scope.AllIssues {
			return errScopeTooLarge
		}
		workspaceField, _, _ := metadataLogicalField("workspace")
		workspaceValue, err := attempt.value(ctx, cloned.fields[workspaceField])
		if err != nil {
			return err
		}
		attempt.data.Workspace = workspaceValue.Interface().(domain.Workspace)
		actor, hasActor := actorFromContext(ctx)
		actor = mutationInputActor(actor)
		var role string
		var teams []string
		applyRole := false
		if hasActor && !deleting && !pointDocument {
			role, teams, applyRole, err = s.boundedLegacyActorDirectory(ctx, attempt.data.Workspace.ID, actor.ID, attempt.owner)
			if err != nil {
				return err
			}
		}
		options := s.recordTxOptions()
		if deleteFence != nil && deleteFence.standalone {
			// Callback lookups use this snapshot. Release it before the journal write.
			options = sqlitePreparation
		}
		tx, err := s.db.BeginTx(ctx, options)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if deleting && tx.dialect == "sqlite" {
			// Reserve the writer before the first session or coverage read
			// when repeating a deletion after a snapshot promotion conflict.
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := tx.reserveInboxRetry(ctx); err != nil {
				return err
			}
		}
		if deleting && !sessionDelete {
			if err := tx.lockIssueFamilySession(ctx, workspace, attempt.data.Workspace.ID); err != nil {
				return err
			}
		}
		if tx.dialect == "sqlite" && (sessionDelete && (simpleDelete || !optimisticDelete) ||
			pointDocument && portfolioDocument.create == nil && deleteFence == nil) {
			if err := tx.beginRecordJournal(ctx); err != nil {
				return err
			}
		}
		coveredDelete := deleteFence != nil && tx.dialect == "sqlite" && s.metadataResidency.requireCoverage
		if s.metadataResidency.requireCoverage && !coveredDelete {
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				return err
			}
		}
		var baseStamp copyStamp
		var inlineTrash int
		if simpleDelete && deletion.session.rowTrashAt != stored.Stamp() {
			// A full write can move trash inline. Recheck its marker in the
			// same read that certifies the selected metadata revision.
			shape := s.jsonText("data", metadataCollectionsKey+".trash")
			err = tx.QueryRowContext(ctx, "SELECT "+metadataStampColumns+",CASE WHEN "+shape+"='array' THEN 0 ELSE 1 END FROM workspace_states WHERE workspace_key=?",
				workspace, cacheKindMetadata, workspace).Scan(&baseStamp.workspaceID, &baseStamp.revision, &inlineTrash)
		} else if coveredDelete {
			baseStamp, err = tx.snapshotRecordBase(ctx, workspace)
		} else {
			baseStamp, err = readMetadataStamp(ctx, tx, workspace)
		}
		if err != nil {
			return err
		}
		if baseStamp.workspaceID != attempt.data.Workspace.ID {
			return ErrResourceAccessChanged
		}
		if !pointDocument && (stored.Stamp() != baseStamp || stored.behind.Load()) {
			return errMutationCopyStale
		}
		if inlineTrash != 0 {
			return errIssueDeleteComplex
		}
		var point *smallRecordAttempt
		var authzEpoch sql.NullInt64
		var createFence *documentCreateFence
		if pointDocument {
			if deleteFence != nil {
				baseStamp = deleteFence.stamp
			}
			point = newSmallRecordAttempt(s, tx, attempt.owner, workspace, baseStamp, stored)
			if portfolioDocument.standaloneCreate() && !validatesDocumentSubscribers(ctx) {
				createFence, err = point.beginDocumentCreateFence(ctx)
				if err != nil {
					return err
				}
			}
			if createFence == nil && deleteFence == nil && (stored.Stamp() != baseStamp || stored.behind.Load()) {
				return errMutationCopyStale
			}
			if deleteFence != nil {
				authzEpoch = deleteFence.epoch
			} else if authzEpoch, err = point.authorizationEpoch(ctx, ""); err != nil {
				return err
			}
		}
		if deleting && hasActor {
			role, err = deletion.actorRole(ctx, tx, baseStamp.workspaceID, actor.ID)
			if err != nil {
				return err
			}
			applyRole = true
		}
		var deleteExpires time.Time
		if sessionDelete {
			point = newSmallRecordAttempt(s, tx, attempt.owner, workspace, baseStamp, stored)
			deleteExpires, err = deletion.session.verifySession(ctx, point, role)
			if err != nil {
				return err
			}
		}
		// A family profile resolves its status-automation and created issues itself (below); the direct
		// selection sees only the declared issues.
		direct := scope
		if familyScope {
			direct.StatusAutomation, direct.CreateIssues = false, false
		}
		var ids []string
		if deleting {
			// The delete profile loads the family under the same transaction.
		} else if selector, ok := profile.(interface {
			selectIssueIDs(context.Context, *sqlTx, string, MutationScope, *ResourceRead) ([]string, error)
		}); ok {
			ids, err = selector.selectIssueIDs(ctx, tx, workspace, direct, attempt.owner)
		} else {
			ids, err = s.scopedImageIssueIDs(ctx, tx, workspace, direct, attempt.owner, profile.kind() == scopedImageCycleSchedule)
		}
		if err != nil {
			return err
		}
		attempt.rows = s.newIssueMutationRows(tx, workspace)
		if familyScope {
			// The profile's own in-transaction family,
			// resolved exactly where the scoped writer resolves them.
			if ids, err = family.issueFamily(ctx, tx, workspace, attempt.owner, attempt.rows, cloned, scope, ids); err != nil {
				return err
			}
		}
		var records map[string]storedIssueRecord
		if deleting {
			records, err = deletion.loadRecords(ctx, attempt, tx, workspace, direct, cloned, simpleDelete)
		} else {
			records, err = attempt.issueRecords(ctx, ids, true)
		}
		if err != nil {
			return err
		}
		if familyScope {
			if err := family.lockSequence(ctx, tx, workspace, attempt.owner, cloned, ids, records); err != nil {
				return err
			}
		}
		if filter, ok := profile.(interface {
			filterIssueRecords(MutationScope, map[string]storedIssueRecord)
		}); ok {
			filter.filterIssueRecords(scope, records)
		}
		order := sortedKeys(records)
		if !deleting {
			sort.SliceStable(order, func(i, j int) bool { return records[order[i]].order < records[order[j]].order })
		}
		loaded, rawBefore := map[string]domain.Issue{}, map[string][]byte{}
		loadedSlice := make([]domain.Issue, 0, len(order))
		attempt.data.Issues = []domain.Issue{}
		for _, id := range order {
			record := records[id]
			loaded[id], rawBefore[id] = record.issue, record.raw
			loadedSlice = append(loadedSlice, record.issue)
			attempt.data.Issues = append(attempt.data.Issues, record.issue)
		}
		keys := scopedResourceKeys(scope.Resources, loaded)
		if deleting {
			keys, tx.deletedParents = sortedKeys(deletion.deleting), deletion.deleting
		}
		attempt.content = s.newIssueChildContentRows(tx, workspace)
		tx.beginIssueInbox()
		content, err := attempt.content.loadMutationScope(ctx, keys)
		if err != nil {
			return err
		}
		attempt.data.Comments, attempt.data.Activities = content.Comments, content.Activities
		attempt.data.Notifications, attempt.data.NotificationDeliveries = content.Notifications, content.NotificationDeliveries
		oldDeliveries := map[string]bool{}
		for _, delivery := range attempt.data.NotificationDeliveries {
			oldDeliveries[delivery.ID] = true
		}
		beforeImage, err := boundedDiscussionEventSource(ctx, cloned, attempt.data)
		if err != nil {
			return err
		}
		defer beforeImage.Release()
		if deleting {
			// The framed preimage now owns independent copies of the content.
			attempt.content.Close()
		}
		prepared := beforeImage
		if !pointDocument {
			display, err := s.refreshLegacyDisplayImage(ctx, beforeImage)
			if err != nil {
				return err
			}
			defer display.Release()
			prepared = display
		}
		if !deleting && !pointDocument {
			var actorPointer *domain.User
			if hasActor {
				actorPointer = &actor
			}
			actorImage, err := s.prepareLegacyActorImage(ctx, prepared, actorPointer)
			if err != nil {
				return err
			}
			defer actorImage.Close()
			prepared = actorImage.Source()
		}
		// Re-select complete values after both literal display passes.
		attempt.data, err = profile.inputs(ctx, attempt.owner, prepared)
		if err != nil {
			return err
		}
		if createFence != nil {
			if err := createFence.inputs(ctx, point, &attempt.data); err != nil {
				return err
			}
		}
		if pointDocument {
			// A project can still reference a document whose trash entry
			// names no projects. Only the exact writer persists those links.
			if restoreFence != nil && len(attempt.data.Projects) != 0 ||
				deleteFence != nil && restoreFence == nil && !deleteFence.standaloneDocument(attempt.data) {
				exactDelete = true
				return errMutationCopyStale
			}
			if (createFence != nil || deleteFence != nil) && hasActor {
				// Hold no membership lock while the callback runs. The
				// epoch locks and a final membership check close the race.
				if err := point.readDocumentActor(ctx, &attempt.data, actor, nil); err != nil {
					return err
				}
			} else if err := portfolioDocument.pointInputs(ctx, point, &attempt.data); err != nil {
				return err
			}
			if createFence == nil && deleteFence == nil {
				// The linked document writer owns the selected project resources.
				// Take their rows after documents and before trash and policy.
				if portfolioDocument.restore == nil && portfolioDocument.create == nil && portfolioDocument.documentOrdinal >= 0 {
					if err := point.lockArrayRecord(ctx, "documents", portfolioDocument.documentID); err != nil {
						return err
					}
				}
				if tx.dialect != "sqlite" && len(attempt.data.Projects) != 0 {
					keys := make([]RecordKey, 0, len(attempt.data.Projects))
					for _, project := range attempt.data.Projects {
						keys = append(keys, RecordKey{"projects", project.ID})
					}
					if _, err := lockRecordRows(ctx, tx, workspace, keys, true); err != nil {
						return err
					}
				}
				if portfolioDocument.restore != nil {
					// Inline trash is checked by the conditional image write.
					if err := point.lockArrayRecord(ctx, "trash", portfolioDocument.ref); err != nil && !errors.Is(err, ErrMetadataFieldInline) {
						return err
					}
				}
			}
		}
		for _, name := range []string{"issues", "comments", "activities", "notifications", "notificationDeliveries"} {
			index, _, _ := metadataLogicalField(name)
			if deleting && len(keys) > 1 && (name == "issues" || name == "comments" || name == "activities") {
				// Discovery covers the containers. Decode one issue or discussion
				// at a time and keep only its native storage charged.
				parts := &bootstrapBodyProjection{owner: attempt.owner}
				attempt.owner.release = append(attempt.owner.release, parts.releaseLeases)
				out := reflect.ValueOf(&attempt.data).Elem().Field(index)
				if name == "issues" {
					out.Set(reflect.MakeSlice(out.Type(), len(order), len(order)))
				} else {
					out.Set(reflect.MakeMapWithSize(out.Type(), len(keys)))
				}
				if err := prepared.fields[index].Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
					value, err := parts.decode(ctx, node)
					if err != nil {
						return err
					}
					if name == "issues" {
						out.Index(int(key.Int())).Set(value)
					} else {
						out.SetMapIndex(key, value)
					}
					return nil
				}); err != nil {
					return err
				}
				continue
			}
			value, err := attempt.value(ctx, prepared.fields[index])
			if err != nil {
				return err
			}
			reflect.ValueOf(&attempt.data).Elem().Field(index).Set(value)
		}
		if simpleDelete {
			if err := deletion.session.standalone(ctx, point, deletion, attempt.data); err != nil {
				return err
			}
		}
		// Choose the deletion path before locking content. Both paths hold
		// the same locks through the callback and deletion.
		if deleting {
			if err := lockIssueDeleteContent(ctx, tx, workspace, keys, oldDeliveries); err != nil {
				return err
			}
		}
		if applyRole {
			attempt.data.ViewerRole = role
		}
		if hasActor && !pointDocument {
			if deleting {
				// The issue-record writer only substitutes the callback viewer.
				attempt.data.Viewer = actor
			} else {
				attempt.data.ViewerTeamIDs = teams
			}
		}
		if err := reserveCycleScheduleClone(ctx, attempt.owner, attempt.data); err != nil {
			return err
		}
		attempt.before = cloneCallbackInput(attempt.data)
		if !deleting {
			documentID := scopedImageEditorDocument(profile, attempt.data)
			inputs := &issueHotInputs{store: s, source: prepared}
			attempt.lookups, err = newIssueEditorLookups(ctx, inputs, tx, workspace, attempt.data.Workspace.ID,
				domain.Issue{DocumentContent: &domain.DocumentContent{ID: documentID}})
			if err != nil {
				return err
			}
			attempt.lookups.requireLiveFormer = createFence != nil && !createFence.reuseInputs
			attempt.lookups.install(&attempt.data)
		}
		budget := &boundedDiscussionAttempt{owner: attempt.owner}
		if err := profile.reserveCallback(ctx, attempt.owner, attempt.data, payload); err != nil {
			return err
		}
		traceMark(ctx, "load")
		if !registerMetadataOutputClose(ctx, attempt.Close) {
			return ErrBoundedMetadataCoverage
		}
		transferred = true
		aggregate, callbackErr := tx.mutateWithIssueInbox(&attempt.data, s.documentSubscriberCallback(ctx, tx, mutate))
		attempt.data.FormerMembers, attempt.data.IssueReaders, attempt.data.CollaborationUpdates, attempt.data.CollaborationWork = nil, nil, nil, nil
		if !deleting {
			if err := attempt.lookups.check(); err != nil {
				return err
			}
		}
		if callbackErr != nil {
			return callbackErr
		}
		if err := scopedImageCheckAggregate(ctx, profile, attempt.before, attempt.data, aggregate); err != nil {
			return err
		}
		if err := profile.validate(attempt.before, attempt.data); err != nil {
			return err
		}
		if restoreFence != nil && (len(attempt.data.Documents) != 1 || attempt.data.Documents[0].ID != restoreFence.id || !standaloneRestoredDocument(attempt.data.Documents[0]) || len(attempt.data.Favorites)+len(attempt.data.Drafts)+len(attempt.data.Subscriptions) != 0) {
			return ErrBoundedMetadataCoverage
		}
		if deleteFence != nil && (!portfolioDocument.documentContentChangesOnly(attempt.before, attempt.data) ||
			!reflect.DeepEqual(attempt.before.Notifications, attempt.data.Notifications) ||
			!reflect.DeepEqual(attempt.before.NotificationDeliveries, attempt.data.NotificationDeliveries) ||
			len(attempt.data.Favorites)+len(attempt.data.Subscriptions)+len(attempt.data.Drafts) != 0) {
			if restoreFence != nil {
				return ErrBoundedMetadataCoverage
			}
			exactDelete = true
			return errMutationCopyStale
		}
		if createFence != nil && (!portfolioDocument.documentContentChangesOnly(attempt.before, attempt.data) ||
			!reflect.DeepEqual(attempt.before.Notifications, attempt.data.Notifications) ||
			!reflect.DeepEqual(attempt.before.NotificationDeliveries, attempt.data.NotificationDeliveries)) {
			return ErrBoundedMetadataCoverage
		}
		traceMark(ctx, "callback")
		metadata, err := profile.image(ctx, attempt.owner, prepared, attempt.before, attempt.data)
		if err != nil {
			return err
		}
		defer metadata.Release()
		restored, err := scopedImageRestoreMetadata(ctx, metadata, stored)
		if err != nil {
			return err
		}
		defer restored.Release()
		requested, err := boundedDiscussionEventSource(ctx, restored, attempt.data)
		if err != nil {
			return err
		}
		defer requested.Release()
		if restoreFence != nil {
			if err := restoreFence.insert.selectRow(ctx, requested, restoreFence.id); err != nil {
				return err
			}
		}
		if createFence != nil {
			if err := createFence.selectRow(ctx, requested, aggregate); err != nil {
				return err
			}
		}
		if restoreFence == nil && deleteFence != nil {
			if err := deleteFence.selectTrash(ctx, requested, attempt.data.Trash[0]); err != nil {
				return err
			}
			if deleteFence.trash.ID == "" && stored.Stamp() != deleteFence.stamp {
				// A journal gap certifies only the two point rows. A noncanonical
				// callback output needs the complete writer's exact preimage.
				exactDelete = true
				return errMutationCopyStale
			}
		}
		traceMark(ctx, "image")
		payloadRaw, releasePayload, err := s.encodeMetadataMutationPayload(ctx, payload)
		if err != nil {
			return err
		}
		attempt.owner.release = append(attempt.owner.release, releasePayload)
		var previous json.RawMessage
		// A standalone create must prove physical absence before commit.
		// A stale local document with that ID is never a previous value.
		if attemptWebhook && createFence == nil {
			publication, err := s.prepareMetadataAggregatePrevious(ctx, metadataAggregateImage{Source: beforeImage}, metadataAggregateImage{Source: requested}, eventAggregateRef(eventType, aggregate))
			if err != nil {
				return err
			}
			attempt.owner.release = append(attempt.owner.release, publication.Close)
			previous = publication.PreviousValues
		}
		nextRealtime := payloadRaw
		fold := checkpointDocumentWrite(ctx)
		// The live hub replaces an oversized input with a resync signal.
		// Skip building the even larger entity envelope unless a webhook needs it.
		_, documentUpdate := profile.(*documentUpdateImageProfile)
		largeDocumentInput := documentUpdate && oversizedDocumentUpdate(eventType, payloadRaw)
		// Large checkpoint events are projected from the authorized document
		// by the realtime reader. The raw Yjs update has already been sent.
		if deleting {
			nextRealtime, err = attempt.owner.issueDeleteRealtime(ctx, aggregate, payloadRaw)
			if err != nil {
				return fmt.Errorf("issue delete publication: %w", err)
			}
		} else if attemptWebhook || !largeDocumentInput && (fold == nil || fold.options.Streams == nil && len(fold.options.Rich) < packedDocumentMin) {
			var eventPublication *metadataAggregatePublication
			if createFence != nil {
				// Use exactly the row that persistence will insert. The base
				// may still contain an earlier lifetime of this document.
				resolve := func(prior bool) (metadataAggregateNode, error) {
					if prior {
						return nil, nil
					}
					return metadataAggregateStoredNode{createFence.row}, nil
				}
				eventPublication, err = s.prepareMetadataAggregateResolvedOutputs(ctx, resolve, aggregate, false, payloadRaw, eventType, true)
			} else {
				eventPublication, err = s.prepareMetadataAggregatePublication(ctx, metadataAggregateImage{Source: beforeImage}, metadataAggregateImage{Source: requested}, eventAggregateRef(eventType, aggregate), false, payloadRaw, eventType)
			}
			if err != nil {
				return fmt.Errorf("scoped image realtime publication: %w", err)
			}
			attempt.owner.release = append(attempt.owner.release, eventPublication.Close)
			nextRealtime = eventPublication.RealtimePayload
		}
		event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate,
			Payload: payloadRaw, PreviousValues: previous, CreatedAt: time.Now().UTC()}
		writeContext := context.WithValue(ctx, legacyContentWriteBudgetKey{}, s)
		if createIssues {
			// The scoped writer reads a created issue's stored row (normally
			// none) inside persistence; the bounded owned reader supplies it.
			created := []string{}
			for _, issue := range attempt.data.Issues {
				if _, found := rawBefore[issue.ID]; !found && !slices.Contains(created, issue.ID) {
					created = append(created, issue.ID)
				}
			}
			for start := 0; start < len(created); start += 1000 {
				batch := created[start:min(start+1000, len(created))]
				existing, err := attempt.rows.load(ctx, batch, true)
				if err != nil {
					return err
				}
				for _, id := range batch {
					rawBefore[id] = existing[id].raw
				}
			}
		}
		if deleting && ctx.Err() != nil {
			return ctx.Err()
		}
		if sessionDelete {
			if expected, _ := ctx.Value(expectedAuthzEpochKey{}).(string); expected != "" && expected != deletion.session.epoch {
				return ErrResourceAccessChanged
			}
		} else if !deleting {
			if err := checkExpectedAuthzEpoch(ctx, tx, baseStamp.workspaceID); err != nil {
				return err
			}
		}
		// Recheck the editor's epoch under the exclusive lock immediately
		// before removing grants. A mismatch requires fresh authorization.
		lockFamily := func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if deletion.inlineRoot && tx.database.journalReady.Load() {
				if _, err := tx.lockRecordVersions(workspace, []RecordKey{{"@core", "root"}}, true); err != nil {
					return err
				}
			}
			if sessionDelete {
				if tx.dialect == "sqlite" {
					if err := tx.beginRecordJournal(ctx); err != nil {
						return err
					}
				}
				return deletion.session.lockDelete(ctx, point, actor, authzEpochExclusive, deleteExpires)
			}
			if err := checkExpectedAuthzEpoch(ctx, tx, baseStamp.workspaceID); err != nil {
				return err
			}
			return tx.holdExpectedAuthzEpoch(ctx)
		}
		prepareCandidate := func(source *metadataLogicalSource) (*metadataLogicalSource, error) {
			candidate, err := metadataLogicalInstalledCandidate(ctx, source)
			if err != nil {
				return nil, err
			}
			if pointRequest != nil && slices.Contains(pointRequest.fields, "projects") {
				field, _, _ := metadataLogicalField("projects")
				if prior := stored.fields[field].documentProjectIndex(); prior != nil {
					if _, err := buildDocumentProjectIndex(ctx, candidate, prior, nil, true); err != nil {
						candidate.Release()
						return nil, err
					}
				}
			}
			return candidate, nil
		}
		var candidate *metadataLogicalSource
		var preparedFamily *legacyResidentPublication
		defer func() {
			preparedFamily.Close()
			if candidate != nil {
				candidate.Release()
			}
		}()
		// The two point rows cannot undergo a merge. Compact transient
		// fields and verify display indexes before taking either row lock.
		if deleteFence != nil && deleteFence.trash.ID != "" {
			candidate, err = prepareCandidate(requested)
			if err != nil {
				return err
			}
		}
		// Lock changed notices before the authorization epoch. The point
		// fences above require unchanged notices and can reopen SQLite's tx.
		noticesOnly := pointDocument && portfolioDocument.documentContentChangesOnly(attempt.before, attempt.data)
		if noticesOnly && createFence == nil && deleteFence == nil {
			if err := persistPortfolioDocumentNotices(writeContext, tx, workspace, attempt.before, attempt.data); err != nil {
				return err
			}
		}
		if pointDocument {
			// A fresh split document does not revoke access, but a restored
			// key or trash operation can. Lock after the callback, materializing
			// a missing epoch at the authority's initial value on every engine.
			if deleteFence != nil {
				if tx.dialect == "sqlite" {
					// Discard the read snapshot before reserving SQLite's writer.
					if err := tx.Rollback(); err != nil {
						return err
					}
					tx, err = s.db.BeginTx(ctx, s.recordTxOptions())
					if err != nil {
						return err
					}
					defer tx.Rollback()
					point.tx = tx
					if err := tx.beginRecordJournal(ctx); err != nil {
						return err
					}
				}
			}
			if (createFence != nil || deleteFence != nil) && hasActor {
				if err := point.lockProjectActor(ctx, attempt.before, true, false); err != nil {
					return err
				}
			}
			lockEpoch := func() error {
				if (createFence != nil || deleteFence != nil) && !authzEpoch.Valid {
					if err := point.reserveAuthorizationEpoch(ctx, true); err != nil {
						return err
					}
					authzEpoch.Valid = true
				}
				return point.lockAuthorizationEpoch(ctx, authzEpoch)
			}
			switch {
			case createFence != nil:
				err = createFence.lock(ctx, point, attempt.data.Documents[0], lockEpoch)
			case restoreFence != nil:
				err = restoreFence.lock(ctx, point, attempt.data.Documents[0], lockEpoch)
			case deleteFence != nil:
				if err = deleteFence.lock(ctx, point); err == nil {
					err = lockEpoch()
				}
			default:
				if err = lockEpoch(); err == nil {
					err = point.current(ctx)
				}
			}
			if err != nil {
				return err
			}
		}
		var changed, deleted []string
		var persistFamily func(*metadataLogicalSource) error
		if noticesOnly {
			traceMark(ctx, "records")
		} else {
			// Only surviving issues and content need the directory for compression.
			persistData := attempt.data
			if !deleting || len(persistData.Issues)+len(persistData.Comments)+len(persistData.Activities) != 0 {
				persistData, err = attempt.persistenceInputs(ctx, requested)
			}
			if err != nil {
				return err
			}
			writeRecords := func() (err error) {
				// Keep content encoding out of publication preparation and
				// admit it before taking the family's policy lock.
				releaseEncoding, err := reserveIssueBatchContentEncoding(ctx, s, persistData)
				if err != nil {
					return err
				}
				defer releaseEncoding()
				if deleting && !simpleDelete {
					if err := lockFamily(); err != nil {
						return err
					}
				}
				if deleting {
					deleted, err = deletion.persistDeleted(ctx, tx, workspace, loaded)
					if err != nil {
						return err
					}
				}
				if profile.kind() == scopedImageCycleSchedule {
					// Keep 128-key journal pages and the original write-byte charge.
					tx.batchImportJournal = true
					tx.rolloverActivities = tx.freshRolloverActivities(attempt.before.Activities, persistData.Activities, loaded)
				}
				changed, err = s.persistScopedRecords(writeContext, tx, workspace, eventType, persistData, loaded, rawBefore, createIssues, keys)
				if err != nil {
					return err
				}
				traceMark(ctx, "records")
				return nil
			}
			if deleting && !simpleDelete {
				persistFamily = func(actual *metadataLogicalSource) (err error) {
					// Only synchronous progress needs the deleted rows gone
					// before the final image is known.
					if actual != nil {
						candidate, err = prepareCandidate(actual)
						if err != nil {
							return err
						}
						preparedFamily, err = s.prepareLegacyResidentPublication(ctx, tx, workspace, candidate, baseStamp, stored.Stamp() == baseStamp, true)
						if err != nil {
							return err
						}
						candidate = nil
					}
					return writeRecords()
				}
			} else if err := writeRecords(); err != nil {
				return err
			}
		}
		progress, err := s.prepareScopedIssueReactionProgress(ctx, requested, loadedSlice, attempt.data.Issues)
		if err != nil {
			return fmt.Errorf("scoped image progress: %w", err)
		}
		defer progress.Close()
		progress.persistFamily = persistFamily
		if startDates, ok := profile.(interface {
			changedProjectStartDates(domain.Bootstrap, domain.Bootstrap) []string
		}); ok {
			progress.rebuildProjects = startDates.changedProjectStartDates(attempt.before, attempt.data)
			for _, id := range progress.rebuildProjects {
				if !slices.Contains(progress.projects, id) {
					progress.projects = append(progress.projects, id)
				}
			}
			slices.Sort(progress.projects)
		}
		persistContext := context.WithValue(ctx, legacyMetadataExtraFieldsKey{}, profile.extraFields())
		persistContext = withLegacyMetadataPointFields(persistContext, pointRequest)
		if deleting && len(deletion.family) > 0 && deletion.removals.rows > 0 && stored.fenceState.Load() == nil && len(legacyMetadataPointFields(persistContext)) > 0 {
			keys := deletion.removals
			if err := tx.QueryRowContext(ctx, "SELECT "+attempt.owner.byteLength("w.data")+" FROM workspace_states w WHERE w.workspace_key=?", workspace).Scan(&keys.rootBytes); err != nil {
				return err
			}
			// Cover both key copies, order and growing map slots, plus the root decoder.
			if _, release, err := s.tryMetadataWork(ctx, 512*keys.rows+12*keys.rootBytes+64<<10, true); err == nil {
				defer release()
				progress.deleteKeys, err = s.readColdPublishStateWithStamp(ctx, tx, workspace, baseStamp, nil, nil, &keys)
				if err != nil && !errors.Is(err, errColdPublishInexact) {
					return err
				}
			}
		}
		if documentUpdate && fold == nil && len(payloadRaw) >= packedFullDocumentMin {
			persistContext = context.WithValue(persistContext, largeFullDocumentSaveKey{}, true)
		}
		if !pointDocument {
			if err := s.persistLegacyImportInputs(persistContext, tx, workspace, requested); err != nil {
				return fmt.Errorf("scoped image import inputs: %w", err)
			}
		}
		var merged *metadataLogicalSource
		if createFence != nil {
			merged, err = createFence.persist(persistContext, point, requested, aggregate)
		} else if restoreFence != nil {
			merged, err = restoreFence.persist(persistContext, point, requested)
		} else if deleteFence != nil && deleteFence.trash.ID != "" {
			merged, err = deleteFence.persist(persistContext, point, requested)
		} else {
			merged, err = s.persistLegacyMetadataImageWithProgress(persistContext, tx, workspace, stored, requested, progress)
		}
		if err != nil {
			return fmt.Errorf("scoped image metadata: %w", err)
		}
		defer merged.Release()
		traceMark(ctx, "metadata")
		var expected *metadataLogicalSource
		if createFence != nil {
			expected, err = s.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				return err
			}
			defer expected.Release()
			if expected != stored || createFence.recreated && !createFence.reuseInputs {
				// Reapply only this prepend to the winner of an install race.
				// A lagging source may still have the previous lifetime of a
				// tombstoned key. Repair just that key in our private image.
				if expected.Stamp().workspaceID != baseStamp.workspaceID {
					return ErrResourceAccessChanged
				}
				base := expected
				if createFence.recreated {
					base, err = metadataLogicalPatchRecords(ctx, expected, []metadataLogicalRecordPatch{{key: metadataRecordKey{"documents", aggregate}}})
					if err != nil {
						return err
					}
					defer base.Release()
				}
				merged, err = portfolioDocument.image(ctx, attempt.owner, base, attempt.before, attempt.data)
				if err != nil {
					return err
				}
				defer merged.Release()
			}
		}
		if candidate == nil && preparedFamily == nil {
			candidate, err = prepareCandidate(merged)
			if err != nil {
				return err
			}
		}
		type scopedPublication interface {
			Close()
			Install() error
		}
		var publication scopedPublication
		var deletePublication *metadataLogicalPublication
		if pointDocument {
			exact := stored.Stamp() == baseStamp && !stored.behind.Load()
			var prepared *metadataLogicalPublication
			prepared, err = s.prepareMetadataLogicalPublication(ctx, tx, workspace, candidate, baseStamp, exact, true)
			if deleteFence != nil && err == nil {
				deletePublication = prepared
				prepared.expected = installed
				prepared.exact = exact && installed == stored
			}
			if createFence != nil && err == nil {
				prepared.capture.recordFenced = true
				prepared.expected = expected
				prepared.exact = exact && expected == stored
			}
			publication = prepared
		} else if preparedFamily != nil {
			publication, preparedFamily = preparedFamily, nil
		} else {
			publication, err = s.prepareLegacyResidentPublication(ctx, tx, workspace, candidate, baseStamp, stored.Stamp() == baseStamp, true)
		}
		if err != nil {
			return err
		}
		candidate = nil // publication owns it from here
		defer publication.Close()
		if simpleDelete {
			if err := deletion.session.lockDelete(ctx, point, actor, authzEpochShared, deleteExpires); err != nil {
				return err
			}
		}
		var deleteInstall func() error
		if optimisticDelete {
			prepared := publication.(*legacyResidentPublication)
			base := prepared.publication
			if !base.exact || base.reload {
				return errMutationCopyStale
			}
			base.expected, base.issueDeleteInstall = stored, true
			base.policy = &fencedViewerPolicy{data: prepared.policy, cost: prepared.cost}
			deleteInstall = base.Install
		}
		traceMark(ctx, "publication")
		if !deleting {
			s.mu.RLock()
			viewer := s.viewer
			s.mu.RUnlock()
			if err := budget.reserveValue(ctx, viewer); err != nil {
				return err
			}
			viewerRaw, _ := json.Marshal(viewer)
			if len(viewerRaw) == 0 || string(viewerRaw) == "{}" {
				if err := budget.reserveValue(ctx, attempt.data.Viewer); err != nil {
					return err
				}
				viewerRaw, _ = json.Marshal(attempt.data.Viewer)
			}
			if err := writeAccountMetadata(ctx, tx, workspace, viewerRaw); err != nil {
				return err
			}
		}
		eventScratch := &ResourceRead{store: s}
		defer eventScratch.Close()
		storedPrevious, err := storedEventPreviousValuesOwned(ctx, eventScratch, tx, workspace, event.Type, aggregate, previous)
		if err != nil {
			return err
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{
			ID: event.ID, Type: eventType, AggregateID: aggregate, Payload: payloadRaw,
			PreviousValues: storedPrevious, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano),
			WorkspaceID: baseStamp.workspaceID, WorkspaceKey: workspace,
		}); err != nil {
			return err
		}
		eventScratch.Close()

		install := func() error {
			written = true
			if deleteInstall != nil {
				return deleteInstall()
			}
			return publication.Install()
		}
		if sessionDelete {
			if err := tx.commitChecked(install, nil); err != nil {
				if !tx.commitStarted {
					return err
				}
				if failure := deletion.session.commitFailure(ctx, written, err); failure != nil {
					return failure
				}
			}
		} else if pointDocument {
			// Install before event numbering so that work does not delay the
			// next writer's use of the committed generation.
			var check func() error
			if deleteFence != nil {
				check = func() error { return deleteFence.check(ctx, point, event.ID, deletePublication) }
			}
			if err := tx.commitChecked(install, check); err != nil {
				if !written && createFence == nil && deleteFence == nil && errors.Is(err, ErrConcurrentWrite) {
					return errors.Join(errMutationCopyStale, err)
				}
				return err
			}
		} else if deleteMutation {
			// A confirmed delete stays successful if the local copy needs a refresh.
			if err := tx.commit(install); err != nil {
				return err
			}
		} else {
			if err := tx.Commit(); err != nil {
				return err
			}
			if err := install(); err != nil {
				return err
			}
		}
		changedIssues, committed, realtime = append(changed, deleted...), event, nextRealtime
		traceMark(ctx, "commit")
		return nil
	}
	// An attempt the work budget refused for want of room (concurrent work
	// held it) committed nothing: it runs again once the budget has room
	// for it (work_retry.go).
	wait := time.Duration(metadataWorkRetryWait.Load())
	if updatingDocument && document.request.EditorSave {
		wait = min(wait, documentSaveRetryWindow)
	}
	deadline := time.Now().Add(wait)
	for {
		attemptCtx, demand := withMetadataWorkDemand(ctx)
		// A document edit is made from the resident image when it can be
		// (resident_document_write.go); otherwise, and when it
		// falls back, by the scoped writer below.
		resident := false
		if updatingDocument {
			switch {
			case checkpointDocumentWrite(attemptCtx) != nil:
				traceDocumentFallback(attemptCtx, "checkpoint fold", "scoped")
			case validatesDocumentSubscribers(attemptCtx):
				// Validate live membership in the scoped write transaction.
				traceDocumentFallback(attemptCtx, "subscriber validation", "scoped")
			default:
				outcome := residentWriteOutcome{}
				resident, err = s.writeResidentDocument(attemptCtx, workspace, eventType, payload, document, mutate, webhookEnabled, &outcome)
				if outcome.commitUnknown {
					return err
				}
				if outcome.written {
					written, committed, realtime = true, outcome.event, outcome.realtime
				}
			}
		}
		if !resident {
			refresh := s.refreshConflictedLogicalMetadata(attemptCtx, workspace)
			attempts := fullMutationAttempts
			if sessionDelete {
				refresh = func(error) error {
					return PreWriteDatabaseError(s.refreshCoordinatedSource(attemptCtx, workspace))
				}
			}
			if pointDocument {
				refresh = s.refreshSmallRecordSource(attemptCtx, workspace)
				attempts = portfolioDocumentWriteAttempts
			}
			err = s.scopedWriterAttempts(attemptCtx, workspace, !pointDocument, attempts, func(ctx context.Context) error {
				if !pointDocument && s.coordinator != nil {
					err := s.coordinator.WithWorkspaceLock(ctx, workspace, func() error { return apply(ctx) })
					if deleteMutation && written && err != nil {
						// The coordinator can report a release failure after
						// the action committed. Do not replay a durable event.
						slog.WarnContext(ctx, "deletion committed before coordinator release failure", "workspace", workspace, "event", eventType, "error", err)
						return nil
					}
					return err
				}
				err := apply(ctx)
				if pointDocument && !written && sqliteBusy(err) {
					return errors.Join(ErrConcurrentWrite, err)
				}
				return err
			}, refresh)
		}
		if simpleDelete && !written && errors.Is(err, errIssueDeleteComplex) {
			// The preliminary transaction rolled back before the callback.
			// Reselect the family and its links with the same install policy.
			simpleDelete = false
			continue
		}
		if written || !errors.Is(err, ErrMetadataWorkBudget) || !s.awaitMetadataWork(ctx, demand, deadline) {
			if !written && deleting && len(deletion.recordIDs) > 1 && MetadataWorkContended(err) && s.metadataResidency.work.needsReserve(demand) {
				// Waiting did not make room for a selection of this size.
				// Another try would end the same way; a smaller one can fit.
				err = ErrMetadataWorkBudget
			}
			break
		}
		if updatingDocument && document.request.InstalledCopy {
			// A work wait must not restart preparation from the discarded copy.
			document = &documentUpdateImageProfile{request: document.request, scope: document.scope}
			document.request.InstalledCopy = false
		}
		traceMark(ctx, "work-wait")
	}
	if written {
		s.dropMetadataCache(ctx, workspace)
	}
	if errors.Is(err, errScopeTooLarge) {
		if deleting || updatingDocument && document.request.EditorSave {
			return ErrMetadataWorkBudget
		}
		return s.mutateBoundedScopedImageFull(ctx, workspace, eventType, payload, profile, mutate)
	}
	if (pointDocument || sessionDelete) && errors.Is(err, ErrConcurrentWrite) {
		return errors.Join(ErrDatabaseWriteBusy, err)
	}
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(changedIssues) != 0 {
		s.invalidateIssueRecords(ctx, workspace, changedIssues)
	}
	s.publishMutation(ctx, workspace, committed, realtime)
	return nil
}

func (s *SQLiteStore) scopedImageFullSource(ctx context.Context, workspace string, stored *metadataLogicalSource) (_ *metadataLogicalSource, _ *legacyRecordBase, err error) {
	base, err := s.newLegacyRecordBase(ctx, stored)
	if err != nil {
		return nil, nil, err
	}
	var current *metadataLogicalSource
	defer func() {
		if err != nil {
			base.Close()
			if current != nil {
				current.Release()
			}
		}
	}()
	current, err = cloneMetadataLogicalSnapshot(ctx, stored)
	if err != nil {
		return nil, nil, err
	}
	capture := contextWithLegacyRecordBase(ctx, base)
	for _, family := range [][2]string{
		{"issues", "issue"}, {"", "import"}, {"activities", "activity"},
		{"comments", "comment"}, {"notifications", "notification"},
		{"notificationDeliveries", "delivery"},
	} {
		if family[1] == "import" {
			next, prepareErr := s.prepareLegacyImportImage(capture, workspace, current)
			if prepareErr != nil {
				err = prepareErr
				return nil, nil, err
			}
			current.Release()
			current = next
			continue
		}
		index, _, _ := metadataLogicalField(family[0])
		missing, checkErr := current.fields[index].isNil(capture)
		if checkErr != nil {
			err = checkErr
			return nil, nil, err
		}
		if !missing {
			continue
		}
		var tx *sqlTx
		closeSnapshot := func() {}
		if held, ok := capture.Value(workspaceReadKey{}).(workspaceRead); ok && held.database == s.db {
			tx = held.reader
			if tx == nil {
				err = ErrMetadataRecordQuery
				return nil, nil, err
			}
		} else {
			tx, err = s.db.BeginTx(capture, metadataReadOptions(s.dialect))
			if err != nil {
				return nil, nil, err
			}
			closeSnapshot = func() { _ = tx.Rollback() }
		}
		var next *metadataLogicalSource
		if family[1] == "issue" {
			next, err = s.prepareLegacyIssueImage(capture, tx, workspace, current)
		} else {
			next, err = s.prepareLegacyContentImage(capture, tx, workspace, current, family[1])
		}
		closeSnapshot()
		if err != nil {
			return nil, nil, err
		}
		current.Release()
		current = next
	}
	return current, base, nil
}

// The scoped writer's over-limit path is the ordinary full writer, including
// global external-record repair and resource counts. It is not a larger
// scoped mutation and must not acquire a write transaction before callback.
func (s *SQLiteStore) mutateBoundedScopedImageFull(ctx context.Context, workspace, eventType string, payload any, profile scopedImageWriteProfile, mutate func(*domain.Bootstrap) (string, error)) error {
	webhookEnabled := false
	if s.webhookConfigured() {
		var err error
		webhookEnabled, err = s.boundedLegacyWebhookNeeded(ctx, workspace)
		if err != nil {
			return err
		}
	}
	var committed domain.DomainEvent
	var realtime json.RawMessage
	written := false
	apply := func(ctx context.Context) (err error) {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		traceLocked(ctx)
		defer traceUnlocked(ctx)
		traceStart(ctx, "full")
		if s.needsWriterRefresh(workspace) {
			if err := s.checkResidentMutationCopy(ctx, workspace); err != nil {
				return err
			}
		}
		if _, found := s.storedWorkspace(workspace); !found {
			return fmt.Errorf("workspace %q: not found", workspace)
		}
		unbind, err := s.bindMetadataTimestampInputs(ctx)
		if err != nil {
			return err
		}
		defer unbind()
		attempt := &scopedImageAttempt{owner: &ResourceRead{store: s}}
		transferred := false
		defer func() {
			// A retry cannot publish the failed callback's output. Drop
			// its snapshot and work budget before building another one.
			if !transferred || !written && (errors.Is(err, ErrConcurrentWrite) || databaseDeadlock(err)) {
				attempt.Close()
			}
		}()
		if err := attempt.owner.reserve(ctx, 128<<10); err != nil {
			return err
		}
		stored, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		attempt.owner.source = stored
		beforeImage, base, err := s.scopedImageFullSource(ctx, workspace, stored)
		if err != nil {
			return err
		}
		defer beforeImage.Release()
		defer base.Close()
		if err := base.checkJobSource(ctx, workspace, stored); err != nil {
			return err
		}
		display, err := s.refreshLegacyDisplayImage(ctx, beforeImage)
		if err != nil {
			return err
		}
		defer display.Release()
		actor, hasActor := actorFromContext(ctx)
		actor = mutationInputActor(actor)
		var actorPointer *domain.User
		if hasActor {
			actorPointer = &actor
		}
		actorImage, err := s.prepareLegacyActorImage(ctx, display, actorPointer)
		if err != nil {
			return err
		}
		defer actorImage.Close()
		prepared := actorImage.Source()
		if full, ok := profile.(scopedImageFullInputs); ok {
			full.beginFull()
		}
		attempt.data, err = profile.inputs(ctx, attempt.owner, prepared)
		if err != nil {
			return fmt.Errorf("full image inputs: %w", err)
		}
		for _, name := range []string{"issues", "comments", "activities", "notifications", "notificationDeliveries"} {
			index, _, _ := metadataLogicalField(name)
			value, err := attempt.value(ctx, prepared.fields[index])
			if err != nil {
				return fmt.Errorf("full image %s: %w", name, err)
			}
			reflect.ValueOf(&attempt.data).Elem().Field(index).Set(value)
		}
		if hasActor {
			role, teams, applyRole, err := s.boundedLegacyActorDirectory(ctx, attempt.data.Workspace.ID, actor.ID, attempt.owner)
			if err != nil {
				return err
			}
			if applyRole {
				attempt.data.ViewerRole, attempt.data.ViewerTeamIDs = role, teams
			}
		}
		if err := base.FingerprintLoaded(ctx, prepared); err != nil {
			return fmt.Errorf("full image record base: %w", err)
		}
		if err := reserveCycleScheduleClone(ctx, attempt.owner, attempt.data); err != nil {
			return fmt.Errorf("full image clone: %w", err)
		}
		attempt.before = cloneCallbackInput(attempt.data)
		inputs := &issueHotInputs{store: s, source: prepared}
		attempt.lookups, err = newLegacyIssueEditorLookups(ctx, inputs, workspace, attempt.data.Workspace.ID,
			domain.Issue{DocumentContent: &domain.DocumentContent{ID: scopedImageEditorDocument(profile, attempt.data)}})
		if err != nil {
			return err
		}
		attempt.lookups.install(&attempt.data)
		if err := profile.reserveCallback(ctx, attempt.owner, attempt.data, payload); err != nil {
			return fmt.Errorf("full image callback: %w", err)
		}
		traceMark(ctx, "load")
		if !registerMetadataOutputClose(ctx, attempt.Close) {
			return ErrBoundedMetadataCoverage
		}
		transferred = true
		aggregate, callbackErr := s.documentSubscriberCallback(ctx, s.db, mutate)(&attempt.data)
		attempt.data.FormerMembers, attempt.data.IssueReaders, attempt.data.CollaborationUpdates, attempt.data.CollaborationWork = nil, nil, nil, nil
		if err := attempt.lookups.check(); err != nil {
			return err
		}
		if callbackErr != nil {
			return callbackErr
		}
		if err := scopedImageCheckAggregate(ctx, profile, attempt.before, attempt.data, aggregate); err != nil {
			return err
		}
		if err := profile.validate(attempt.before, attempt.data); err != nil {
			return err
		}
		budget := &boundedDiscussionAttempt{owner: attempt.owner}
		metadata, err := profile.image(ctx, attempt.owner, prepared, attempt.before, attempt.data)
		if err != nil {
			return err
		}
		defer metadata.Release()
		restored, err := metadata.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			if name == "viewerRole" {
				index, _, _ := metadataLogicalField(name)
				return metadataAggregateStoredNode{value: stored.fields[index]}, true, nil
			}
			return metadataAggregateStoredNode{value: node}, false, nil
		})
		if err != nil {
			return err
		}
		defer restored.Release()
		callback, err := boundedDiscussionEventSource(ctx, restored, attempt.data)
		if err != nil {
			return err
		}
		defer callback.Release()
		var previous json.RawMessage
		if webhookEnabled {
			publication, err := s.prepareMetadataAggregatePrevious(ctx, metadataAggregateImage{Source: beforeImage}, metadataAggregateImage{Source: callback}, eventAggregateRef(eventType, aggregate))
			if err != nil {
				return err
			}
			attempt.owner.release = append(attempt.owner.release, publication.Close)
			previous = publication.PreviousValues
		}
		var progress *legacyProgressImage
		if progressEvent(eventType) {
			progress, err = s.prepareLegacyProgressImage(ctx, callback, time.Now().UTC())
			if err != nil {
				return err
			}
			defer progress.Close()
		}
		counted, err := s.refreshLegacyResourceCountsFromImage(ctx, callback)
		if err != nil {
			return err
		}
		defer counted.Release()
		payloadRaw, releasePayload, err := s.encodeMetadataMutationPayload(ctx, payload)
		if err != nil {
			return err
		}
		attempt.owner.release = append(attempt.owner.release, releasePayload)
		eventPublication, err := s.prepareMetadataAggregatePublication(ctx, metadataAggregateImage{Source: beforeImage}, metadataAggregateImage{Source: counted}, eventAggregateRef(eventType, aggregate), false, payloadRaw, eventType)
		if err != nil {
			return err
		}
		attempt.owner.release = append(attempt.owner.release, eventPublication.Close)
		nextRealtime := eventPublication.RealtimePayload
		event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate,
			Payload: payloadRaw, PreviousValues: previous, CreatedAt: time.Now().UTC()}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if s.metadataResidency.requireCoverage {
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				return err
			}
		}
		if profile.kind() == scopedImageCycleSchedule {
			tx.rolloverAdded = attempt.data.Cycles[len(attempt.before.Cycles):]
		}
		base.checkNumber = base.loaded["issue"] && len(attempt.data.Issues) > len(attempt.before.Issues)
		baseStamp, err := issueImageStamp(ctx, tx, workspace, base)
		if err != nil {
			return err
		}
		if baseStamp.workspaceID == "" || baseStamp.workspaceID != stored.Stamp().workspaceID {
			return ErrResourceAccessChanged
		}
		if stored.Stamp() != baseStamp || stored.behind.Load() {
			return errMutationCopyStale
		}
		if err := checkExpectedAuthzEpoch(ctx, tx, baseStamp.workspaceID); err != nil {
			return err
		}
		// The full fallback can replace whole collections as well as the
		// progress projects. Lock them field by field in byte order before issue rows.
		pending := tx.expectedEpoch != nil && tx.dialect != "sqlite"
		if pending {
			if err := lockRows(ctx, tx, "SELECT workspace_key FROM workspace_states WHERE workspace_key=? FOR UPDATE", workspace); err != nil {
				return err
			}
			fields := []string{"labels", "projects", "importJobs", "migrationJobs"}
			for _, field := range persistedMetadataFields() {
				if (stored.fields[field.index] != counted.fields[field.index] || field.name == "cycles" && tx.rolloverAdded != nil) && !slices.Contains(fields, field.name) {
					fields = append(fields, field.name)
				}
			}
			tx.metadataRootNoWait = true
			if err := lockMetadataFields(ctx, tx, workspace, fields); err != nil {
				return err
			}
			if err := lockRows(ctx, tx, "SELECT label_id FROM issue_label_tombstones WHERE workspace_key=? ORDER BY "+rowLockOrder(tx.dialect, "label_id")+" FOR SHARE", workspace); err != nil {
				return err
			}
		}
		if profile.kind() == scopedImageCycleSchedule && tx.dialect != "sqlite" {
			scope, _ := mutationScopeFromContext(ctx)
			keys := scope.merge(scope.Resolve(attempt.before)).Retires
			if err := lockScopeRows(ctx, tx, workspace, keys, true); err != nil {
				return err
			}
			for _, key := range keys {
				if key.Kind == "cycles" {
					base.checkedCycles[key.ID] = true
				}
			}
			extra := map[string]bool{}
			for i, issue := range attempt.data.Issues {
				if id := optionalString(issue.CycleID); id != "" && !base.checkedCycles[id] && id != optionalString(attempt.before.Issues[i].CycleID) {
					extra[id] = true
				}
			}
			for _, id := range sortedKeys(extra) {
				if err := lockReplacedIssueCycle(ctx, tx, workspace, nil, &id, base.checkedCycles, base.owner); err != nil {
					return err
				}
			}
		}
		if err := base.LockForPersistence(ctx, tx, workspace, counted); err != nil {
			return err
		}
		if pending {
			if _, err := tx.lockRecordVersions(workspace, []RecordKey{{"@core", "root"}}, true); err != nil {
				return err
			}
		}
		if err := s.persistLegacyImportInputs(ctx, tx, workspace, counted); err != nil {
			return err
		}
		releaseEncoding, err := reserveIssueBatchContentEncoding(ctx, s, attempt.data)
		if err != nil {
			return err
		}
		defer releaseEncoding()
		if err := base.Persist(ctx, tx, workspace, counted); err != nil {
			return err
		}
		releaseEncoding()
		compact, err := counted.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			if name == "importJobs" || name == "migrationJobs" {
				return metadataLogicalCompactCollection{base: metadataAggregateStoredNode{value: node}, field: name}, true, nil
			}
			return metadataAggregateStoredNode{value: node}, false, nil
		})
		if err != nil {
			return err
		}
		defer compact.Release()
		persistContext := context.WithValue(ctx, legacyMetadataExtraFieldsKey{}, profile.extraFields())
		var progressPlan legacyMetadataProgress
		if progress != nil {
			progressPlan = progress
		}
		merged, err := s.persistLegacyMetadataImageWithProgress(persistContext, tx, workspace, stored, compact, progressPlan)
		if err != nil {
			return err
		}
		defer merged.Release()
		candidate, err := metadataLogicalInstalledCandidate(ctx, merged)
		if err != nil {
			return err
		}
		publication, err := s.prepareLegacyResidentPublication(ctx, tx, workspace, candidate, baseStamp, stored.Stamp() == baseStamp, true)
		if err != nil {
			candidate.Release()
			return err
		}
		defer publication.Close()
		if err := budget.reserveValue(ctx, s.viewer); err != nil {
			return err
		}
		viewerRaw, _ := json.Marshal(s.viewer)
		if len(viewerRaw) == 0 || string(viewerRaw) == "{}" {
			if err := budget.reserveValue(ctx, attempt.data.Viewer); err != nil {
				return err
			}
			viewerRaw, _ = json.Marshal(attempt.data.Viewer)
		}
		if err := writeAccountMetadata(ctx, tx, workspace, viewerRaw); err != nil {
			return err
		}
		eventScratch := &ResourceRead{store: s}
		defer eventScratch.Close()
		storedPrevious, err := storedEventPreviousValuesOwned(ctx, eventScratch, tx, workspace, eventType, aggregate, previous)
		if err != nil {
			return err
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{
			ID: event.ID, Type: eventType, AggregateID: aggregate, Payload: payloadRaw,
			PreviousValues: storedPrevious, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano),
			WorkspaceID: baseStamp.workspaceID, WorkspaceKey: workspace,
		}); err != nil {
			return err
		}
		eventScratch.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
		written = true
		if err := publication.Install(); err != nil {
			return err
		}
		committed, realtime = event, nextRealtime
		traceMark(ctx, "commit")
		return nil
	}
	err := s.scopedWriterAttempts(ctx, workspace, true, fullMutationAttempts, func(ctx context.Context) error {
		if s.coordinator != nil {
			return s.coordinator.WithWorkspaceLock(ctx, workspace, func() error { return apply(ctx) })
		}
		return apply(ctx)
	}, s.refreshConflictedLogicalMetadata(ctx, workspace))
	if written {
		s.dropMetadataCache(ctx, workspace)
	}
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	s.publishMutation(ctx, workspace, committed, realtime)
	return nil
}
