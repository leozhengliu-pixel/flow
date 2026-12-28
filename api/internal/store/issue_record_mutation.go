package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

var ErrIssueVersion = errors.New("issue version conflict")

// ErrNoMutation discards an idempotent operation without persisting an event.
var ErrNoMutation = errors.New("no mutation")

type issueFamilyRowsObserverKey struct{}
type issueFamilyWorkKey struct{}

type IssueMutationScope struct {
	archive           *scheduledIssueArchive
	RelatedIDs        []string
	IncludeFamily     bool
	ScheduledClose    bool
	ReuseLockedTarget bool // Scheduled edits may reuse a small single-row preimage.
	NewParentID       string
	KnownParentID     string // The parent the caller read the target with. A stale one costs an attempt.
	Payload           any
	RebaseVersion     *int64 // Optional version advanced directly from the supplied base, including on replay.
}

// UpdateIssueRecord is a bounded entity transaction. The callback may update
// the target, its immediate family, and the supplied related IDs. Large graph
// changes must be scheduled as batches rather than materialized in a request.
// Its metadata changes other than to documents are discarded. Untyped
// callbacks must treat Projects and Trash as read-only (issueUpdateMetadata).
func (s *SQLiteStore) UpdateIssueRecord(ctx context.Context, workspace, id string, expected *int64, scope IssueMutationScope, mutate func(*domain.Bootstrap, *domain.Issue) error) (domain.Issue, error) {
	mutationKey := ChatMutationKey(ctx)
	mutationActor := ""
	if mutationKey != "" {
		actor, ok := actorFromContext(ctx)
		if !ok || actor.App || !validChatKey(workspace, actor.ID, mutationKey) {
			return domain.Issue{}, ErrAuthForbidden
		}
		mutationActor = actor.ID
	}
	if len(scope.RelatedIDs) > 100 {
		return domain.Issue{}, fmt.Errorf("too many related issues")
	}
	if writeAuthorityFrom(ctx) != nil {
		return s.updateIssueRows(ctx, workspace, id, expected, scope, mutate)
	}
	input, _ := scope.Payload.(domain.IssueUpdateInput)
	editSet, editLabels, input := input.EditsSet(), input.EditsLabels(), input.SetReferences()
	var points *documentPointIndex
	webhookEnabled := false
	if s.BoundedMetadataEnabled() {
		if src, err := s.issueInputSource(ctx, workspace, nil); err == nil {
			src.prepareIssueRows(ctx, "issueSlas")
			points = src.prepareMoveDocuments(ctx, input.TeamID)
			src.Release()
		}
		if s.webhookConfigured() {
			err := s.retryMetadataWriteWork(ctx, func(ctx context.Context, _ func()) error {
				var err error
				webhookEnabled, err = s.issueMetadataWebhookNeeded(ctx, workspace)
				return err
			})
			if err != nil {
				return domain.Issue{}, err
			}
		}
	} else {
		webhookEnabled = s.webhookConfigured() && s.webhookNeeded(ctx, workspace)
	}
	// Point writes retain one generation. Other writes serialize installation.
	stateID := s.pointStateID(ctx, workspace, scope)
	priority := s.priorityPointWrite(ctx, workspace, scope)
	archive := s.archivePointWrite(ctx, expected, scope)
	var requestedTitle *string
	if priority {
		if title := scope.Payload.(domain.IssueUpdateInput).Title; title != nil {
			normalized := strings.TrimSpace(*title)
			requestedTitle = &normalized
		}
	}
	fields := issueRecordCallbackFields(scope.Payload)
	var storedMetadata domain.Bootstrap
	loadMetadata := func(stored domain.Bootstrap) (domain.Bootstrap, error) {
		if !priority && stateID == "" && !archive {
			var ok bool
			stored, ok = s.storedWorkspace(workspace)
			if !ok {
				return domain.Bootstrap{}, sql.ErrNoRows
			}
		}
		storedMetadata = stored
		metadata := issueUpdateMetadata(stored, fields...)
		if actor, ok := actorFromContext(ctx); ok {
			actor = mutationInputActor(actor)
			metadata.Viewer = actor
			role, status, err := s.WorkspaceRole(ctx, metadata.Workspace.ID, actor.ID)
			if err != nil {
				return domain.Bootstrap{}, PreWriteDatabaseError(err)
			}
			if mutationKey != "" && status != "active" {
				return domain.Bootstrap{}, ErrAuthForbidden
			}
			metadata.ViewerRole = role
		}
		if !s.BoundedMetadataEnabled() {
			// Bounded writes read the rows of the people they can name
			// in the transaction instead (issueMoveAudience).
			if err := s.loadMemberAccess(ctx, &metadata); err != nil {
				return domain.Bootstrap{}, err
			}
		}
		return metadata, nil
	}
	var metadata domain.Bootstrap
	var result domain.Issue
	var event domain.DomainEvent
	var realtime json.RawMessage
	var publicationWork *ResourceRead
	defer func() { publicationWork.Close() }()
	var progressMetadata *domain.Bootstrap
	lockReferences := s.planIssueReferences(workspace, input.CycleID, input.ProjectID, input.StateID, input.LabelIDs, nil, nil)
	metadataWritten := false
	// written: the issues this write changed (the target and its family).
	var written []string
	// affected: the other issues whose version this write raised (an
	// auto-closed parent, sub-issues moved with their parent).
	var affected []domain.IssueVersion
	knownParent := scope.KnownParentID
	// A metadata record the write changes (a project's progress, a document's
	// scope) was changed on another server in the same field: refresh it and
	// rerun the write; after the last attempt the conflict is the error.
	refresh := s.refreshConflictedMetadata(ctx, workspace)
	if s.BoundedMetadataEnabled() {
		refresh = s.refreshConflictedLogicalMetadata(ctx, workspace)
	}
	apply := func(ctx context.Context, stopWorkRetry func()) (err error) {
		// The callback edits a metadata clone (sharing only what it never
		// changes, see issueUpdateMetadata) and progress refreshes copy the
		// projects they change, so readers keep the committed snapshot while
		// the transaction runs (see SQLiteStore.writeMu).
		held := false
		unlock := func() {
			if held {
				held = false
				s.writeMu.Unlock()
			}
		}
		sweep := scope.ScheduledClose || scope.archive != nil && !archive
		var source *metadataLogicalSource
		var stored domain.Bootstrap
		if priority || stateID != "" || archive {
			stored, source, err = s.issuePointImage(ctx, workspace, archive)
			if stateID != "" && errors.Is(err, errPriorityNeedsInstall) {
				return errMutationCopyStale
			}
			if err != nil {
				return err
			}
			defer source.Release()
		} else {
			if err := s.writeMu.LockContext(ctx); err != nil {
				return err
			}
			held = true
			defer unlock()
			if sweep && !s.BoundedMetadataEnabled() {
				if err := s.refreshWorkspaceCopy(ctx, workspace); err != nil {
					return err
				}
			}
		}
		if metadata, err = loadMetadata(stored); err != nil {
			return err
		}
		progressMetadata, metadataWritten, written, affected = nil, false, nil, nil
		// writeMu holds the copy persistIssueMetadata starts from (and its
		// revision) until the install. The metadata this write changes is
		// that copy's projects and documents.
		ctx, copyWrite := s.watchMetadataWrite(ctx, workspace)
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := tx.reserveInboxRetry(ctx); err != nil {
			return err
		}
		if sweep && tx.dialect != "sqlite" {
			if err := lockDocumentJournalMode(ctx, tx); err != nil {
				return err
			}
		}
		// The policy is checked under the last row lock. An outcome found
		// before that is only for a request whose policy still holds: a
		// revoked one learns neither the row nor the reason. A database error
		// or a lost race says nothing, and may have ended the transaction.
		var priorityInputs *issuePriorityInputs
		locked, checked := false, false
		checkPolicy := func() error {
			checked = true
			err := s.validateIssuePointWrite(ctx, tx, workspace, priorityInputs)
			if err != nil {
				result = domain.Issue{}
			}
			return err
		}
		defer func() {
			if err == nil || !locked || checked {
				return
			}
			if ctx.Err() != nil || errors.Is(err, ErrConcurrentWrite) || DatabaseErrorCode(err) != "" && !errors.Is(err, sql.ErrNoRows) {
				result = domain.Issue{}
				return
			}
			if refused := checkPolicy(); refused != nil {
				err = refused
			}
		}()
		lock := ""
		if s.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		// Grants on the parents reach the issue, so the parents stay locked from
		// the callback's access check to the commit. They are locked with the
		// target in one pass, in ID order: an edit that waits for its parent must
		// not hold the sub-issue a parent edit wants. So they are read first, and
		// compared once they are locked.
		ids, above := append([]string{id}, scope.RelatedIDs...), map[string]string{}
		parents := []string{scope.NewParentID, knownParent}
		if stateID != "" {
			parents = nil // A state point edit refuses an issue with a parent.
		}
		for _, parent := range parents {
			for parent != "" {
				if _, seen := above[parent]; seen {
					break
				}
				if len(above) > 64 {
					locked = true // Check policy before returning the validation error.
					return fmt.Errorf("%w: issue ancestor limit exceeded", ErrInvalidValue)
				}
				var raw []byte
				if err := tx.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`, workspace, parent).Scan(&raw); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						break
					}
					return err
				}
				var ancestor domain.Issue
				if err := json.Unmarshal(raw, &ancestor); err != nil {
					return err
				}
				ids = append(ids, parent)
				above[parent] = optionalString(ancestor.ParentID)
				parent = above[parent]
			}
		}
		// A state or parent edit also loads the sub-issues and siblings. They
		// join the same pass: an edit of a sub-issue that sorts before its
		// parent holds the sub-issue while it waits for the parent.
		family := []string{id}
		if knownParent != "" {
			family = append(family, knownParent)
		}
		named := slices.Clone(ids)
		if scope.IncludeFamily && stateID == "" {
			members, err := childIssueIDs(ctx, tx, workspace, family...)
			if err != nil {
				return err
			}
			ids = append(ids, members...)
		}
		if stateID == "" {
			var moving []string
			if issueRenumbering(ctx) || input.TeamID != nil {
				moving = ids
			}
			// The fallback writer can update progress in an inline project
			// even when the edit leaves the issue in its current project.
			inlineProgress := s.BoundedMetadataEnabled() && !priority && !archive
			if err := lockReferences(ctx, tx, moving, inlineProgress); err != nil {
				return err
			}
		}
		var raw []byte
		var bodies map[string][]byte
		if len(ids) == 1 || stateID != "" {
			// A state point edit takes its ordering boundaries below, NOWAIT.
			err = tx.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`+lock, workspace, id).Scan(&raw)
		} else if bodies, err = readIssueRows(ctx, tx, workspace, ids, true, nil); err == nil && bodies[id] == nil {
			err = sql.ErrNoRows
		}
		if err != nil {
			return err
		}
		if bodies != nil {
			raw = bodies[id]
			if observe, ok := ctx.Value(issueFamilyRowsObserverKey{}).(func(map[string][]byte)); ok {
				observe(bodies)
			}
		}
		// The writer checks for intervening writes before using these rows.
		prior := lockedIssueRows{tx, workspace, tx.metadataWrites, nil}
		if scope.ReuseLockedTarget && len(ids) == 1 && len(raw) <= metadataSummaryMaxBytes {
			prior.rows = map[string][]byte{id: raw}
		}
		locked = true
		var original domain.Issue
		if err := json.Unmarshal(raw, &original); err != nil {
			return err
		}
		normalizeIssueRecord(&original)
		result = original
		receipt := issueMutationReceipt{issueID: id}
		if scope.RebaseVersion != nil {
			*scope.RebaseVersion = 0
		}
		if mutationKey != "" {
			applied, found, err := readChatMutationReceipt(ctx, tx, workspace, mutationActor, mutationKey)
			if err != nil {
				return err
			}
			if found {
				if applied.issueID != id {
					return ErrIssueQuery
				}
				if scope.RebaseVersion != nil {
					*scope.RebaseVersion = applied.rebaseVersion
				}
				return ErrNoMutation
			}
		}
		if expected != nil {
			if err := checkIssueFieldVersion(ctx, tx, workspace, original, *expected, scope.Payload); err != nil {
				return err
			}
		}
		if stateID != "" && (original.ParentID != nil || len(original.SubIssueIDs) != 0) {
			return errStateNeedsInstall
		}
		if archive && (original.ParentID != nil || len(original.SubIssueIDs) != 0) {
			return errArchiveNeedsInstall
		}
		if parent := optionalString(original.ParentID); parent != knownParent {
			// Its row was not locked with the target, and may now only be
			// taken with it. The next attempt knows the parent.
			knownParent = parent
			return ErrConcurrentWrite
		}
		previous := map[string]domain.Issue{}
		metadata.Issues = []domain.Issue{}
		var boundaryWork *issueHotInputs
		if stateID != "" {
			boundaryWork = &issueHotInputs{store: s}
			defer boundaryWork.close()
		}
		addIssue := func(encoded []byte) error {
			var issue domain.Issue
			if err := json.Unmarshal(encoded, &issue); err != nil {
				return err
			}
			normalizeIssueRecord(&issue)
			if _, seen := previous[issue.ID]; !seen {
				before := issue
				if stateID != "" {
					// The target was decoded separately. Never let nested
					// pointers in an ordering boundary alias the preimage.
					if issue.ID == id {
						before = original
					} else {
						cost, err := issueRecordDecodeWork(ctx, encoded)
						if err == nil {
							err = boundaryWork.reserve(ctx, cost)
						}
						if err != nil {
							if errors.Is(err, ErrMetadataWorkBudget) {
								return errStateNeedsInstall
							}
							return err
						}
						before = cloneSnapshotValue(reflect.ValueOf(issue)).Interface().(domain.Issue)
					}
				}
				previous[issue.ID] = before
				metadata.Issues = append(metadata.Issues, issue)
			}
			return nil
		}
		// Combining primary-key and parent-index predicates with OR makes MySQL
		// scan the workspace primary-key range. Keep both lookups independently indexed.
		type lookup struct {
			where string
			args  []any
		}
		var lookups []lookup
		switch {
		case len(ids) == 1:
			// The target is already locked. Decode a separate callback copy so
			// edits to nested fields cannot modify original.
			if err := addIssue(raw); err != nil {
				return err
			}
		case stateID != "":
			clause, args := bindList("id", ids)
			lookups = append(lookups, lookup{clause, args})
		}
		slices.Sort(named)
		for _, issueID := range slices.Compact(named) {
			if encoded := bodies[issueID]; encoded != nil {
				if err := addIssue(encoded); err != nil {
					return err
				}
			}
		}
		for issueID, parent := range above {
			if stored, found := previous[issueID]; !found || optionalString(stored.ParentID) != parent {
				return ErrConcurrentWrite // Moved or deleted before it was locked.
			}
		}
		if stateID != "" {
			// A concurrent parent move can already own the boundary
			// and be waiting for this issue.
			if lock != "" {
				lock += " NOWAIT"
			}
			var child int
			err := tx.QueryRowContext(ctx, "SELECT 1 FROM issue_records WHERE workspace_key=? AND parent_id=? LIMIT 1"+lock, workspace, id).Scan(&child)
			if err == nil {
				return errStateNeedsInstall
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return workflowLockError(tx, err)
			}
		} else if scope.IncludeFamily {
			members, err := childIssueIDs(ctx, tx, workspace, family...)
			if err != nil {
				return err
			}
			for _, issueID := range members {
				encoded := bodies[issueID]
				if encoded == nil {
					return ErrConcurrentWrite // Joined the family before it was locked.
				}
				if err := addIssue(encoded); err != nil {
					return err
				}
			}
		}
		// Only a status group can reuse family rows. A missing preimage selects single-row writes.
		if len(bodies) > 1 && scope.IncludeFamily && input.StateID != nil && tx.expectedEpoch == nil && s.BoundedMetadataEnabled() &&
			reflect.DeepEqual(input, domain.IssueUpdateInput{StateID: input.StateID, ExpectedVersion: input.ExpectedVersion}) {
			keep, size := map[string][]byte{}, 0
			for _, issue := range metadata.Issues {
				if body := bodies[issue.ID]; len(body) > 0 && len(body) <= 64<<10 && size+cap(body)+128 <= issueRecordBatchBytes {
					keep[issue.ID] = body
					size += cap(body) + 128
				}
			}
			if len(keep) > 1 && keep[id] != nil {
				if _, release, err := s.tryMetadataWork(ctx, size, true); err == nil {
					drop := func() { clear(keep); release() }
					defer drop()
					ctx = context.WithValue(ctx, issueFamilyWorkKey{}, drop)
					prior.rows = keep
				}
			}
		}
		raw, bodies = nil, nil
		for _, lookup := range lookups {
			rows, err := tx.QueryContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND `+lookup.where+` ORDER BY `+rowLockOrder(tx.dialect, "id")+` LIMIT 1001`+lock, append([]any{workspace}, lookup.args...)...)
			if err != nil {
				if stateID != "" {
					return workflowLockError(tx, err)
				}
				return err
			}
			for rows.Next() {
				var encoded []byte
				if err := rows.Scan(&encoded); err != nil {
					rows.Close()
					return err
				}
				if err := addIssue(encoded); err != nil {
					rows.Close()
					return err
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				if stateID != "" {
					return workflowLockError(tx, err)
				}
				return err
			}
			rows.Close()
		}
		if len(metadata.Issues) > 1000 {
			return fmt.Errorf("%w: issue family exceeds the synchronous mutation limit", ErrInvalidValue)
		}
		if issueRenumbering(ctx) && s.BoundedMetadataEnabled() {
			if metadata.NextIssueNumber, err = s.issueUpdateSequence(ctx, tx, workspace); err != nil {
				return err
			}
		} else if issueRenumbering(ctx) {
			next, err := s.lockedNextIssueNumber(ctx, tx, workspace)
			if err != nil {
				return err
			}
			metadata.NextIssueNumber = max(metadata.NextIssueNumber, next)
		}
		var target *domain.Issue
		for i := range metadata.Issues {
			if metadata.Issues[i].ID == id {
				target = &metadata.Issues[i]
				break
			}
		}
		if target == nil {
			return sql.ErrNoRows
		}
		sweepStamp := copyStamp{copyWrite.base.workspaceID, copyWrite.base.revision}
		var nextState domain.WorkflowState
		var projectInputs *issueHotInputs
		var editor *issueEditorLookups
		if s.BoundedMetadataEnabled() {
			states, err := s.loadIssueWorkflowStatesFrom(ctx, workspace, &metadata, scope.Payload, source)
			if err != nil {
				return err
			}
			defer states.close()
			if sweep {
				source = states.source
				sweepStamp = source.Stamp()
			}
			metadata.States = states.states
			storedMetadata.States = slices.Clone(states.states)
			// An untyped payload (the stale-close and archive automation) runs
			// applyUpdate's state path at most: it reads the closure of an
			// update without input fields. Its event payload is unchanged.
			var inputs *issueHotInputs
			if issueHotInputsSupported(metadata.Issues, *target, input) {
				if inputs, err = s.loadIssueSelectedInputsFrom(ctx, workspace, &metadata, *target, input, source); err != nil {
					return err
				}
				defer inputs.close()
				inputs.install(&metadata, &storedMetadata)
			} else if issueProjectInputsSupported(*target, input) {
				if projectInputs, err = s.loadIssueProjectInputsFrom(ctx, workspace, &metadata, *target, input, source, points); err != nil {
					return err
				}
				defer projectInputs.close()
				projectInputs.installProjects(&metadata, &storedMetadata)
				inputs = projectInputs
			} else {
				return ErrBoundedMetadataCoverage
			}
			_, actor := actorFromContext(ctx)
			moving := input.TeamID != nil && *input.TeamID != target.Team.ID
			if issueRenumbering(ctx) || moving {
				users := []string{metadata.Viewer.ID}
				for _, user := range metadata.Users {
					users = append(users, user.ID)
				}
				if issueRenumbering(ctx) && actor {
					metadata.Members, metadata.TeamMembers, err = inputs.issueMoveAudience(ctx, tx, metadata.Workspace.ID, users)
				} else {
					// Without the marker, or without an actor, the literal
					// writer keeps the installed member snapshots.
					metadata.Members, metadata.TeamMembers, err = inputs.issueMoveSnapshotAudience(ctx, users)
				}
				if err != nil {
					return PreWriteDatabaseError(err)
				}
				storedMetadata.Members, storedMetadata.TeamMembers = slices.Clone(metadata.Members), slices.Clone(metadata.TeamMembers)
			}
			if moving && !issueRenumbering(ctx) {
				// Moved by another write since the caller read the issue: the
				// legacy write numbers it from the snapshot, unlocked.
				metadata.NextIssueNumber, err = inputs.issueMoveSnapshotNumber(ctx)
				if err != nil {
					return err
				}
				storedMetadata.NextIssueNumber = metadata.NextIssueNumber
			}
			if editor, err = newIssueEditorLookups(ctx, inputs, tx, workspace, metadata.Workspace.ID, *target); err != nil {
				return err
			}
			defer editor.close()
			editor.liveMembers = issueRenumbering(ctx) && actor
		}
		metadata.Activities = map[string][]domain.ActivityEvent{}
		metadata.Comments = map[string][]domain.Comment{}
		metadata.ActivityHistoryHeads = map[string]domain.ActivityEvent{}
		// Activity heads are read lazily, only for the issues whose timeline
		// the callback appends to (two bounded index lookups per issue), never
		// for the rest of the loaded family.
		metadata.ActivityHistoryLoader = func(issueID string) (domain.ActivityHistorySnapshot, error) {
			return loadIssueHistoryHead(ctx, tx, workspace, issueID)
		}
		tx.beginIssueInbox()
		query, args := `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id=? ORDER BY created_at DESC LIMIT 1000`, []any{workspace, id}
		if editSet && editor != nil {
			// Check the directory after locking the issue, even for an empty inbox. A NULL row requests a fresh attempt.
			if editor.source.behind.Load() {
				return errMutationCopyStale
			}
			stamp := editor.source.committedStamp()
			query = "SELECT data FROM (" + query + ") inbox UNION ALL SELECT NULL WHERE NOT EXISTS (SELECT 1 FROM (SELECT " + metadataStampColumns + " AS rev FROM workspace_states WHERE workspace_key=" + recordJournalIdentity(tx, "?") + ") w WHERE workspace_id=? AND rev=?)"
			args = append(args, workspace, cacheKindMetadata, workspace, stamp.workspaceID, stamp.revision)
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var encoded []byte
			if err := rows.Scan(&encoded); err != nil {
				rows.Close()
				return err
			}
			if editSet && encoded == nil {
				rows.Close()
				return errMutationCopyStale
			}
			var notification domain.Notification
			if err := json.Unmarshal(encoded, &notification); err != nil {
				rows.Close()
				return err
			}
			tx.recordInboxRow("notification", id, notification.ID, encoded)
			metadata.Notifications = append(metadata.Notifications, notification)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		metadata.NotificationDeliveries, err = issueNotificationDeliveries(ctx, tx, workspace, metadata.Notifications)
		if err != nil {
			return err
		}
		var readers *issueReadersLookup
		if editor != nil {
			editor.install(&metadata)
		} else {
			metadata.FormerMembers = s.formerMemberLookup(ctx, tx, &metadata)
			if !s.BoundedMetadataEnabled() {
				readers = s.newIssueReadersLookup(ctx, tx, workspace, storedMetadata)
				metadata.IssueReaders = readers.readers
			}
			metadata.CollaborationUpdates = collaborationUpdatesLookup(ctx, tx, workspace)
		}
		if len(fields) > 0 && !slices.Contains(fields, "projects") {
			if projectInputs != nil {
				metadata.Projects = nil
			}
			copyMutationProjects(&metadata, storedMetadata)
		}
		if stateID != "" {
			if err := lockPointWorkflow(ctx, tx, workspace, stateID, source); err != nil {
				return err
			}
			var ok bool
			nextState, ok = pointWorkflowState(&metadata, original, stateID)
			if !ok {
				return errStateNeedsInstall
			}
		}
		// A neutral edit can check the epoch before the callback and
		// take its shared lock after writing the callback's content. Team
		// and parent changes must still check before their own triggers.
		read, _ := ctx.Value(issuePointWritePolicyKey{}).(*IssueWriteAuthorizationRead)
		if priority {
			priorityInputs = &issuePriorityInputs{source: source, data: &metadata, target: target}
		}
		var finishPolicy func() error
		if read != nil && read.pointPolicyNeutral && tx.dialect != "sqlite" {
			if read.owner.store != s || read.query.Workspace != workspace {
				checked = true
				result = domain.Issue{}
				return ErrAuthForbidden
			}
			verify := func(epoch string, err error) error {
				if err == nil && epoch != read.pointEpoch {
					err = issuePointPolicyChanged(false)
				}
				if err != nil {
					result = domain.Issue{}
				}
				return beforeCommitReadError(ctx, err)
			}
			if err := verify(s.issuePointEpoch(ctx, tx, read, priorityInputs)); err != nil {
				checked = true
				return err
			}
			finishPolicy = func() error {
				checked = true
				return verify(lockAuthzEpochRow(ctx, tx, read.pointStamp.workspaceID, authzEpochShared))
			}
		} else if err := checkPolicy(); err != nil {
			return err
		}
		if priorityInputs != nil && priorityInputs.recheck {
			if err := s.checkPriorityInputs(ctx, tx, read, priorityInputs, *input.Priority); err != nil {
				result = domain.Issue{}
				return beforeCommitReadError(ctx, err)
			}
		}
		if stateID != "" {
			if err := s.prepareStateProgress(ctx, tx, workspace, &metadata, projectInputs, id, nextState); err != nil {
				return err
			}
		}
		if archive {
			if err := s.lockIssueArchive(ctx, tx, workspace, source); err != nil {
				return err
			}
			if !scope.archive.eligible(&metadata, original) {
				return ErrNoMutation
			}
		}
		if priority || archive {
			if err := s.preparePriorityProgress(ctx, tx, workspace, &metadata, projectInputs); err != nil {
				return err
			}
		}
		if sweep {
			if live, err := readMetadataStampWithCoverage(ctx, tx, workspace); err != nil {
				return err
			} else if live != sweepStamp || source != nil && source.behind.Load() {
				return errMutationCopyStale
			}
		}
		if err := tx.issueInbox.fingerprintLoaded(metadata); err != nil {
			return err
		}
		stopWorkRetry()
		err = mutate(&metadata, target)
		metadata.CollaborationUpdates = nil
		metadata.FormerMembers, metadata.IssueReaders = nil, nil
		metadata.CollaborationWork = nil
		if readers != nil && readers.err != nil {
			return readers.err
		}
		if editor != nil && editor.err != nil {
			// A budget, coverage or cancellation failure of a bounded lookup
			// the callback used; SQL errors keep the legacy warning.
			return editor.err
		}
		if metadata.ActivityHistoryError != nil {
			return metadata.ActivityHistoryError
		}
		if len(fields) > 0 {
			restoreUnlistedMetadata(&metadata, storedMetadata, fields)
		}
		if err != nil {
			if errors.Is(err, ErrNoMutation) {
				result = original
				if editLabels {
					result.Labels = target.Labels
				}
				if mutationKey != "" {
					if finishPolicy != nil {
						if err := finishPolicy(); err != nil {
							return err
						}
					}
					if receiptErr := writeChatMutationReceipt(ctx, tx, workspace, mutationActor, mutationKey, receipt); receiptErr != nil {
						return receiptErr
					}
					if commitErr := tx.Commit(); commitErr != nil {
						return commitErr
					}
				}
				return err
			}
			return err
		}
		if archive && !scope.archive.matches(original, metadata.Issues, target) {
			return ErrBoundedMetadataCoverage
		}
		if priority && (!priorityPostimage(previous, metadata.Issues, id, requestedTitle) || target.ID != id) {
			return ErrBoundedMetadataCoverage
		}
		if stateID != "" && (*scope.Payload.(domain.IssueUpdateInput).StateID != stateID ||
			!pointStatePostimage(previous, metadata.Issues, target, original, nextState)) {
			return ErrBoundedMetadataCoverage
		}
		if err := lockCallbackCycles(ctx, tx, workspace, input.CycleID, previous, metadata.Issues); err != nil {
			return err
		}
		if scope.ScheduledClose && tx.dialect != "sqlite" {
			if err := lockWorkflowTarget(ctx, tx, workspace, "states", target.State.ID); err != nil {
				return err
			}
		}
		target.Version = original.Version + 1
		target.UpdatedAt = time.Now().UTC()
		result = *target
		writeCtx := ctx
		if s.BoundedMetadataEnabled() {
			writeCtx = withIssueRecordWriteAdmission(ctx, s)
		}
		changed := make([]domain.Issue, 0, 1)
		for _, issue := range metadata.Issues {
			if !reflect.DeepEqual(previous[issue.ID], issue) {
				changed = append(changed, issue)
			}
		}
		writer := issueRowWrite{store: s, workspace: workspace, id: id, input: input}
		if err := writer.persistChanges(writeCtx, tx, prior, metadata, previous, changed); err != nil {
			return err
		}
		written, affected = writer.written, writer.affected
		if issueRenumbering(ctx) {
			if err := advanceIssueNumberSequence(ctx, tx, workspace, metadata.Issues); err != nil {
				return err
			}
		}
		for resource, items := range metadata.Activities {
			for _, item := range items {
				if head, exists := metadata.ActivityHistoryHeads[resource]; exists && item.ID == head.ID {
					delete(metadata.ActivityHistoryHeads, resource)
					if reflect.DeepEqual(head, item) {
						continue
					}
				}
				if err := writeContentRecord(writeCtx, tx, workspace, "activity", resource, item); err != nil {
					return err
				}
			}
		}
		for resource, head := range metadata.ActivityHistoryHeads {
			if head.Type != "issue.updated" || !hasIssueActivityChanges(head.Metadata) {
				continue
			}
			if err := deleteIssueActivity(ctx, tx, workspace, resource, head.ID); err != nil {
				return err
			}
		}
		metadata.ActivityHistoryLoader = nil
		metadata.ActivityHistoryError = nil
		metadata.ActivityHistoryHeads = nil
		if err := tx.writeIssueInbox(writeCtx, workspace, metadata); err != nil {
			return err
		}
		// Issue edits only touch issue records, except the progress history
		// of the projects whose scope or completion they changed and the
		// scope documents attached to an issue inherit from its team
		// (domain.Document.InheritedTeamIDs) when it moved team.
		loadedIssues := make([]domain.Issue, 0, len(previous))
		for _, issue := range previous {
			loadedIssues = append(loadedIssues, issue)
		}
		var documents []domain.Document
		if original.Team.ID != result.Team.ID {
			documents = metadata.Documents
		}
		var publication *metadataLogicalPublication
		if priority || stateID != "" || archive {
			// Project progress was staged before the callback. No image to install.
			if tx.metadataWritten {
				return ErrBoundedMetadataCoverage
			}
		} else if projectInputs != nil {
			publication, err = s.persistSelectedIssueMetadata(ctx, tx, workspace, storedMetadata, loadedIssues, metadata.Issues, documents, projectInputs)
			if publication != nil {
				defer publication.Close()
			}
		} else {
			progressMetadata, err = s.persistIssueMetadata(ctx, tx, workspace, loadedIssues, metadata.Issues, documents)
		}
		if err != nil {
			return err
		}
		if sweep && tx.dialect != "sqlite" {
			// Lock after issue, inbox and project writes, before our revision advances.
			a := smallRecordAttempt{tx: tx, workspace: workspace}
			if _, err := a.lockRootVersion(ctx, fenceLock(tx, false)); err != nil {
				return err
			}
			fields := coldPublishState{stamp: sweepStamp}
			if err := fields.readFieldVersions(ctx, tx, workspace); err != nil {
				return err
			}
			if err := fenceFieldVersions(tx, workspace, []string{"states", "teamSettings", "teams"}, fields.fieldVersions); err != nil {
				return err
			}
			if live, err := readMetadataStamp(ctx, tx, workspace); err != nil {
				return err
			} else if live != sweepStamp {
				return errMutationCopyStale
			}
		}
		metadataWritten = tx.metadataWritten
		var output *ResourceRead
		if s.BoundedMetadataEnabled() {
			output = &ResourceRead{store: s}
		}
		defer func() {
			if publicationWork != output {
				output.Close()
			}
		}()
		receipts := []domain.Issue{result, original}
		if err := projectLiveIssueLabels(ctx, tx, workspace, receipts, output); err != nil {
			return err
		}
		result = receipts[0]
		payload, before, err := issueUpdateEventFields(ctx, output, receipts[1], result, scope.Payload, webhookEnabled)
		if err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: id, Payload: payload, PreviousValues: before, CreatedAt: time.Now().UTC()}
		if output != nil {
			realtime, err = s.encodeMetadataRealtimePayload(ctx, output, payload, result, "issue.updated")
			if err != nil {
				return err
			}
		} else {
			realtime = enrichMetadataRealtimePayload(payload, result, event.Type)
		}
		if finishPolicy != nil {
			if err := finishPolicy(); err != nil {
				return err
			}
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: id, Payload: payload, PreviousValues: before, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: metadata.Workspace.ID, WorkspaceKey: workspace}); err != nil {
			return err
		}
		if mutationKey != "" {
			if scope.RebaseVersion != nil && expected != nil && *expected == original.Version {
				receipt.rebaseVersion = result.Version
			}
			if err := writeChatMutationReceipt(ctx, tx, workspace, mutationActor, mutationKey, receipt); err != nil {
				return err
			}
		}
		// The durable issue, event and progress jobs need no installation.
		// Only release the barrier before independent event numbering when
		// this attempt has no image or pending metadata work to publish.
		var afterCommit func() error
		if held && s.BoundedMetadataEnabled() && s.RecordJournalReady() &&
			publication == nil && progressMetadata == nil && !metadataWritten && len(tx.metadataCommitStamps) == 0 {
			afterCommit = func() error {
				unlock()
				return nil
			}
		}
		if err := tx.commit(afterCommit); err != nil {
			return err
		}
		publicationWork.Close()
		publicationWork = output
		if scope.RebaseVersion != nil {
			*scope.RebaseVersion = receipt.rebaseVersion
		}
		if publication != nil {
			if err := publication.Install(); err != nil {
				return err
			}
		}
		if progressMetadata != nil {
			s.installWrittenWorkspace(workspace, *progressMetadata, false, copyWrite)
		}
		if metadataWritten {
			s.dropMetadataCache(ctx, workspace)
		}
		return nil
	}
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		err := s.retryMetadataWriteWork(ctx, apply)
		if stateID != "" && errors.Is(err, errStateNeedsInstall) {
			stateID = ""
			return s.retryMetadataWriteWork(ctx, apply)
		}
		if archive && (errors.Is(err, errArchiveNeedsInstall) || errors.Is(err, errPriorityNeedsInstall)) {
			archive = false
			return s.retryMetadataWriteWork(ctx, apply)
		}
		if priority && errors.Is(err, errPriorityNeedsInstall) {
			priority = false
			return s.retryMetadataWriteWork(ctx, apply)
		}
		return err
	}, refresh)
	return s.finishIssueUpdate(ctx, workspace, id, result, written, affected, event, realtime, err)
}

// finishIssueUpdate answers an update after its last attempt: the receipt of
// a refused one, or the committed issue once its event is on its way.
func (s *SQLiteStore) finishIssueUpdate(ctx context.Context, workspace, id string, result domain.Issue, written []string, affected []domain.IssueVersion, event domain.DomainEvent, realtime json.RawMessage, err error) (domain.Issue, error) {
	projectReceipt := func(receiptErr error) (domain.Issue, error) {
		items := []domain.Issue{result}
		if projectErr := s.HideDeletedIssueLabels(ctx, workspace, items); projectErr != nil {
			return domain.Issue{}, PreWriteDatabaseError(projectErr) // Of a refused or empty edit.
		}
		return items[0], receiptErr
	}
	if errors.Is(err, ErrNoMutation) {
		return projectReceipt(nil)
	}
	if errors.Is(err, ErrIssueVersion) {
		return projectReceipt(err)
	}
	if MetadataWorkContended(err) {
		return domain.Issue{}, err
	}
	if err != nil {
		return result, err
	}
	// Servers sharing the hot cache must not serve the records or query pages
	// from before this write (a re-parented issue's old parent, say).
	s.invalidateIssueRecords(ctx, workspace, written)
	result.AffectedIssues = affected
	if sink := s.webhook(); sink != nil {
		sink(workspace, webhookEvent(ctx, event, realtime))
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: id, Payload: realtime, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), CreatedAt: event.CreatedAt})
	}
	// Return the projection from the committed transaction even when
	// publication ends the request context.
	return result, nil
}

func issueUpdateEventFields(ctx context.Context, owner *ResourceRead, original, updated domain.Issue, input any, previous bool) (payload, before []byte, err error) {
	if edit, ok := input.(domain.IssueUpdateInput); ok && edit.EditsLabels() {
		edit.LabelIDs, edit.AddedLabelsRaw, edit.RemovedLabelsRaw, edit.ClearLabels = new(labelIDs(updated.Labels)), nil, nil, nil
		input = edit
	} else if edit.EditsSubscribers() {
		input = edit.ResolvedSubscribers(updated)
	}
	if input != nil {
		payload, err = encodeOwnedMetadataValue(ctx, owner, input)
		if err != nil || !previous {
			return payload, nil, err
		}
	}
	var scratch *ResourceRead
	if owner != nil {
		scratch = &ResourceRead{store: owner.store}
		defer scratch.Close()
	}
	readFields := func(issue domain.Issue) (map[string]json.RawMessage, error) {
		raw, err := encodeOwnedMetadataValue(ctx, scratch, issue)
		if err != nil {
			return nil, err
		}
		if scratch != nil {
			work, err := issueRecordDecodeWork(ctx, raw)
			if err != nil {
				return nil, err
			}
			if err := scratch.reserve(ctx, work); err != nil {
				return nil, err
			}
		}
		var fields map[string]json.RawMessage
		err = json.Unmarshal(raw, &fields)
		return fields, err
	}
	old, err := readFields(original)
	if err != nil {
		return nil, nil, err
	}
	next, err := readFields(updated)
	if err != nil {
		return nil, nil, err
	}
	changed, previousFields := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for field, value := range next {
		if !bytes.Equal(value, old[field]) {
			changed[field] = value
			previousFields[field] = old[field]
		}
	}
	for field, value := range old {
		if _, exists := next[field]; !exists {
			changed[field] = json.RawMessage("null")
			previousFields[field] = value
		}
	}
	if input == nil {
		payload, err = encodeOwnedMetadataValue(ctx, owner, changed)
		if err != nil {
			return nil, nil, err
		}
	}
	if previous {
		before, err = encodeOwnedMetadataValue(ctx, owner, previousFields)
	}
	return payload, before, err
}
