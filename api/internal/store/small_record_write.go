package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/telemetry"
)

// smallRecordWrite uses the same commit fence as editor saves. The callback
// locks its own mutable inputs. A SQL-only callback can use a stale source
// for publication, but only an exact source yields a certified generation.
func (s *SQLiteStore) smallRecordWrite(ctx context.Context, workspace string, requireCurrentSource bool, apply func(context.Context, *smallRecordAttempt) error) error {
	return s.smallRecordAttempts(ctx, workspace, requireCurrentSource, s.recordTxOptions(), apply)
}

// The initial transaction can be a read snapshot for a writer that ends
// preparation and opens a separate transaction for the commit fence.
func (s *SQLiteStore) smallRecordAttempts(ctx context.Context, workspace string, requireCurrentSource bool, initial *sql.TxOptions, apply func(context.Context, *smallRecordAttempt) error) error {
	return s.preparedSmallRecordAttempts(ctx, workspace, requireCurrentSource, initial, nil, nil, apply)
}

type smallRecordBaseReader func(context.Context, *sqlTx, string) (copyStamp, error)

func (s *SQLiteStore) preparedSmallRecordAttempts(ctx context.Context, workspace string, requireCurrentSource bool, initial *sql.TxOptions, prepare func(context.Context) (func(), error), readBase smallRecordBaseReader, apply func(context.Context, *smallRecordAttempt) error) error {
	err := s.runSmallRecordAttempts(ctx, workspace, requireCurrentSource, initial, prepare, readBase, apply)
	if errors.Is(err, ErrConcurrentWrite) {
		return errors.Join(ErrDatabaseWriteBusy, err)
	}
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	return err
}

// Leave the choice of response after the last write conflict to the caller.
func (s *SQLiteStore) runSmallRecordAttempts(ctx context.Context, workspace string, requireCurrentSource bool, initial *sql.TxOptions, prepare func(context.Context) (func(), error), readBase smallRecordBaseReader, apply func(context.Context, *smallRecordAttempt) error) error {
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	ctx = withIssueRecordWriteAdmission(ctx, s)
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	receiversHeld := false
	attempt := func(ctx context.Context) (err error) {
		// End any authorization snapshot before borrowing the write connection.
		if prepare != nil {
			release, err := prepare(ctx)
			if release != nil {
				defer release()
			}
			if err != nil {
				return err
			}
		}
		owner := &ResourceRead{store: s}
		defer owner.Close()
		var a *smallRecordAttempt
		defer func() {
			// Nothing is stored before COMMIT is sent, so a database that
			// stopped answering until then is a known, retryable failure. A
			// COMMIT without an answer may have stored the write.
			if a == nil || !a.tx.commitStarted {
				err = PreWriteDatabaseError(databaseContextError(ctx, err))
			} else if errors.Is(err, ErrCommitOutcomeUnknown) {
				s.markSaveUnpublished(workspace, "", true)
			} else if err != nil {
				s.markUnpublished(workspace)
			}
		}()
		source, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		owner.source = source
		// A retry may see a coordinator or a different pool layout.
		options := initial
		if options == sqlitePreparation && !s.standaloneSQLite() {
			options = s.recordTxOptions()
		}
		tx, err := s.db.BeginTx(ctx, options)
		if err != nil {
			return err
		}
		a = newSmallRecordAttempt(s, tx, owner, workspace, copyStamp{}, source)
		a.receiversHeld = &receiversHeld
		defer func() { _ = a.tx.Rollback() }()
		var stamp copyStamp
		if readBase != nil {
			stamp, err = readBase(ctx, tx, workspace)
		} else {
			stamp, err = tx.smallRecordBase(ctx, workspace, s.metadataResidency.requireCoverage)
		}
		if err != nil {
			return err
		}
		if requireCurrentSource && (stamp != source.Stamp() || source.behind.Load()) {
			return errMutationCopyStale
		}
		a.base = stamp
		err = apply(ctx, a)
		if sqliteBusy(err) {
			return errors.Join(ErrConcurrentWrite, err)
		}
		return err
	}
	var err error
	deadline := time.Now().Add(time.Duration(metadataWorkRetryWait.Load()))
	for {
		attemptCtx, demand := withMetadataWorkDemand(ctx)
		err = mutationAttempts(attemptCtx, fullMutationAttempts, attempt, s.refreshSmallRecordSource(attemptCtx, workspace))
		if !MetadataWorkContended(err) || !s.awaitMetadataWork(ctx, demand, deadline) {
			break
		}
	}
	return err
}

func (tx *sqlTx) smallRecordBase(ctx context.Context, workspace string, coverage bool) (copyStamp, error) {
	if coverage {
		if tx.repeatableRead || tx.preparation {
			return tx.snapshotRecordBase(ctx, workspace)
		}
		if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
			return copyStamp{}, err
		}
	}
	return readMetadataStamp(ctx, tx, workspace)
}

// Bind the coverage and stamp probes to a fixed snapshot. A missing workspace
// must still report a coverage error first, just as the separate probes do.
func (tx *sqlTx) snapshotRecordBase(ctx context.Context, workspace string) (copyStamp, error) {
	stamp, err := readMetadataStampWithCoverage(ctx, tx, workspace)
	if errors.Is(err, sql.ErrNoRows) {
		if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
			return copyStamp{}, err
		}
	}
	return stamp, err
}

type staleMetadataRefresh struct{ error }

func (e staleMetadataRefresh) Unwrap() error { return e.error }

// IsStaleMetadataRefresh reports whether publication lag was the only failure.
func IsStaleMetadataRefresh(err error) bool {
	_, ok := err.(staleMetadataRefresh)
	return ok
}

// RefreshInstalledMetadataSource lets a retry use a commit a local writer has
// already installed. An exact source needs neither a reload nor writeMu.
func (s *SQLiteStore) RefreshInstalledMetadataSource(ctx context.Context, workspace string) error {
	err := s.checkResidentMutationCopy(s.writerProbeContext(ctx), workspace)
	if !errors.Is(err, errMutationCopyStale) && !errors.Is(err, ErrRecordJournalCoverage) {
		return err
	}
	// No workspace coordinator or write lock is held here. A writer refresh
	// always queues as a writer, even if its caller was doing peer work.
	ctx = context.WithValue(ctx, peerInstallKey{}, false)
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	ctx = wholeWorkspaceContext(ctx)
	if errors.Is(err, ErrRecordJournalCoverage) {
		if err := s.repairJournalBeforeReload(ctx, workspace); err != nil {
			return err
		}
		if err := s.checkResidentMutationCopy(ctx, workspace); !errors.Is(err, errMutationCopyStale) {
			return err
		}
	}
	err = s.refreshWriterPublication(ctx, workspace)
	stale := err == errMutationCopyStale || err == errResidentReloadRace ||
		err == errColdPublishInexact || errors.Unwrap(err) == errColdPublishInexact
	if errors.Is(err, errResidentReloadRace) || errors.Is(err, errColdPublishInexact) {
		err = errors.Join(errMutationCopyStale, err)
	}
	// Authorization also refreshes here, before attempting a mutation.
	// Preserve the conflict for writers and signal a safe retry to HTTP.
	if stale && ctx.Err() == nil && !MayHaveCommitted(err) {
		return staleMetadataRefresh{errors.Join(ErrDatabaseWriteBusy, err)}
	}
	if errors.Is(err, ErrConcurrentWrite) {
		return errors.Join(ErrDatabaseWriteBusy, err)
	}
	return err
}

func (s *SQLiteStore) refreshSmallRecordSource(ctx context.Context, workspace string) func(error) error {
	return func(err error) error {
		if !errors.Is(err, errMutationCopyStale) {
			return nil
		}
		// Prepare the replacement before taking writeMu. Spinning through
		// retries while a writer holds the lock can exhaust them all before
		// that writer publishes its generation. This also recovers a source
		// whose publication was lost, which no delta can catch up.
		return PreWriteDatabaseError(s.refreshCoordinatedSource(ctx, workspace))
	}
}

type smallRecordAttempt struct {
	store              *SQLiteStore
	tx                 *sqlTx
	owner              *ResourceRead
	workspace          string
	base               copyStamp
	source             *metadataLogicalSource
	lock               string
	shareLock          string
	recordFenced       bool
	strictInstall      bool
	selectWorkspace    bool
	viewerPolicy       *fencedViewerPolicy
	fenceRecipients    bool
	webhookHealth      bool
	metadataRecipients bool
	receiversHeld      *bool // An earlier attempt met a locked receiver row.
	afterInstall       func()
	summaryInstall     bool
	projectEventID     string
}

func newSmallRecordAttempt(s *SQLiteStore, tx *sqlTx, owner *ResourceRead, workspace string, base copyStamp, source *metadataLogicalSource) *smallRecordAttempt {
	a := &smallRecordAttempt{store: s, tx: tx, owner: owner, workspace: workspace, base: base, source: source}
	if tx.dialect != "sqlite" {
		a.lock = " FOR UPDATE"
		a.shareLock = " FOR SHARE"
	}
	return a
}

func (a *smallRecordAttempt) lockRecord(ctx context.Context, field, id string) error {
	var present int
	return a.tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`+a.lock,
		a.workspace, field, id).Scan(&present)
}

func (a *smallRecordAttempt) lockArrayRecord(ctx context.Context, field, id string) error {
	err := a.lockRecord(ctx, field, id)
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return a.missingArrayRecord(ctx, field)
}

func (a *smallRecordAttempt) missingArrayRecord(ctx context.Context, field string) error {
	inline, err := metadataFieldStoredInline(ctx, a.tx, a.tx.dialect, a.workspace, field)
	if err != nil {
		return err
	}
	if inline {
		return ErrMetadataFieldInline
	}
	return ErrConcurrentWrite
}

func (a *smallRecordAttempt) current(ctx context.Context) error {
	if a.source.Stamp() != a.base || a.source.behind.Load() {
		return errMutationCopyStale
	}
	stamp, err := readMetadataStamp(ctx, a.tx, a.workspace)
	if err == nil && stamp != a.base {
		return errMutationCopyStale
	}
	return err
}

func (a *smallRecordAttempt) patchOffloadedRecordJSON(ctx context.Context, kind, id string, fields []string, values []any) error {
	const where = ` WHERE workspace_key=? AND field=? AND record_key=?`
	contains := `instr(data, ?) > 0`
	if a.tx.dialect == "postgres" {
		contains = `position(convert_to(?,'UTF8') in data) > 0`
	}
	markers := contains
	args := []any{string(offloadMarkerBytes)}
	if kind == "documents" {
		markers += " OR " + contains
		args = append(args, packedDocumentPrefix)
	}
	var size uint64
	var canonical bool
	if err := a.tx.QueryRowContext(ctx, `SELECT `+metadataByteLength(a.tx.dialect, "data")+`,(`+markers+`) FROM workspace_metadata_records`+where,
		append(args, a.workspace, kind, id)...).Scan(&size, &canonical); err != nil {
		return err
	}
	return a.patchProbedRecordJSON(ctx, kind, id, fields, values, size, canonical)
}

func (a *smallRecordAttempt) patchProbedRecordJSON(ctx context.Context, kind, id string, fields []string, values []any, size uint64, canonical bool) error {
	if !canonical {
		return a.patchRecordJSON(ctx, kind, id, fields, values)
	}
	// Some body reference readers depend on canonical JSON. Keep the raw
	// fields and change only the header, without fetching referenced bodies.
	if err := a.owner.reserve(ctx, 6*size+1024); err != nil {
		return err
	}
	var raw []byte
	if err := a.tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, a.workspace, kind, id).Scan(&raw); err != nil {
		return err
	}
	var header map[string]json.RawMessage
	if err := json.Unmarshal(raw, &header); err != nil {
		return err
	}
	budget := &boundedDiscussionAttempt{owner: a.owner}
	for i, field := range fields {
		if err := budget.reserveValue(ctx, values[i]); err != nil {
			return err
		}
		value, err := json.Marshal(values[i])
		if err != nil {
			return err
		}
		header[field] = value
	}
	encoded, err := marshalMetadataRawObject(header)
	if err != nil {
		return err
	}
	a.tx.metadataWritten = true
	_, err = a.tx.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field=? AND record_key=?`, StripJSONNUL(encoded), a.workspace, kind, id)
	return err
}

func (a *smallRecordAttempt) patchRecordJSON(ctx context.Context, kind, id string, fields []string, values []any) error {
	patch, err := a.prepareRecordJSONPatch(ctx, kind, id, fields, values)
	if err != nil {
		return err
	}
	return patch()
}

func (a *smallRecordAttempt) prepareRecordJSONPatch(ctx context.Context, kind string, id any, fields []string, values []any) (func() error, error) {
	var args []any
	var parts []string
	budget := &boundedDiscussionAttempt{owner: a.owner}
	for index, field := range fields {
		if err := budget.reserveValue(ctx, values[index]); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(values[index])
		if err != nil {
			return nil, err
		}
		args = append(args, string(StripJSONNUL(raw)))
		switch a.tx.dialect {
		case "mysql":
			parts = append(parts, "'$."+field+"',CAST(? AS JSON)")
		case "postgres":
			parts = append(parts, "'"+field+"',?::jsonb")
		default:
			parts = append(parts, "'$."+field+"',json(?)")
		}
	}
	joined := strings.Join(parts, ",")
	expression := "CAST(json_set(data," + joined + ") AS BLOB)"
	switch a.tx.dialect {
	case "mysql":
		expression = "JSON_SET(CONVERT(data USING utf8mb4)," + joined + ")"
	case "postgres":
		expression = "convert_to((flow_utf8(data)::jsonb || jsonb_build_object(" + joined + "))::text,'UTF8')"
	}
	return a.recordPatch(ctx, kind, id, expression, args), nil
}

func (a *smallRecordAttempt) recordPatch(ctx context.Context, kind string, id any, expression string, args []any) func() error {
	return func() error {
		a.tx.metadataWritten = true
		_, err := a.tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data="+expression+` WHERE workspace_key=? AND field=? AND record_key=?`, append(args, a.workspace, kind, id)...)
		return err
	}
}

func (a *smallRecordAttempt) loadActor(ctx context.Context, data *domain.Bootstrap) error {
	actor, found := actorFromContext(ctx)
	if !found {
		return nil
	}
	if err := a.loadActorRole(ctx, data, actor); err != nil {
		return err
	}
	return a.readMemberTeams(ctx, actor.ID, func(id string) { data.ViewerTeamIDs = append(data.ViewerTeamIDs, id) })
}

func (a *smallRecordAttempt) loadActorRole(ctx context.Context, data *domain.Bootstrap, actor domain.User) error {
	return a.readActorRole(ctx, data, actor, a.shareLock)
}

func (a *smallRecordAttempt) readActorRole(ctx context.Context, data *domain.Bootstrap, actor domain.User, lock string) error {
	data.Viewer = mutationInputActor(actor)
	var status string
	err := a.tx.QueryRowContext(ctx, `SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?`+lock,
		a.base.workspaceID, actor.ID).Scan(&data.ViewerRole, &status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != "active" {
		return ErrAuthForbidden
	}
	return err
}

func (a *smallRecordAttempt) readMemberTeams(ctx context.Context, userID string, visit func(string)) error {
	rows, err := a.tx.QueryContext(ctx, `SELECT team_id FROM team_memberships WHERE workspace_id=? AND user_id=?`, a.base.workspaceID, userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if err := a.owner.reserve(ctx, uint64(len(id))+64); err != nil {
			return err
		}
		visit(id)
	}
	return rows.Err()
}

func (a *smallRecordAttempt) replaceFields(ctx context.Context, field string, ordinal int, changes map[string]reflect.Value) (*metadataLogicalSource, error) {
	return a.source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == field {
			return portfolioCollection{base: node, fields: map[int]map[string]reflect.Value{ordinal: changes}}, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
}

// commit installs the logical candidate and owns its reference on all paths.
func (a *smallRecordAttempt) commit(ctx context.Context, candidate *metadataLogicalSource) error {
	return a.commitChecked(ctx, candidate, nil, nil)
}

func (a *smallRecordAttempt) commitChecked(ctx context.Context, candidate *metadataLogicalSource, check func() error, afterInstall func()) error {
	if a.strictInstall && candidate == nil {
		a.tx.captureMetadataCommitStampFrom(a.workspace, a.base)
		return a.tx.commitChecked(nil, check)
	}
	exact := a.source.Stamp() == a.base && !a.source.behind.Load()
	if a.viewerPolicy != nil && a.viewerPolicy.incompleteProjection {
		exact = false
	}
	publication, err := a.store.prepareMetadataLogicalPublication(ctx, a.tx, a.workspace, candidate, a.base, exact, false)
	if err != nil {
		candidate.Release()
		return err
	}
	defer publication.Close()
	if a.strictInstall {
		publication.expected, publication.strictInstall, publication.reload = a.source, true, false
	} else if a.recordFenced {
		publication.capture.recordFenced = true
		publication.expected = a.source
		publication.policy = a.viewerPolicy
		publication.last = a.selectWorkspace || a.viewerPolicy != nil && !a.viewerPolicy.keepSelection && !a.summaryInstall
		publication.summaryInstall = a.summaryInstall
		// Preparation verified sole ownership. A rejected candidate never
		// exposes this receipt through the installed logical source.
		candidate.projectEventID = a.projectEventID
	} else if !exact {
		// SQL preimages let this write proceed with an uncertified source.
		// Preserve evidence of a missing commit without certifying the patch.
		prior := a.source.committedStamp()
		candidate.behind.Store(publication.reload || a.source.behind.Load() ||
			prior.workspaceID != a.base.workspaceID || prior.revision >= 0 && prior != a.base)
		publication.reload = false
	}
	install := func() error {
		if afterInstall != nil {
			defer afterInstall()
		}
		if err := publication.Install(); err != nil {
			a.store.noteMissedInstall(ctx, a.workspace, err)
		}
		return nil
	}
	if err := a.tx.commitChecked(install, check); err != nil {
		return err
	}
	a.store.dropMetadataCache(ctx, a.workspace)
	return nil
}

// checkAuthorization holds the epoch shared through commit. Its callers
// (attachment writes) change no authorization policy.
func (a *smallRecordAttempt) checkAuthorization(ctx context.Context) error {
	_, err := a.authorizationEpoch(ctx, authzEpochLockClause(a.tx.dialect, authzEpochShared))
	return err
}

func (a *smallRecordAttempt) authorizationEpoch(ctx context.Context, lock string) (sql.NullInt64, error) {
	var epoch sql.NullInt64
	err := a.tx.QueryRowContext(ctx, `SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?`+lock, a.base.workspaceID).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return epoch, err
}

// reserveAuthorizationEpoch gives a workspace without an epoch its first row,
// which a locking read cannot protect. An exclusive caller must not share a
// competing insert first: MySQL does that for DO NOTHING.
func (a *smallRecordAttempt) reserveAuthorizationEpoch(ctx context.Context, exclusive bool) error {
	conflict := "NOTHING"
	if exclusive {
		conflict = "UPDATE SET epoch=workspace_authz_epochs.epoch"
	}
	_, err := a.tx.ExecContext(ctx, "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0) ON CONFLICT(workspace_id) DO "+conflict, a.base.workspaceID)
	return err
}

// lockAuthorizationEpoch holds the epoch exclusively: point document
// deletes and restores (deletedAt, trash) bump it in their own triggers, as
// do inserts into a workspace that still stores documents inline.
func (a *smallRecordAttempt) lockAuthorizationEpoch(ctx context.Context, expected sql.NullInt64) error {
	return a.tx.measureWriteLock(ctx, func() error {
		current, err := a.authorizationEpoch(ctx, authzEpochLockClause(a.tx.dialect, authzEpochExclusive))
		if err != nil {
			return err
		}
		if current != expected {
			return ErrConcurrentWrite
		}
		return nil
	})
}

func (a *smallRecordAttempt) commitEvent(ctx context.Context, candidate *metadataLogicalSource, eventType, aggregate string, payload any) error {
	ref := eventAggregateRef(eventType, aggregate)
	return a.commitResolvedEvent(ctx, candidate, eventType, aggregate, payload, func(prior bool) (metadataAggregateNode, error) {
		source := candidate
		if prior || candidate == nil {
			source = a.source
		}
		return metadataAggregateResolveRef(ctx, metadataAggregateImage{Source: source}, ref)
	}, nil, nil)
}

func (a *smallRecordAttempt) commitResolvedEvent(ctx context.Context, candidate *metadataLogicalSource, eventType, aggregate string, payload any, resolve func(bool) (metadataAggregateNode, error), persist, check func() error) error {
	defer func() {
		if candidate != nil {
			candidate.Release()
		}
	}()
	payloadRaw, release, err := a.store.encodeMetadataMutationPayload(ctx, payload)
	if err != nil {
		return err
	}
	defer release()
	webhook := false
	configured := a.store.webhookConfigured()
	if configured {
		if a.webhookHealth {
			// The enabled target is itself a recipient. The write checks
			// its version before changing only the failure timestamp.
			webhook = true
		} else if a.fenceRecipients {
			webhook, err = a.fencedWebhookNeeded(ctx)
		} else {
			webhook, err = a.store.boundedLegacyWebhookNeeded(ctx, a.workspace)
		}
		if err != nil {
			return err
		}
	}
	sinks, err := a.store.prepareMetadataAggregateResolvedOutputs(ctx, resolve, aggregate, webhook, payloadRaw, eventType, true)
	if err != nil {
		return err
	}
	defer sinks.Close()
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate, Payload: payloadRaw,
		PreviousValues: sinks.PreviousValues, CreatedAt: time.Now().UTC()}
	previous, err := storedEventPreviousValuesOwned(ctx, a.owner, a.tx, a.workspace, eventType, aggregate, event.PreviousValues)
	if err != nil {
		return err
	}
	if persist != nil {
		// Initialize MySQL's transaction-local journal capture before locking
		// the member or project. The commit stamp still fences the prepared write.
		if a.tx.dialect == "mysql" {
			if err := a.tx.beginRecordJournal(ctx); err != nil {
				return err
			}
		}
		timing := telemetry.Begin(ctx, telemetry.MutationPersist)
		err := persist()
		timing.End()
		if err != nil {
			return err
		}
	}
	if a.webhookHealth {
		ctx = context.WithValue(ctx, scopedEventFieldKey{}, scopedEventField{eventID: event.ID, field: "webhooks"})
	}
	if err := a.insertEvent(ctx, event, previous); err != nil {
		return err
	}
	committing := candidate
	candidate = nil
	if configured && a.fenceRecipients {
		priorCheck := check
		check = func() error {
			if priorCheck != nil {
				if err := priorCheck(); err != nil {
					return err
				}
			}
			return a.checkRecipients(ctx, webhook)
		}
	}
	if event.Type == "project.updated" {
		a.projectEventID = event.ID
	}
	if committing == nil && (eventType == "project.resource_created" || eventType == "project.resource_deleted") {
		// A resource edit can have a complete SQL patch but no full project
		// for publication. Leave the retained generation for reader catch-up.
		a.tx.captureMetadataCommitStampFrom(a.workspace, a.base).recordFenced = true
		if err := a.tx.commitChecked(func() error {
			a.source.behind.Store(true)
			a.store.markUnpublished(a.workspace)
			return nil
		}, check); err != nil {
			return err
		}
		a.store.dropMetadataCache(ctx, a.workspace)
	} else if err := a.commitChecked(ctx, committing, check, a.afterInstall); err != nil {
		return err
	}
	// Summary edits can bypass the general scoped commit. Save only this
	// transaction's event ID. The HTTP handler resolves it after return.
	if a.recordFenced && eventType == "project.updated" {
		if actor, ok := actorFromContext(ctx); ok {
			recordProjectJournalCommit(ctx, a.base.workspaceID, actor.ID, event)
		}
	}
	a.store.publishMutation(ctx, a.workspace, event, sinks.RealtimePayload)
	return nil
}

func (a *smallRecordAttempt) insertEvent(ctx context.Context, event domain.DomainEvent, previous json.RawMessage) error {
	_, err := insertDomainEvent(ctx, a.tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID,
		Payload: event.Payload, PreviousValues: previous, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano),
		WorkspaceID: a.base.workspaceID, WorkspaceKey: a.workspace})
	return err
}
