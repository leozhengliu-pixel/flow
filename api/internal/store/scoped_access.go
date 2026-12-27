package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"
)

// BoundedMetadataEnabled describes this store, not a process environment
// variable that could change after OpenDatabase selected its representation.
func (s *SQLiteStore) BoundedMetadataEnabled() bool { return s.metadataResidency != nil }

// BoundedMetadataViewForTesting shares canonical SQL with a test fixture while
// loading only resident policy. It cannot activate a production application.
// The caller must keep the owning store alive and must not Close this view.
func (s *SQLiteStore) BoundedMetadataViewForTesting(ctx context.Context) (*SQLiteStore, error) {
	if !testing.Testing() {
		return nil, ErrBoundedMetadataCoverage
	}
	view := &SQLiteStore{db: s.db, dialect: s.dialect, maxStateBytes: s.maxStateBytes, viewer: s.viewer, workspaces: map[string]domain.Bootstrap{}, metadataResidency: newMetadataResidency(), testViewOwner: s}
	view.metadataResidency.requireCoverage = false
	if err := view.loadResidentWorkspaces(ctx); err != nil {
		return nil, err
	}
	if err := view.captureLogicalTestView(ctx, s, view.WorkspaceKeys()); err != nil {
		return nil, err
	}
	return view, nil
}

// WorkspaceMetadataScoped is a trusted internal read. The off branch is the
// exact legacy accessor. In bounded mode omitted data is unavailable, not empty
// canonical state; callers must declare their complete reference closure.
func (s *SQLiteStore) WorkspaceMetadataScoped(ctx context.Context, workspace string, scope MetadataRecordScope) (domain.Bootstrap, bool, error) {
	if !s.BoundedMetadataEnabled() {
		data, ok := s.WorkspaceMetadata(workspace)
		return data, ok, nil
	}
	data, err := s.readScopedMetadata(ctx, workspace, scope)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Bootstrap{}, false, nil
	}
	return data, err == nil, err
}

// WorkspaceMetadataFieldsScoped preserves the field-only legacy accessor.
func (s *SQLiteStore) WorkspaceMetadataFieldsScoped(ctx context.Context, workspace string, scope MetadataRecordScope, legacyFields ...string) (domain.Bootstrap, bool, error) {
	if !s.BoundedMetadataEnabled() {
		data, ok := s.WorkspaceMetadataFields(workspace, legacyFields...)
		return data, ok, nil
	}
	return s.WorkspaceMetadataScoped(ctx, workspace, scope)
}

func (s *SQLiteStore) readScopedMetadata(ctx context.Context, workspace string, scope MetadataRecordScope) (domain.Bootstrap, error) {
	return s.readScopedMetadataResult(ctx, workspace, scope, nil)
}

func (s *SQLiteStore) readScopedMetadataWithOrigin(ctx context.Context, workspace string, scope MetadataRecordScope) (domain.Bootstrap, metadataLogicalOrigin, error) {
	var origin metadataLogicalOrigin
	data, err := s.readScopedMetadataResult(ctx, workspace, scope, &origin)
	return data, origin, err
}

func (s *SQLiteStore) readScopedMetadataResult(ctx context.Context, workspace string, scope MetadataRecordScope, origin *metadataLogicalOrigin) (domain.Bootstrap, error) {
	if read, handled, err := installedMetadataReadFromContext(ctx, s, workspace); handled {
		if err != nil {
			return domain.Bootstrap{}, err
		}
		selection, err := read.Select(ctx, scope)
		if err != nil {
			return domain.Bootstrap{}, err
		}
		if origin != nil {
			*origin = selection.origin
		}
		return selection.Data, nil
	}
	s.mu.RLock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	_, installed := s.workspaces[workspace]
	s.mu.RUnlock()
	// The legacy accessor uses exact installed-map identity. SQL collations
	// and Postgres text normalization must not turn a missing key into one.
	if !installed || s.dialect == "postgres" && strings.ContainsRune(workspace, '\x00') {
		if err := ctx.Err(); err != nil {
			return domain.Bootstrap{}, err
		}
		return domain.Bootstrap{}, sql.ErrNoRows
	}
	if err := validateMetadataRecordScope(scope); err != nil {
		return domain.Bootstrap{}, err
	}
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	defer source.Release()
	if origin != nil {
		*origin = metadataLogicalOrigin{workspace: workspace, stamp: source.Stamp()}
	}
	ctx, release, err := s.admitMetadataWork(ctx, 2<<20)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	defer release()
	data, err := source.Select(ctx, scope, 2<<20)
	if errors.Is(err, ErrMetadataWorkBudget) {
		return domain.Bootstrap{}, ErrMetadataPageBudget
	}
	if err == nil {
		err = s.validateMetadataLogicalSelection(ctx, data, scope)
	}
	return data, err
}

// ProjectScopedMetadata projects declared inputs using live principal policy.
// It does not load directory or body collections implicitly. Fields requiring a
// wider reference graph must use their dedicated authorized record/page API.
func (s *SQLiteStore) ProjectScopedMetadata(ctx context.Context, workspace, principal string, key *domain.APIKey, scope MetadataRecordScope) (domain.Bootstrap, error) {
	access, err := s.ResolveAccess(ctx, workspace, principal, key)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	// The generic settings projection is deliberately narrow. Entity families
	// have dedicated authorization, reference redaction and count contracts.
	for _, field := range metadataRecordFields(scope) {
		if !slices.Contains([]string{"settings", "workspaceSettings", "identityProviders", "integrationConnections", "customEmojis"}, field) {
			return domain.Bootstrap{}, fmt.Errorf("%w: %s needs its authorized record/page adapter", ErrMetadataRecordQuery, field)
		}
	}
	// Settings also contains private posts, meetings and dashboards whose
	// projection needs entity references. Admit only explicitly reviewed keys.
	if slices.Contains(scope.Fields, "settings") {
		return domain.Bootstrap{}, fmt.Errorf("%w: settings requires reviewed point keys", ErrMetadataRecordQuery)
	}
	for _, record := range append(slices.Clone(scope.Read), scope.Write...) {
		if record.Kind == "settings" && record.ID != "applicationPolicies" {
			return domain.Bootstrap{}, fmt.Errorf("%w: settings/%s needs its authorized adapter", ErrMetadataRecordQuery, record.ID)
		}
	}
	data, origin, err := s.readScopedMetadataWithOrigin(ctx, workspace, scope)
	if err != nil {
		return domain.Bootstrap{}, err
	}
	if err := s.validateMetadataLogicalOrigin(ctx, origin, access.WorkspaceID); err != nil {
		return domain.Bootstrap{}, err
	}
	data.Viewer, data.ViewerRole = access.policy.metadata.Viewer, access.policy.metadata.ViewerRole
	if err := s.ValidateAccess(ctx, access); err != nil {
		return domain.Bootstrap{}, err
	}
	return data, nil
}

var reviewPageEvents = []string{"review.submitted", "review.commented", "review.thread_resolved", "review.written_back"}

// MutateWorkspaceScoped and its aggregate variant declare metadata inputs.
// Authorization remains in the existing middleware/callback. Off mode forwards
// the original context unchanged; no scope, verification, or flag is injected.
func (s *SQLiteStore) MutateWorkspaceScoped(ctx context.Context, workspace, event, aggregate string, payload any, scope MetadataRecordScope, mutate func(*domain.Bootstrap) error) error {
	if !s.BoundedMetadataEnabled() {
		return s.MutateWorkspace(ctx, workspace, event, aggregate, payload, mutate)
	}
	if summary, ok := s.scopedProjectSummary(ctx, workspace, event, aggregate, payload, scope); ok {
		if handled, err := s.writeProjectSummary(ctx, workspace, "", aggregate, summary, mutate); handled {
			return err
		}
		// Freeze the selection intent before a possible out-of-lock
		// preparation. A concurrent workspace switch must win over an edit.
		if session, ok := ctx.Value(projectResourceSessionKey{}).(projectResourceSession); ok && session.token != "" && session.methodAllowed != nil {
			s.mu.RLock()
			selected := s.lastWorkspaceKey == workspace
			s.mu.RUnlock()
			fallback := summaryFallback{project: aggregate}
			if selected {
				var current sql.NullString
				if err := s.db.QueryRowContext(ctx, "SELECT last_workspace_key FROM account_state WHERE id=1").Scan(&current); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if current.Valid && current.String == workspace {
					fallback.selected = true
				}
			}
			ctx = context.WithValue(ctx, summaryFallbackKey{}, fallback)
		}
	}
	return s.MutateWorkspaceScopedWithAggregate(ctx, workspace, event, payload, scope, func(data *domain.Bootstrap) (string, error) {
		return aggregate, mutate(data)
	})
}

// MutateWorkspaceScopedWithFallback keeps the full writer on cold customer
// merge and review routes. The callback performs only the local change.
func (s *SQLiteStore) MutateWorkspaceScopedWithFallback(ctx context.Context, workspace, event, aggregate string, payload any, scope MetadataRecordScope, mutate func(*domain.Bootstrap) error) error {
	if !s.BoundedMetadataEnabled() || event == "customer.merged" && (ctx.Value(expectedAuthzEpochKey{}) != nil || ctx.Value(issueFamilyAccessKey{}) != nil) {
		return s.MutateWorkspace(ctx, workspace, event, aggregate, payload, mutate)
	}
	err := s.MutateWorkspaceScoped(ctx, workspace, event, aggregate, payload, scope, mutate)
	reviewPage := errors.Is(err, ErrMetadataPageBudget) && slices.Contains(reviewPageEvents, event)
	merge := event == "customer.merged" && (errors.Is(err, ErrMetadataPageBudget) || errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, ErrMetadataRecordQuery))
	if (reviewPage || merge) && !MayHaveCommitted(err) {
		return s.MutateWorkspace(ctx, workspace, event, aggregate, payload, mutate)
	}
	return err
}

func (s *SQLiteStore) MutateWorkspaceScopedWithAggregate(ctx context.Context, workspace, event string, payload any, scope MetadataRecordScope, mutate func(*domain.Bootstrap) (string, error)) error {
	if !s.BoundedMetadataEnabled() {
		return s.MutateWorkspaceWithAggregate(ctx, workspace, event, payload, mutate)
	}
	return s.mutateWorkspaceScopedWithAggregate(ctx, workspace, event, payload, scope, mutate, nil)
}

type sharedWorkspaceSelectionKey struct{}

// WithSharedWorkspaceSelection keeps the account selection used without sign-in.
func WithSharedWorkspaceSelection(ctx context.Context, shared bool) context.Context {
	return context.WithValue(ctx, sharedWorkspaceSelectionKey{}, shared)
}

func (s *SQLiteStore) mutateWorkspaceScopedWithAggregate(ctx context.Context, workspace, event string, payload any, scope MetadataRecordScope, mutate func(*domain.Bootstrap) (string, error), profileFactory metadataOrdinalProfileFactory) (err error) {
	// Traced as a workspace mutation (slow-mutation log, stage telemetry)
	// unless a caller already traces it.
	if mutationTraceFrom(ctx) == nil {
		var trace *mutationTrace
		ctx, trace = startMutationTrace(ctx)
		defer func() { trace.report(workspace, event, err) }()
	}
	traceStart(ctx, "scoped-records")
	ctx = telemetry.WithWork(ctx, telemetry.WorkWrite)
	defer telemetry.BeginMutation(ctx, event).End()
	ctx = trackMetadataWorkDemand(metadataLogicalUnpinnedContext(ctx))
	actor, hasActor := actorFromContext(ctx)
	actor = mutationInputActor(actor)
	viewWrite, _ := ctx.Value(savedViewWriteKey{}).(*savedViewWrite)
	fallback, isSummary := ctx.Value(summaryFallbackKey{}).(summaryFallback)
	refreshActor := hasActor
	fields, fieldScoped := metadataFieldsFromContext(ctx)
	if original, selected := metadataRecordScopeFromContext(ctx); selected && !projectRecordSelectionEnabled(ctx) {
		fields, fieldScoped = metadataRecordFields(original), true
	}
	join, joining := ctx.Value(inviteLinkJoinKey{}).(inviteLinkJoin)
	joining = joining && event == "workspace_invite_link.joined"
	merge := event == "customer.merged" && len(scope.Write) == 2
	metadataOnly := joining || merge || metadataOnlyMutation(event, payload)
	legacyFieldScoped := !projectRecordSelectionEnabled(ctx) && !metadataTeamMutation(event, payload) && metadataOnly && fieldScoped
	if legacyFieldScoped && !slices.Contains(fields, "users") {
		refreshActor = false
	}
	if profileFactory == nil && refreshActor && !slices.Contains(scope.Fields, "users") {
		scope.Read = slices.DeleteFunc(slices.Clone(scope.Read), func(key RecordKey) bool {
			return key.Kind == "users" && key.ID == actor.ID
		})
		if !metadataRecordSelected(scope, "users", actor.ID, true) {
			scope.Write = append(slices.Clone(scope.Write), RecordKey{Kind: "users", ID: actor.ID})
		}
	}
	var keyInputs []RecordKey
	if event == "api_key.created" && len(scope.Read)+len(scope.Write)+1 > MetadataRecordBatchMaxKeys && slices.Contains(metadataAppendKinds(ctx), "apiKeys") {
		// Reserve the appended key's slot. Validate teams against the same
		// complete directory as an edit, retaining the requested row locks.
		keyInputs = append(slices.Clone(scope.Read), scope.Write...)
		scope.Read = slices.DeleteFunc(slices.Clone(scope.Read), func(key RecordKey) bool { return key.Kind == "teams" })
		scope.Fields = append(slices.Clone(scope.Fields), "teams")
	}
	if err := validateMetadataRecordScope(scope); err != nil {
		return err
	}
	if _, content := mutationScopeFromContext(ctx); content || UsesIssueRecordMutations(ctx) {
		return fmt.Errorf("%w: scoped metadata callback declares issue/content side effects", ErrMetadataRecordQuery)
	}
	policyFields := slices.ContainsFunc(append(metadataRecordFields(scope), metadataAppendKinds(ctx)...), func(field string) bool {
		mode := metadataResidencyFields()[field]
		return mode == "policy" || mode == "core"
	})
	policyWrite := policyFields || hasActor && (!legacyFieldScoped || slices.Contains(fields, "viewer"))
	// A selection write (WithScopedSelectionWrite) reads and writes only
	// its declared records; see selectionRefreshed below.
	selection := scopedSelectionWrite(ctx) && profileFactory == nil && !legacyFieldScoped && metadataOnly && metadataScopeResolver(ctx) == nil
	projectEdit, _ := payload.(domain.ProjectMutationInput)
	rebuildStartDate := selection && event == "project.updated" && projectEdit.StartDate != nil
	reservation := 8 << 20
	if metadataScopeResolver(ctx) != nil {
		reservation += 8 << 20
	}
	if policyWrite && selection && (!policyFields || joining) {
		// Its policy changes only through the viewer: the policy image is
		// read and derived once each at its installed size.
		reservation += s.selectionPolicyWork(workspace)
	} else if policyWrite {
		reservation += metadataPolicyBytes
	}
	if !metadataOnly {
		reservation = max(reservation, metadataLogicalExternalWork)
	}
	if s.coordinator != nil && !selection {
		reservation = max(reservation, metadataPolicyBytes+2<<20)
	}
	if profileFactory != nil {
		// Ordinal callbacks and their policy projection have independent
		// actual-cost owners; do not pre-reserve a maximum policy image.
		reservation = 8 << 20
	}
	if inputs, _ := ctx.Value(metadataTimestampInputsKey{}).(*MetadataTimestampInputs); inputs != nil {
		reservation += metadataTimestampInputBytes
	}
	ctx, finishTimestampInputs, err := s.startMetadataTimestampInputs(ctx)
	if err != nil {
		return err
	}
	defer finishTimestampInputs()
	// A whole-policy reservation (a non-selection write, up to 192 MiB) is
	// taken under the write lock, by the writer holding it, not before: held
	// while the write queued for the lock, it kept that much of the budget
	// from reads and from other writes for the whole queue wait. Nothing
	// before the lock admits work on such a write. A reservation the budget
	// has no room for fails the attempt as contention; it waits for room
	// outside the lock and runs again (below).
	lockedReservation := !selection && reservation >= 32<<20
	release := func() {}
	if !lockedReservation {
		var admitted context.Context
		admitted, release, err = s.admitMetadataWork(ctx, reservation)
		if err != nil {
			return err
		}
		ctx = admitted
	}
	defer func() { release() }()
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	ctx = WithMetadataRecords(ctx, scope)
	ctx = context.WithValue(ctx, scopedMetadataWriteKey{}, true)
	ctx, collector, callback := collectMutationAudit(ctx, workspace, mutate)
	// The caller serializes provider changes. Account audits stage only an event and audit entry.
	chat := event == "integration.updated" && len(scope.Write) == 1 && scope.Write[0].Kind == "integrationConnections" &&
		strings.HasPrefix(scope.Write[0].ID, "chat_") && slices.Equal(metadataAppendKinds(ctx), []string{"integrationConnections"})
	audit := event == "audit.code_host_account" && len(scope.Write) == 0 && slices.Equal(fields, []string{"auditLog"})
	if (chat || audit) && s.SmallRecordWritesEnabled() && legacyFieldScoped && !refreshActor && len(scope.Fields)+len(scope.Read) == 0 && ctx.Value(sharedWorkspaceSelectionKey{}) != true {
		err = s.smallRecordWrite(ctx, workspace, true, func(ctx context.Context, a *smallRecordAttempt) error {
			a.fenceRecipients, a.strictInstall = true, true
			if err := lockDocumentJournalMode(ctx, a.tx); err != nil {
				return err
			}
			if lockedReservation {
				if err := a.owner.reserve(ctx, 8<<20); err != nil {
					return err
				}
			}
			if chat {
				key, seen := scope.Write[0], false
				if inline, err := metadataFieldStoredInline(ctx, a.tx, s.dialect, workspace, key.Kind); err != nil {
					return err
				} else if inline {
					return ErrMetadataFieldInline
				}
				if err := a.owner.visitNativeID(ctx, key.Kind, key.ID, func(_ int, node metadataLogicalNode) error {
					if seen || node.cost > 2<<20 {
						return ErrMetadataFieldInline
					}
					seen = true
					return nil
				}); err != nil {
					return err
				}
				if !seen {
					// Appending allocates a position in the collection.
					if err := s.ensureScopedMetadataShape(ctx, a.tx, workspace, key.Kind, "array", a.lock, true); err != nil {
						return err
					}
				} else if err := a.lockArrayRecord(ctx, key.Kind, key.ID); err != nil {
					return err
				}
				if err := a.current(ctx); err != nil {
					return err
				}
			}
			before, err := a.source.Select(ctx, scope, 2<<20)
			if err != nil {
				return err
			}
			next := cloneBootstrap(before)
			if hasActor {
				next.Viewer = actor
			}
			id, err := callback(&next)
			if err != nil {
				return err
			}
			next.Viewer = before.Viewer
			if err := validateScopedMetadataChanges(before, next, scope); err != nil {
				return err
			}
			_, orders, err := s.prepareMetadataAppends(ctx, a.tx, workspace, before, next, scope)
			if err != nil {
				return err
			}
			if chat {
				changes, _, err := scaleRecordChanges(ctx, a.owner, before, next)
				if err != nil {
					return err
				}
				writeCtx := context.WithValue(ctx, metadataAppendOrdersKey{}, orders)
				if err := scaleWriteChanges(writeCtx, a.tx, workspace, newIssueReferences(next), changes); err != nil {
					return err
				}
			} else {
				return a.commitEvent(ctx, nil, event, id, payload)
			}
			candidate, err := a.source.Fork(ctx, before, next, scope, a.base, orders)
			if err != nil {
				return err
			}
			return a.commitEvent(ctx, candidate, event, id, payload)
		})
		if MayHaveCommitted(err) || !errors.Is(err, ErrMetadataFieldInline) && !errors.Is(err, errMutationCopyStale) {
			return err
		}
	}
	var committed domain.DomainEvent
	var display projectDisplayReceipt
	var realtime json.RawMessage
	var releaseEvent func()
	defer func() {
		if releaseEvent != nil {
			releaseEvent()
		}
	}()
	// written: an attempt committed (a work refusal after it is not rerun).
	written := false
	defer func() {
		if written {
			err = afterCommitError(err)
		}
	}()
	apply := func(ctx context.Context, prepared *residentScopedProjectEdit) error {
		display = projectDisplayReceipt{}
		if releaseEvent != nil {
			committed, realtime = domain.DomainEvent{}, nil
			releaseEvent()
			releaseEvent = nil
		}
		keepSelection := false
		scope := scope
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		traceLocked(ctx)
		defer traceUnlocked(ctx)
		if lockedReservation {
			admitted, releaseReservation, err := s.tryAdmitAdditionalMetadataWork(context.WithValue(ctx, metadataWorkLeaseKey{}, nil), reservation)
			if err != nil {
				return err
			}
			defer releaseReservation()
			ctx = admitted
		}
		if s.coordinator != nil {
			if err := s.checkResidentMutationCopy(ctx, workspace); err != nil {
				return err
			}
		}
		unbindTimestampInputs, err := s.bindMetadataTimestampInputs(ctx)
		if err != nil {
			return err
		}
		defer unbindTimestampInputs()
		logicalSource, logicalErr := s.retainMetadataLogicalSource(ctx, workspace)
		if logicalErr != nil {
			return logicalErr
		}
		defer logicalSource.Release()
		actor := mutationInputActor(actor)
		workspaceID, err := s.WorkspaceIDForKey(ctx, workspace)
		if err != nil {
			return err
		}
		role, teams, activeActor := "", []string(nil), false
		if hasActor {
			role, teams, err = s.mutationActorAccess(ctx, workspaceID, actor.ID)
			if err != nil && (event == "api_key.created" || !errors.Is(err, ErrAuthForbidden)) {
				return err
			}
			activeActor = err == nil
			if isSummary && !activeActor {
				return ErrAuthForbidden
			}
		}
		hooks, err := s.logicalWebhookNeeded(ctx, logicalSource, workspace)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		addMember := false
		if joining && hasActor && join.checkedID == workspaceID {
			join.Role, join.Added = "", false
			if tx.dialect != "sqlite" {
				if s.metadataResidency.requireCoverage {
					if err := lockDocumentJournalMode(ctx, tx); err != nil {
						return err
					}
				}
				if err := lockMembershipRows(ctx, tx, workspaceID, false, actor.ID); err != nil {
					return err
				}
			}
			if err := s.refuseErasedMember(ctx, tx, workspaceID, actor.ID); err != nil {
				return err
			}
			var status string
			err := tx.QueryRowContext(ctx, "SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?", workspaceID, actor.ID).Scan(&join.Role, &status)
			if err == nil && status != "active" {
				return ErrAuthForbidden
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			addMember = err != nil
		}
		var sessionStart, sessionEnd string
		if isSummary {
			session, ok := ctx.Value(projectResourceSessionKey{}).(projectResourceSession)
			if !ok {
				return ErrAuthForbidden
			}
			a := newSmallRecordAttempt(s, tx, nil, workspace, copyStamp{}, nil)
			if err := a.checkSummaryAccount(ctx, actor, a.shareLock); err != nil {
				return err
			}
			err = tx.QueryRowContext(ctx, "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?"+a.shareLock, tokenHash(session.token), actor.ID).Scan(&sessionStart, &sessionEnd)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrAuthForbidden
			}
			if err != nil {
				return err
			}
		}
		// Serialize collection membership as well as existing rows. This is
		// required for callbacks that allocate IDs or validate uniqueness.
		lock := ""
		if tx.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		var raw []byte
		var rootBytes int
		length := (&ResourceRead{store: s}).byteLength("data")
		if err := tx.QueryRowContext(ctx, `SELECT `+length+`,CASE WHEN `+length+`<=? THEN data ELSE NULL END FROM workspace_states WHERE workspace_key=?`+lock, MetadataRecordPageMaxBytes, workspace).Scan(&rootBytes, &raw); err != nil {
			return err
		}
		streamedScoped := rootBytes > MetadataRecordPageMaxBytes
		if streamedScoped {
			if profileFactory != nil && integrationDeliveryStreamEvent(ctx) != "" {
				root, err := s.scanMetadataInlineRoot(ctx, tx, workspace, int64(rootBytes))
				if err != nil {
					return err
				}
				defer root.Close()
				ctx = withMetadataInlineRootCapture(ctx, root)
			}
			if _, _, err := s.readInlineResidentRoot(ctx, tx, workspace, rootBytes, false); err != nil {
				return err
			}
		} else {
			if raw == nil {
				return ErrMetadataPageBudget
			}
			if _, _, err := residentMetadataRoot(raw); err != nil {
				return err
			}
		}
		if s.metadataResidency.requireCoverage {
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				return err
			}
		}
		baseStamp, takeViewer, err := s.viewerStamp(ctx, tx, workspace)
		if err != nil {
			return err
		}
		exactSource := baseStamp == logicalSource.Stamp()
		if (s.coordinator != nil || isSummary) && logicalSource.behind.Load() {
			return errMutationCopyStale
		}
		if !exactSource {
			if joining || isSummary || s.coordinator != nil || rebuildStartDate && s.metadataResidency.requireCoverage {
				return errMutationCopyStale
			}
			if viewWrite != nil || merge {
				recordTransactionConflict(ctx, tx.dialect, ErrConcurrentWrite, false)
				return ErrConcurrentWrite
			}
		}
		if isSummary {
			// The locked root and matching stamp cover the duration setting.
			// The commit flush checks the earlier deadline again.
			policy, err := logicalSource.Select(ctx, MetadataRecordScope{Read: []RecordKey{{"workspaceSettings", "sessionDurationDays"}}}, metadataPolicyBytes)
			if err != nil {
				return err
			}
			days := policy.WorkspaceSettings.SessionDurationDays
			if days < 1 {
				days = 30
			}
			tx.familyDeadline, err = sessionDeadline(sessionStart, sessionEnd, time.Duration(days)*24*time.Hour)
			if err != nil || !time.Now().Before(tx.familyDeadline) {
				return ErrAuthForbidden
			}
		}
		if joining && slices.Contains(scope.Fields, "members") {
			// Only an empty team directory needs development initialization.
			index, _, _ := metadataLogicalField("teamMembers")
			n, _, err := metadataLogicalCollectionSize(ctx, logicalSource.fields[index])
			if err != nil {
				return err
			}
			if n == 0 {
				scope.Fields = append(slices.Clone(scope.Fields), "teams", "teamMembers")
				ctx = WithMetadataRecords(ctx, scope)
			}
		}
		var viewInputs *ResourceRead
		if viewWrite != nil {
			err := viewWrite.validateAccess(ctx, s, tx, workspace, workspaceID, actor.ID, baseStamp)
			if errors.Is(err, ErrResourceAccessChanged) && viewWrite.auth.Reauthorize != nil {
				// Other writes changed the authorization while this one
				// waited for the lock. Decide again under the lock, where it
				// cannot change, rather than queue for the lock once more.
				traceMark(ctx, "view-reauthorize")
				fresh, reauthErr := viewWrite.auth.Reauthorize()
				switch {
				case reauthErr != nil:
					err = reauthErr
				case fresh == nil:
					err = ErrAuthForbidden
				default:
					fresh.Reauthorize = nil // once per attempt
					viewWrite.auth = fresh
					err = viewWrite.validateAccess(ctx, s, tx, workspace, workspaceID, actor.ID, baseStamp)
				}
			}
			if err != nil {
				return err
			}
		}
		if viewWrite != nil || merge {
			viewInputs = &ResourceRead{store: s}
			defer viewInputs.Close()
			// apply owns the generation throughout this attempt.
			if err := logicalSource.Retain(); err != nil {
				return err
			}
			viewInputs.source = logicalSource
			if merge {
				scope, err = customerMergeRecords(ctx, viewInputs, scope)
			} else {
				scope, err = viewWrite.selectRecords(ctx, viewInputs, scope, actor.ID)
			}
			if err != nil {
				return err
			}
			if merge && tx.dialect != "sqlite" {
				// Match project edits by locking the selection before the account write.
				keys := append(slices.Clone(scope.Read), scope.Write...)
				if _, err := lockRecordRows(ctx, tx, workspace, keys, true); err != nil {
					return err
				}
			}
			ctx = WithMetadataRecords(ctx, scope)
			// This callback owns no issue/content inputs. Preserve the
			// untouched SQL root with the existing streamed delta writer,
			// including when the root is small but split collections are large.
			streamedScoped = true
		}
		var candidate *metadataLogicalSource
		if profileFactory != nil {
			attempt, err := s.applyMetadataOrdinalProfile(ctx, tx, workspace, workspaceID, event,
				payload, logicalSource, actor, hasActor, activeActor, role, teams, hooks, profileFactory, callback)
			if err != nil {
				return err
			}
			candidate, committed, realtime, releaseEvent = attempt.candidate, attempt.event, attempt.realtime, attempt.release
			defer func() {
				if candidate != nil {
					candidate.Release()
				}
			}()
		} else {
			// An append collection the stored root keeps inline has no rows
			// to append to: the callback gets it whole and it is persisted
			// as a complete inline field, as the literal writer does.
			if kinds := metadataAppendKinds(ctx); len(kinds) != 0 {
				inlineKinds, err := s.inlineMetadataFields(ctx, tx, workspace, kinds...)
				if err != nil {
					return err
				}
				if len(inlineKinds) != 0 {
					scope.Fields = append(slices.Clone(scope.Fields), inlineKinds...)
					ctx = WithMetadataRecords(ctx, scope)
					ctx = context.WithValue(ctx, metadataAppendKindsKey{}, slices.DeleteFunc(slices.Clone(kinds), func(kind string) bool {
						return slices.Contains(inlineKinds, kind)
					}))
				}
			}
			loadScope, inlineFields, inputLimit, releaseInline, err := s.prepareScopedInlineSelection(ctx, tx, workspace, logicalSource, scope)
			if joining && err == ErrMetadataWorkBudget && slices.Contains(scope.Fields, "users") {
				join.Full = true
				return ErrNoMutation
			}
			if err != nil {
				return err
			}
			defer releaseInline()
			if viewWrite != nil {
				inputLimit, err = viewInputs.savedViewInputLimit(ctx, loadScope, inputLimit)
				if err != nil {
					return err
				}
			}
			streamedScoped = streamedScoped || len(keyInputs) != 0 || len(inlineFields) != 0 || len(scope.Fields) > 0 && slices.Contains([]string{"project.updated", "label_group.updated", "api_key.updated"}, event)
			usernameWrite := event == "user_settings.updated" || event == "workspace_member.username_updated"
			usernameDirectory := usernameWrite && slices.Equal(scope.Fields, userSettingsUsernameScope.Fields) && len(scope.Read)+len(scope.Write) == 0
			// Joins need the complete directory even when the members array
			// is empty and split. The invite setting sorts after all its fields.
			if !streamedScoped && (usernameDirectory || joining && slices.Contains(scope.Fields, "users")) {
				if tx.dialect != "sqlite" {
					if err := lockMetadataFields(ctx, tx, workspace, slices.Clone(scope.Fields)); err != nil {
						return err
					}
					if joining {
						if _, err := lockRecordRows(ctx, tx, workspace, scope.Read, true); err != nil {
							return err
						}
					}
				}
				streamedScoped = true
			}
			if prepared != nil && (!exactSource || !prepared.matches(ctx, logicalSource, loadScope, role, teams, activeActor)) {
				prepared.before, prepared.next, prepared.validationBefore = domain.Bootstrap{}, domain.Bootstrap{}, domain.Bootstrap{}
				prepared = nil
			}
			var before domain.Bootstrap
			if prepared != nil {
				before = prepared.before
			} else {
				inputCtx := ctx
				if slices.Contains(reviewPageEvents, event) {
					inputCtx = context.WithValue(ctx, scopedReviewInputKey{}, true)
				}
				before, err = logicalSource.Select(inputCtx, loadScope, inputLimit)
				if err != nil {
					return err
				}
			}
			storageBefore := before
			if !streamedScoped {
				storageBefore, err = s.decodeWorkspaceMetadata(ctx, workspace, raw, tx)
				if err != nil {
					return err
				}
			} else if tx.dialect != "sqlite" && len(scope.Write) > 0 && slices.Contains([]string{"project.updated", "label_group.updated", "api_key.updated"}, event) {
				if _, err := lockRecordRows(ctx, tx, workspace, scope.Write[:1], true); err != nil {
					return err
				}
			}
			if before.Workspace.ID != workspaceID {
				return ErrResourceAccessChanged
			}
			eventSource := logicalSource
			if !metadataOnly {
				eventSource, err = s.hydrateMetadataLogicalSource(ctx, tx, logicalSource, workspace)
				if err != nil {
					return err
				}
				defer eventSource.Release()
			}
			callbackSource := eventSource
			refreshComplete := !legacyFieldScoped || slices.Contains(fields, "users")
			selectionRefreshed := false
			if selection && refreshComplete {
				// The workspace-wide refresh runs before the callback, against
				// the installed users directory, and the installed records'
				// display references were refreshed against that directory
				// when they were written or loaded: it would change no record
				// outside the selection, whose own references
				// refreshDisplayReferences(&next) refreshes. That holds when
				// the write then changes the directory too (the actor's entry
				// from their account): the pass refreshed against the
				// directory as it was, read every record of eight
				// collections and compared each pair again (70 MB of spool
				// for 2000 projects).
				refreshComplete, selectionRefreshed = false, true
			}
			if refreshComplete {
				callbackSource, err = eventSource.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
					base := metadataAggregateNode(metadataAggregateStoredNode{node})
					if legacyFieldScoped && !slices.Contains(fields, name) {
						return base, false, nil
					}
					refreshed := metadataAggregateRefreshField(eventSource, name, base)
					_, changed := refreshed.(metadataAggregateRefreshCollection)
					return refreshed, changed, nil
				})
				if err != nil {
					return err
				}
				defer callbackSource.Release()
			}
			traceMark(ctx, "refresh")
			if !metadataOnly {
				callbackSource, err = refreshMetadataLogicalIssueReferences(ctx, callbackSource)
				if err != nil {
					return err
				}
				defer callbackSource.Release()
			}
			if resolve := metadataScopeResolver(ctx); resolve != nil {
				keys, err := resolve(cloneBootstrap(before))
				if err != nil {
					return err
				}
				scope, err = extendMetadataReadScope(scope, keys)
				if err != nil {
					return err
				}
				ctx = WithMetadataRecords(ctx, scope)
				if !streamedScoped {
					storageBefore, err = s.decodeWorkspaceMetadata(ctx, workspace, raw, tx)
					if err != nil {
						return err
					}
				}
				loadScope = scope
				loadScope.Fields = append(slices.Clone(scope.Fields), inlineFields...)
				before, err = logicalSource.Select(ctx, loadScope, inputLimit)
				if err != nil {
					return err
				}
				if before.Workspace.ID != workspaceID {
					return ErrResourceAccessChanged
				}
			}
			// Both username writers select the whole directory. Check it
			// before runScopedMetadataCallback refreshes the request actor.
			// Settings edits without a username use a separate point writer.
			if hasActor && usernameWrite && erasedProfileActor(event, &before, actor.ID) {
				return ErrAuthForbidden
			}
			var next, validationBefore domain.Bootstrap
			var aggregate string
			if prepared != nil {
				next, validationBefore, aggregate = prepared.next, prepared.validationBefore, prepared.aggregate
				if prepared.callbackErr != nil {
					return prepared.callbackErr
				}
			} else {
				next, err = callbackSource.Select(ctx, loadScope, inputLimit)
				if err != nil {
					return err
				}
				validationBefore = before
				actorState := scopedMetadataActor{actor: actor, hasActor: hasActor, refreshActor: refreshActor, role: role, teams: teams, active: activeActor}
				revalidated := metadataScopeResolver(ctx) != nil || refreshComplete || selectionRefreshed
				aggregate, err = s.runScopedMetadataCallback(ctx, tx, workspace, &next, &validationBefore, actorState, revalidated, callback, nil)
				if err != nil {
					return err
				}
			}
			if joining {
				const total = "SELECT COALESCE(SUM(total),0) FROM issue_scope_counts WHERE workspace_key=? AND scope_type='workspace' AND scope_id=''"
				if err := tx.QueryRowContext(ctx, total, workspace).Scan(&join.Count); err != nil {
					return err
				}
				if addMember {
					if join.Role, err = s.addInviteLinkMember(ctx, tx, workspaceID, workspace, actor.ID); err != nil {
						return err
					}
					join.Added = true
				}
			}
			traceMark(ctx, "callback")
			// Managed hook removals require the locked workspace revision.
			if event == "webhook.updated" && aggregate == "application_webhooks" && (!exactSource || logicalSource.behind.Load()) {
				return errMutationCopyStale
			}
			if fallback.selected && aggregate == fallback.project && activeActor && refreshActor && before.Viewer.ID != "" {
				// Leave the live actor in the callback, audit and event context.
				// A missing directory entry is appended as usual. An existing
				// entry with stale profile data still needs the original repair.
				users := before.Users
				existing := slices.ContainsFunc(users, func(u domain.User) bool { return u.ID == actor.ID })
				if !existing {
					users = next.Users
				}
				matched := false
				for _, u := range users {
					if u.ID != actor.ID {
						continue
					}
					if matched || !resourceWireEqual(u, actor) {
						matched = false
						break
					}
					matched = true
				}
				if matched && (before.Viewer.ID != actor.ID || resourceWireEqual(before.Viewer, actor)) && resourceWireEqual(next.Viewer, actor) {
					keepSelection = true
				}
			}
			if legacyFieldScoped && !slices.Contains(fields, "viewer") {
				next.Viewer = before.Viewer
			}
			// A summary switch or profile repair still persists its selection,
			// but like any edit it only fills a vacant viewer.
			restoreStoredViewer(ctx, takeViewer, before.Viewer, &next.Viewer)
			writeScope, appendOrders, err := s.prepareMetadataAppends(ctx, tx, workspace, before, next, scope)
			if err != nil {
				return err
			}
			if tx.dialect != "sqlite" && len(keyInputs) != 0 {
				// apiKeys sorts before teams, users and workspaceSettings.
				if _, err := lockRecordRows(ctx, tx, workspace, keyInputs, true); err != nil {
					return err
				}
			}
			if err := validateScopedMetadataChanges(validationBefore, next, writeScope); err != nil {
				return err
			}
			if err := validateScopedInlineMetadataChanges(ctx, validationBefore, next, writeScope, inlineFields, appendOrders); err != nil {
				return err
			}
			var dateProject *domain.Project
			if rebuildStartDate {
				index := slices.IndexFunc(next.Projects, func(project domain.Project) bool { return project.ID == aggregate })
				if index < 0 {
					return ErrMetadataRecordQuery
				}
				dateProject = &next.Projects[index]
			}
			output := &ResourceRead{store: s}
			defer output.Close()
			// One display object is read back as a single value, so it keeps
			// the page limit. The other complete fields are read in pages.
			paged := !streamedScoped && (!completeSettingsWrite(scope) || slices.Contains(scope.Fields, "projectDisplayDefault"))
			root, shapes, _, err := splitMetadataImage(ctx, output, reflect.ValueOf(next), paged)
			if err != nil {
				return err
			}
			for _, field := range metadataRecordFields(writeScope) {
				value := root[field]
				if shapes[field] == "" && len(value) > 2 && (value[0] == '[' || value[0] == '{') && metadataResidencyFields()[field] != "core" {
					if !slices.Contains(scope.Fields, field) && !slices.Contains(inlineFields, field) {
						return fmt.Errorf("%w: unsplittable callback output %s", ErrMetadataRecordQuery, field)
					}
					streamedScoped = true
				}
			}
			output.Close()
			payloadRaw, releasePayload, err := s.encodeMetadataMutationPayload(ctx, payload)
			if err != nil {
				return err
			}
			defer func() {
				if releasePayload != nil {
					releasePayload()
				}
			}()
			committed = domain.DomainEvent{ID: idgen.New("evt_"), Type: event, AggregateID: aggregate, Payload: payloadRaw, CreatedAt: time.Now().UTC()}
			beforeImage := metadataAggregateImage{Source: eventSource, Selected: &before, Scope: scope}
			afterImage := metadataAggregateImage{Source: callbackSource, Selected: &next, Scope: writeScope}
			forkScope := writeScope
			forkScope.Fields = append(slices.Clone(writeScope.Fields), inlineFields...)
			if selectionRefreshed && event == "project.updated" && hasActor && reflect.DeepEqual(before.Users, next.Users) {
				// The actor was a point input. Share the unchanged directory.
				forkScope.Write = slices.DeleteFunc(slices.Clone(forkScope.Write), func(key RecordKey) bool {
					return key.Kind == "users" && key.ID == actor.ID
				})
			}
			fork := func() (*metadataLogicalSource, error) {
				return callbackSource.Fork(ctx, before, next, forkScope, logicalSource.Stamp(), appendOrders)
			}
			var cascade *metadataLogicalSource
			if viewWrite != nil && viewWrite.erase && len(scope.Read)+len(scope.Write) > MetadataRecordBatchMaxKeys {
				// Resolve aggregate collisions against the whole logical
				// postimage when the cascade exceeds a point overlay's limit.
				cascade, err = fork()
				if err != nil {
					return err
				}
				defer func() {
					if cascade != nil {
						cascade.Release()
					}
				}()
				beforeImage = metadataAggregateImage{Source: eventSource}
				afterImage = metadataAggregateImage{Source: cascade}
			}
			eventPublication, err := s.prepareMetadataAggregatePublication(ctx, beforeImage, afterImage, eventAggregateRef(event, aggregate), hooks && s.webhookConfigured(), payloadRaw, event)
			if err != nil {
				return err
			}
			traceMark(ctx, "publication")
			ownedPayload := releasePayload
			releaseEvent = func() {
				eventPublication.Close()
				ownedPayload()
			}
			releasePayload = nil
			committed.PreviousValues = eventPublication.PreviousValues
			realtime = eventPublication.RealtimePayload
			diff := &ResourceRead{store: s}
			defer diff.Close()
			recordBefore := before
			// The callback and event keep the pre-rebuild progress histories.
			// Rebuild only the edited project before persisting its row.
			if dateProject != nil {
				recordBefore.Projects = slices.Clone(before.Projects)
				rebuildCtx := withLegacyMetadataDeltaReadBudget(ctx, diff)
				if err := s.rebuildScopedProjectStartDate(rebuildCtx, tx, workspace, logicalSource, recordBefore.Projects, dateProject); err != nil {
					return err
				}
			}
			// Complete fields use the proven delta writer. Point records are
			// written separately so a deletion never scans the whole collection.
			complete := cloneBootstrap(next)
			persistBefore := storageBefore
			left, logicalBefore, right := reflect.ValueOf(&persistBefore).Elem(), reflect.ValueOf(&before).Elem(), reflect.ValueOf(&complete).Elem()
			for _, field := range persistedMetadataFields() {
				if field.name == "viewer" || slices.Contains(scope.Fields, field.name) {
					left.Field(field.index).Set(logicalBefore.Field(field.index))
				} else {
					right.Field(field.index).Set(left.Field(field.index))
				}
			}
			inputCtx := context.WithValue(ctx, scopedMetadataImportInputsKey{}, scopedMetadataImportInputs{data: &next, scope: writeScope})
			if field := eventPublication.scopedField; field != "" {
				inputCtx = context.WithValue(inputCtx, scopedEventFieldKey{}, scopedEventField{eventID: committed.ID, field: field})
			}
			if streamedScoped {
				if err := s.deleteLateWebhookFailures(ctx, tx, workspace, event, &persistBefore, &complete); err != nil {
					return err
				}
				if err := s.persistScopedCompleteFields(ctx, tx, workspace, &persistBefore, &complete, scope, inlineFields); err != nil {
					return err
				}
				inputCtx = context.WithValue(inputCtx, scopedMetadataPersistedKey{}, true)
			}
			if keepSelection {
				inputCtx = context.WithValue(inputCtx, preserveSummarySelectionKey{}, true)
			}
			if err := s.persistWorkspaceTx(inputCtx, tx, workspace, &persistBefore, &complete, nil, &committed, nil); err != nil {
				return err
			}
			changes, _, err := scaleRecordChanges(ctx, diff, recordBefore, next)
			if err != nil {
				return err
			}
			changes = slices.DeleteFunc(changes, func(change metadataRecordChange) bool {
				if slices.Contains(scope.Fields, change.field) {
					return true
				}
				if slices.Contains(inlineFields, change.field) {
					return true
				}
				// The resolved callback was checked against its refreshed input.
				// Reference-only changes to read records enrich events but must
				// not rewrite canonical rows, as on the legacy delta path.
				return metadataScopeResolver(ctx) != nil && !metadataRecordSelected(writeScope, change.field, change.key, true)
			})
			for index := range changes {
				change := &changes[index]
				defaultedSettings := event == "notification_preferences.updated" && change.field == "notificationPreferences" ||
					event == "user_settings.scim_profile" && change.field == "userSettings"
				if defaultedSettings && change.key == aggregate && !change.drop && !change.insert {
					// The installed view may synthesize defaults for a new
					// member. An absent row is the first write, not a delete race.
					stored, err := lockMetadataRecords(ctx, tx, workspace, change.field, []string{change.key})
					if err != nil {
						return err
					}
					if _, ok := stored[change.key]; !ok {
						change.insert, change.base = true, nil
					}
				}
				field, _, typed := metadataRecordType(change.field)
				isMap := typed && reflect.TypeFor[domain.Bootstrap]().Field(field.index).Type.Kind() == reflect.Map || change.field == "workspaceSettings"
				actorInsert := refreshActor && change.field == "users" && change.key == actor.ID
				_, appended := appendOrders[metadataRecordKey{field: change.field, key: change.key}]
				if change.insert && !isMap && !actorInsert && !appended {
					return fmt.Errorf("%w: point creation requires a complete field or a dedicated creation writer", ErrMetadataRecordQuery)
				}
				if change.insert && (actorInsert || appended) {
					if err := s.ensureScopedMetadataShape(ctx, tx, workspace, change.field, "array", lock, streamedScoped); err != nil {
						return err
					}
				}
				if change.insert && isMap {
					if err := s.ensureScopedMetadataShape(ctx, tx, workspace, change.field, "map", lock, streamedScoped); err != nil {
						return err
					}
				}
			}
			writeCtx := ctx
			if len(appendOrders) > 0 {
				writeCtx = context.WithValue(ctx, metadataAppendOrdersKey{}, appendOrders)
			}
			if err := scaleWriteChanges(writeCtx, tx, workspace, newIssueReferences(next), changes); err != nil {
				return err
			}
			if selectionRefreshed && event == "project.updated" && activeActor && refreshActor && projectEdit.Summary != nil && len(inlineFields) == 0 {
				display = scopedProjectDisplay(workspace, aggregate, actor, &next, changes)
			}
			traceMark(ctx, "persist")
			if cascade != nil {
				candidate, cascade = cascade, nil
			} else {
				candidate, err = fork()
				if err != nil {
					return err
				}
			}
			merged, err := metadataLogicalMergedPostimage(ctx, candidate, changes)
			candidate.Release()
			if err != nil {
				return err
			}
			candidate = merged
			for _, name := range inlineFields {
				index, _, _ := metadataLogicalField(name)
				adjusted, err := s.persistMetadataLogicalInlinePostimage(ctx, tx, workspace, name,
					candidate, logicalSource.fields[index], candidate.fields[index])
				if err != nil {
					candidate.Release()
					return err
				}
				candidate.Release()
				candidate = adjusted
			}
			merged, err = metadataLogicalCompletePostimage(ctx, candidate, next, complete, scope)
			candidate.Release()
			if err != nil {
				return err
			}
			candidate = merged
			if selectionRefreshed && event == "project.updated" && !slices.Contains(inlineFields, "projects") {
				if err := keepScopedProjectIndex(ctx, logicalSource, candidate, next.Projects, changes); err != nil {
					candidate.Release()
					return err
				}
			}
			if !metadataOnly {
				installed, stripErr := metadataLogicalInstalledCandidate(ctx, candidate)
				candidate.Release()
				if stripErr != nil {
					return stripErr
				}
				candidate = installed
			}
			defer func() {
				if candidate != nil {
					candidate.Release()
				}
			}()
			traceMark(ctx, "fork")
			if callbackSource != eventSource {
				if err := s.persistMetadataLogicalRefresh(ctx, tx, workspace, eventSource, callbackSource, scope, candidate); err != nil {
					return err
				}
			}
		}
		if profileFactory != nil {
			// The final root write consumed the preimage capture. Publication
			// must validate the new SQL root, even when its size is unchanged.
			ctx = context.WithValue(ctx, metadataInlineRootCaptureKey{}, (*metadataInlineRoot)(nil))
			publication, err := s.prepareLegacyResidentPublication(ctx, tx, workspace, candidate, baseStamp, exactSource, true)
			traceMark(ctx, "ordinal-resident-publication")
			if err != nil {
				return err
			}
			candidate = nil
			defer publication.Close()
			if err := s.commitOrMark(tx, workspace); err != nil {
				return err
			}
			written = true
			traceMark(ctx, "ordinal-commit")
			if installErr := publication.Install(); installErr != nil {
				s.noteMissedInstall(ctx, workspace, installErr)
			}
			traceMark(ctx, "ordinal-install")
			return nil
		}
		traceMark(ctx, "persist-refresh")
		capture := tx.captureMetadataCommitStampFrom(workspace, baseStamp)
		var policy domain.Bootstrap
		var cost int
		if policyWrite {
			// Check the candidate policy before commit, without asking the
			// transaction's not-yet-flushed journal to certify itself.
			probe := &SQLiteStore{db: s.db, dialect: s.dialect, metadataResidency: newMetadataResidency()}
			probe.metadataResidency.requireCoverage = false
			policy, _, cost, err = probe.readResidentWorkspace(ctx, tx, workspace)
			if err != nil {
				return err
			}
			policy, cost, err = s.metadataLogicalPolicy(ctx, candidate)
			if err != nil {
				return err
			}
			s.metadataResidency.mu.Lock()
			total := cost
			for key, bytes := range s.metadataResidency.policy {
				if key != workspace {
					total += bytes
				}
			}
			limit := s.metadataResidency.policyLimit
			s.metadataResidency.mu.Unlock()
			if total > limit {
				return ErrMetadataWorkBudget
			}
		}
		traceMark(ctx, "policy")
		if err := candidate.setStamp(baseStamp); err != nil {
			return err
		}
		if err := s.commitOrMark(tx, workspace); err != nil {
			return err
		}
		written = true
		if event == "project.updated" {
			recordProjectJournalCommit(ctx, workspaceID, actor.ID, committed)
		}
		traceMark(ctx, "commit")
		finalStamp, ready := capture.result()
		if !ready {
			s.noteMissedInstall(ctx, workspace, ErrBoundedMetadataCoverage)
			return nil
		}
		behind := capture.behind || logicalSource.lacksCommit(baseStamp) || exactSource && !capture.verified(s, workspace) && !s.committedStampCurrent(ctx, workspace, finalStamp)
		candidate.stampCommitted(finalStamp, exactSource, behind, capture.confirmed)
		if policyWrite {
			// The writeMu serializes policy cost changes in this store. The
			// precommit check guarantees installation fits after commit too.
			if err := s.installResidentPolicySource(workspace, policy, finalStamp, 0, cost, !keepSelection, candidate); err != nil {
				s.noteMissedInstall(ctx, workspace, err)
				return nil
			}
			candidate = nil
			return nil
		}
		s.installMetadataLogicalSourceTimed(ctx, workspace, candidate, !keepSelection)
		candidate = nil
		s.mu.Lock()
		s.forgetCopyRevisionLocked(workspace)
		s.mu.Unlock()
		return nil
	}
	if selection && viewWrite == nil {
		// The installed generation's resident image, taken before the lock:
		// the selection and the fork read the IDs only of the records it
		// stores at the selected ordinals (resident_record_ordinals.go).
		ctx = s.withInstalledRecordOrdinals(ctx, workspace)
	}
	refresh := s.refreshConflictedLogicalMetadata(ctx, workspace)
	if (viewWrite != nil || merge) && s.coordinator == nil {
		refresh = func(error) error { return PreWriteDatabaseError(s.refreshCoordinatedSource(ctx, workspace)) }
	} else if profileFactory != nil && integrationDeliveryStreamEvent(ctx) != "" {
		refresh = s.refreshIntegrationDeliveryConflict(ctx, workspace)
	}
	// An attempt the work budget refused for want of room (concurrent work
	// held it) committed nothing: it runs again once the budget has room for
	// it (work_retry.go), as the other writers' attempts do, instead of
	// answering 503 at once.
	workDeadline := time.Now().Add(time.Duration(metadataWorkRetryWait.Load()))
	for {
		attemptCtx, demand := withMetadataWorkDemand(ctx)
		err = s.scopedMutationAttempts(attemptCtx, workspace, event, selection, scope, actor, hasActor, refreshActor, callback, apply, refresh)
		if written || !MetadataWorkContended(err) || !s.awaitMetadataWork(ctx, demand, workDeadline) {
			break
		}
		traceMark(ctx, "work-wait")
	}
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(collector.pending) != 0 {
		return fmt.Errorf("scoped mutation left uncommitted audit entries")
	}
	s.dropMetadataCache(ctx, workspace)
	// Publication owns a separate reservation and may synchronously start
	// another mutation after this operation has installed its source.
	release()
	s.publishMutation(ctx, workspace, committed, realtime)
	if display.actor != "" && written {
		if plan, _ := ctx.Value(postCommitPlanKey{}).(*PostCommitPlan); plan != nil && plan.event == event {
			plan.projectDisplay = display
		}
	}
	return nil
}

// scopedMutationAttempts runs the scoped writer's attempts (apply) with
// their conflict refresh.
func (s *SQLiteStore) scopedMutationAttempts(ctx context.Context, workspace, event string, selection bool, scope MetadataRecordScope, actor domain.User, hasActor, refreshActor bool,
	callback func(*domain.Bootstrap) (string, error), apply func(context.Context, *residentScopedProjectEdit) error, refresh func(error) error) error {
	return s.scopedWriterAttempts(ctx, workspace, true, fullMutationAttempts, func(ctx context.Context) error {
		var prepared *residentScopedProjectEdit
		if selection && event == "project.updated" && len(metadataAppendKinds(ctx)) == 0 && ctx.Value(metadataTimestampOperationKey{}) == nil {
			var err error
			prepared, err = s.prepareResidentScopedProject(ctx, workspace, scope, actor, hasActor, refreshActor, callback)
			if err != nil {
				return err
			}
			if prepared != nil {
				defer prepared.close()
				ctx = withResidentRecordOrdinals(ctx, prepared.image)
				if hook := residentWriteBeforeCommit.Load(); hook != nil {
					(*hook)()
				}
			}
		}
		if s.coordinator != nil {
			return s.coordinator.WithWorkspaceLock(ctx, workspace, func() error { return apply(ctx, prepared) })
		}
		return apply(ctx, prepared)
	}, refresh)
}

type summaryFallbackKey struct{}
type summaryFallback struct {
	project  string
	selected bool
}
type preserveSummarySelectionKey struct{}

type scopedMetadataWriteKey struct{}

type scopedMetadataPersistedKey struct{}

func scopedMetadataAlreadyPersisted(ctx context.Context) bool {
	persisted, _ := ctx.Value(scopedMetadataPersistedKey{}).(bool)
	return persisted
}

func validateScopedMetadataChanges(before, after domain.Bootstrap, scope MetadataRecordScope) error {
	if after.Issues != nil || after.Comments != nil || after.Activities != nil || after.Notifications != nil || after.NotificationDeliveries != nil {
		return ErrMetadataRecordQuery
	}
	left, right := reflect.ValueOf(&before).Elem(), reflect.ValueOf(&after).Elem()
	for _, field := range changedMetadataFields(before, after) {
		if field.name == "viewer" || slices.Contains(scope.Fields, field.name) {
			continue
		}
		a, b := left.Field(field.index), right.Field(field.index)
		if field.name == "workspaceSettings" {
			for i := 0; i < a.NumField(); i++ {
				if metadataValueEqual(a.Field(i), b.Field(i)) {
					continue
				}
				key := strings.Split(a.Type().Field(i).Tag.Get("json"), ",")[0]
				if !metadataRecordSelected(scope, field.name, key, true) {
					return fmt.Errorf("%w: undeclared write %s/%s", ErrMetadataRecordQuery, field.name, key)
				}
			}
			continue
		}
		if !rebaseableMetadataField(field, a.Type()) {
			return fmt.Errorf("%w: undeclared field %s", ErrMetadataRecordQuery, field.name)
		}
		old, next := newMetadataCollection(field, a), newMetadataCollection(field, b)
		keys := append(scopedCollectionKeys(old), scopedCollectionKeys(next)...)
		for _, id := range keys {
			x, xOK := old.record(id)
			y, yOK := next.record(id)
			if xOK == yOK && (!xOK || metadataValueEqual(x, y)) {
				continue
			}
			if !metadataRecordSelected(scope, field.name, id, true) {
				return fmt.Errorf("%w: undeclared write %s/%s", ErrMetadataRecordQuery, field.name, id)
			}
		}
		if a.Kind() == reflect.Slice {
			// A point selection cannot express collection reordering.
			previous := []string{}
			current := []string{}
			for _, id := range scopedCollectionKeys(old) {
				if _, exists := next.record(id); exists {
					previous = append(previous, id)
				}
			}
			for _, id := range scopedCollectionKeys(next) {
				if _, exists := old.record(id); exists {
					current = append(current, id)
				}
			}
			if !slices.Equal(previous, current) {
				return ErrMetadataRecordQuery
			}
		}
	}
	return nil
}

func scopedCollectionKeys(collection metadataCollection) []string {
	keys := make([]string, 0, len(collection.ids))
	for key := range collection.ids {
		keys = append(keys, key)
	}
	if collection.isMap() {
		slices.Sort(keys)
	} else {
		slices.SortFunc(keys, func(a, b string) int { return collection.ids[a] - collection.ids[b] })
	}
	return keys
}

// ScanMetadataRecords is a trusted, snapshot-consistent reader for exports and
// background jobs. Each callback owns at most one record hydration page; retaining pages
// defeats the contract. It never accumulates records between callbacks.
func (s *SQLiteStore) ScanMetadataRecords(ctx context.Context, workspace, kind string, visit func(RecordBatch) error) error {
	if workspace == "" || !validMetadataKey(RecordKey{Kind: kind}) || visit == nil {
		return ErrMetadataRecordQuery
	}
	if _, ok := metadataFieldByName(kind); !ok {
		return ErrMetadataRecordQuery
	}
	ctx, release, err := s.admitMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return scanMetadataHeaders(ctx, tx, workspace, kind, func(key RecordKey, _ int64) error {
		batch, err := s.readCanonicalRecords(ctx, tx, workspace, []RecordKey{key}, "detail")
		if err != nil {
			return err
		}
		return visit(batch)
	})
}

// StreamMetadataRecords visits complete canonical JSON through fixed-size SQL
// chunks in one read snapshot. It preserves collection order and null/empty
// values. Readers are valid only during their callback; callers authorize and
// redact before exposing records, and must not retain or accumulate bodies.
func (s *SQLiteStore) StreamMetadataRecords(ctx context.Context, workspace, kind string, visit func(RecordKey, io.Reader) error) error {
	if workspace == "" || !validMetadataKey(RecordKey{Kind: kind}) || visit == nil {
		return ErrMetadataRecordQuery
	}
	if _, ok := metadataFieldByName(kind); !ok {
		return ErrMetadataRecordQuery
	}
	ctx, release, err := s.admitMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return scanMetadataHeaders(ctx, tx, workspace, kind, func(key RecordKey, size int64) error {
		reader := &canonicalMetadataReader{ctx: ctx, tx: tx, workspace: workspace, key: key, size: size}
		return visit(key, reader)
	})
}

func scanMetadataHeaders(ctx context.Context, tx *sqlTx, workspace, kind string, visit func(RecordKey, int64) error) error {
	// Chunk readers use bytes; tied keys follow sortMetadataRecordRows.
	keyOrder, keyBound, bodyLength := "record_key", "?", "LENGTH(data)"
	switch tx.dialect {
	case "sqlite":
		keyOrder, keyBound = "CAST(record_key AS BLOB)", "CAST(? AS BLOB)"
		bodyLength = "LENGTH(CAST(data AS BLOB))"
	case "mysql":
		keyOrder, keyBound = "CAST(record_key AS BINARY)", "CAST(? AS BINARY)"
	case "postgres":
		keyOrder, keyBound = `record_key COLLATE "C"`, `? COLLATE "C"`
	}
	last, started, ordinal := "", false, int64(0)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		where, args := "workspace_key=? AND field=?", []any{workspace, kind}
		if started {
			where += " AND (collection_order>? OR (collection_order=? AND " + keyOrder + ">" + keyBound + "))"
			args = append(args, ordinal, ordinal, last)
		}
		rows, err := tx.QueryContext(ctx, "SELECT record_key,collection_order,"+bodyLength+" FROM workspace_metadata_records WHERE "+where+" ORDER BY collection_order,"+keyOrder+" LIMIT 50", args...)
		if err != nil {
			return err
		}
		type header struct {
			id          string
			order, size int64
		}
		page := []header{}
		for rows.Next() {
			var item header
			if err := rows.Scan(&item.id, &item.order, &item.size); err != nil {
				rows.Close()
				return err
			}
			page = append(page, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		// One detail per batch preserves large-row omission semantics without
		// letting a 50-key page pin fifty maximum-size bodies.
		for _, item := range page {
			if err := visit(RecordKey{Kind: kind, ID: item.id}, item.size); err != nil {
				return err
			}
		}
		last, started, ordinal = page[len(page)-1].id, true, page[len(page)-1].order
	}
}

type inviteLinkJoinKey struct{}
type inviteLinkJoin struct {
	checkedID string
	*InviteLinkResult
}

// InviteLinkResult reports a scoped join.
type InviteLinkResult struct {
	Count int    // issues in the workspace, or -1
	Full  bool   // the directory needs the complete writer
	Role  string // the stored membership, empty if the write did not check it
	Added bool   // the membership is new
}

// WithInviteLinkJoin binds the member precheck, membership and response count
// to the scoped join only. Ordinary callbacks still receive the issues.
func WithInviteLinkJoin(ctx context.Context, checkedID string, result *InviteLinkResult) context.Context {
	return context.WithValue(WithScopedSelectionWrite(ctx), inviteLinkJoinKey{}, inviteLinkJoin{checkedID, result})
}

// addInviteLinkMember stores the membership together with the join.
func (s *SQLiteStore) addInviteLinkMember(ctx context.Context, tx *sqlTx, workspaceID, workspace, userID string) (string, error) {
	var enabled sql.NullBool
	err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='workspaceSettings' AND record_key='scimEnabled'", workspace).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, "SELECT "+s.jsonText("data", "workspaceSettings.scimEnabled")+" FROM workspace_states WHERE workspace_id=?", workspaceID).Scan(&enabled)
	}
	if err != nil {
		return "", err
	}
	role := "member"
	if enabled.Bool {
		if role, err = joiningDirectoryRole(ctx, tx, workspaceID, userID, role); err != nil {
			return "", err
		}
	}
	now := formatStoredTime(time.Now())
	added, err := tx.ExecContext(ctx, `INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,?,?,?,?) ON CONFLICT(workspace_id,user_id) DO NOTHING`, workspaceID, userID, role, "active", now, now)
	if err != nil {
		return "", err
	}
	if n, err := added.RowsAffected(); err != nil {
		return "", err
	} else if n == 0 {
		return "", ErrConcurrentWrite
	}
	return role, nil
}

// joiningDirectoryRole keeps the role of a person the directory manages.
func joiningDirectoryRole(ctx context.Context, tx *sqlTx, workspaceID, userID, role string) (string, error) {
	var direct string
	err := tx.QueryRowContext(ctx, "SELECT m.role FROM scim_user_roles m WHERE m.workspace_id=? AND m.user_id=? AND "+scimManagedMemberSQL, workspaceID, userID).Scan(&direct)
	if errors.Is(err, sql.ErrNoRows) {
		return role, nil
	}
	if err != nil {
		return "", err
	}
	return scimEffectiveRole(ctx, tx, workspaceID, userID, direct)
}

// Use the locked generation because the filter index omits archived and unlinked requests.
func customerMergeRecords(ctx context.Context, owner *ResourceRead, scope MetadataRecordScope) (MetadataRecordScope, error) {
	source, target := scope.Write[0].ID, scope.Write[1].ID
	projects := map[string]bool{}
	fields := []string{"ID", "CustomerID", "ProjectID", "Customers", "ResourceType", "ResourceID"}
	for _, kind := range []string{"customerRequests", "projects", "favorites", "subscriptions", "trash"} {
		err := visitDirectoryHeaders(ctx, owner, kind, fields, func(node metadataLogicalNode, value reflect.Value) error {
			id, match := value.FieldByName("ID").String(), false
			switch item := value.Interface().(type) {
			case domain.CustomerRequest:
				match = item.CustomerID == source || item.CustomerID == target
				if match {
					projects[item.ProjectID] = true
				}
			case domain.Project:
				match = slices.Contains(item.Customers, source)
				if match && (!projects[id] || id == "") {
					return ErrMetadataRecordQuery
				}
			case domain.TrashEntry:
				if item.ResourceType != "customer_request" {
					return nil
				}
				if err := owner.withHeader(ctx, node, []string{"Payload"}, func(v reflect.Value) error {
					var request struct{ CustomerID string }
					match = json.Unmarshal(v.Interface().(domain.TrashEntry).Payload, &request) == nil && request.CustomerID == source
					return nil
				}); err != nil {
					return err
				}
			default:
				match = value.FieldByName("ResourceType").String() == "customer" && value.FieldByName("ResourceID").String() == source
			}
			if match {
				scope.Write = append(scope.Write, RecordKey{kind, id})
			}
			if len(scope.Read)+len(scope.Write) > MetadataRecordBatchMaxKeys {
				return ErrMetadataPageBudget
			}
			return nil
		})
		if err != nil {
			return scope, err
		}
	}
	return scope, validateMetadataRecordScope(scope)
}

type scopedSelectionWriteKey struct{}

// WithScopedSelectionWrite marks a MutateWorkspaceScoped write whose callback
// reads and writes only its declared selection. The scoped writer refreshes
// the display references of the selection only (the installed records
// outside it are current with the installed directory), and a write whose
// scope names no policy or core field admits policy work at the installed
// policy's size.
func WithScopedSelectionWrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, scopedSelectionWriteKey{}, true)
}

func scopedSelectionWrite(ctx context.Context) bool {
	selected, _ := ctx.Value(scopedSelectionWriteKey{}).(bool)
	return selected
}

// scopedSelectionDirectoryKept reports whether the callback's actor refresh
// (refreshActor) leaves the selected users directory as installed: the
// actor's entry is installed and encodes identically.
func scopedSelectionDirectoryKept(before domain.Bootstrap, actor domain.User, refreshActor bool) bool {
	if !refreshActor {
		return true
	}
	index := slices.IndexFunc(before.Users, func(user domain.User) bool { return user.ID == actor.ID })
	if index < 0 {
		return false
	}
	installed, err := json.Marshal(before.Users[index])
	if err != nil {
		return false
	}
	current, err := json.Marshal(actor)
	return err == nil && bytes.Equal(installed, current)
}

// selectionPolicyWork bounds the policy work of a write that changes the
// policy only through the viewer: the resident policy read and the derived
// policy, each at the installed policy's size, with room for the viewer.
func (s *SQLiteStore) selectionPolicyWork(workspace string) int {
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	s.metadataResidency.mu.Lock()
	cost, found := s.metadataResidency.policy[workspace]
	s.metadataResidency.mu.Unlock()
	if !found || cost <= 0 {
		return metadataPolicyBytes
	}
	return min(metadataPolicyBytes, 2*cost+4<<20)
}
