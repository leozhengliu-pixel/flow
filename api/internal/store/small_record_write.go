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
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	ctx = withIssueRecordWriteAdmission(ctx, s)
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	attempt := func(ctx context.Context) error {
		owner := &ResourceRead{store: s}
		defer owner.Close()
		source, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		owner.source = source
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		a := newSmallRecordAttempt(s, tx, owner, workspace, copyStamp{}, source)
		defer func() { _ = a.tx.Rollback() }()
		if s.metadataResidency.requireCoverage {
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				return err
			}
		}
		stamp, err := readMetadataStamp(ctx, tx, workspace)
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
	if errors.Is(err, ErrConcurrentWrite) {
		return errors.Join(ErrDatabaseWriteBusy, err)
	}
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	return err
}

// RefreshInstalledMetadataSource lets a retry use a commit a local writer has
// already installed. An exact source needs neither a reload nor writeMu.
func (s *SQLiteStore) RefreshInstalledMetadataSource(ctx context.Context, workspace string) error {
	stamp, err := readMetadataStamp(ctx, s.db, workspace)
	if err != nil || s.residentPeerSourceCurrent(workspace, stamp) {
		return err
	}
	return s.ReloadWorkspace(ctx, workspace)
}

func (s *SQLiteStore) refreshSmallRecordSource(ctx context.Context, workspace string) func(error) error {
	return func(err error) error {
		if !errors.Is(err, errMutationCopyStale) {
			return nil
		}
		// Prepare the replacement before taking writeMu. Spinning through
		// retries while a writer holds the lock can exhaust them all before
		// that writer publishes its generation.
		return PreWriteDatabaseError(s.RefreshInstalledMetadataSource(ctx, workspace))
	}
}

type smallRecordAttempt struct {
	store     *SQLiteStore
	tx        *sqlTx
	owner     *ResourceRead
	workspace string
	base      copyStamp
	source    *metadataLogicalSource
	lock      string
	shareLock string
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
	if !canonical {
		return a.patchRecordJSON(ctx, kind, id, fields, values)
	}
	// Some body reference readers depend on canonical JSON. Keep the raw
	// fields and change only the header, without fetching referenced bodies.
	if err := a.owner.reserve(ctx, 6*size+1024); err != nil {
		return err
	}
	var raw []byte
	if err := a.tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records`+where, a.workspace, kind, id).Scan(&raw); err != nil {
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

func (a *smallRecordAttempt) prepareRecordJSONPatch(ctx context.Context, kind, id string, fields []string, values []any) (func() error, error) {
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
	return func() error {
		a.tx.metadataWritten = true
		_, err := a.tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data="+expression+` WHERE workspace_key=? AND field=? AND record_key=?`, append(args, a.workspace, kind, id)...)
		return err
	}, nil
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
	exact := a.source.Stamp() == a.base && !a.source.behind.Load()
	publication, err := a.store.prepareMetadataLogicalPublication(ctx, a.tx, a.workspace, candidate, a.base, exact, false)
	if err != nil {
		candidate.Release()
		return err
	}
	defer publication.Close()
	if !exact {
		// SQL preimages let this write proceed with an uncertified source.
		// Preserve evidence of a missing commit without certifying the patch.
		prior := a.source.committedStamp()
		candidate.behind.Store(publication.reload || a.source.behind.Load() ||
			prior.workspaceID != a.base.workspaceID || prior.revision >= 0 && prior != a.base)
		publication.reload = false
	}
	install := publication.Install
	if afterInstall != nil {
		install = func() error {
			defer afterInstall()
			return publication.Install()
		}
	}
	if err := a.tx.commitChecked(install, check); err != nil {
		return err
	}
	a.store.dropMetadataCache(ctx, a.workspace)
	return nil
}

func (a *smallRecordAttempt) checkAuthorization(ctx context.Context) error {
	_, err := a.authorizationEpoch(ctx, a.shareLock)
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

func (a *smallRecordAttempt) lockAuthorizationEpoch(ctx context.Context, expected sql.NullInt64) error {
	return a.tx.measureWriteLock(ctx, func() error {
		current, err := a.authorizationEpoch(ctx, a.lock)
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
	return a.commitResolvedEvent(ctx, candidate, eventType, aggregate, payload, func(prior bool) (metadataAggregateNode, error) {
		source := candidate
		if prior {
			source = a.source
		}
		return metadataAggregateResolve(ctx, metadataAggregateImage{Source: source}, aggregate)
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
	if a.store.webhookConfigured() {
		webhook, err = a.store.boundedLegacyWebhookNeeded(ctx, a.workspace)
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
	if err := a.insertEvent(ctx, event, previous); err != nil {
		return err
	}
	committing := candidate
	candidate = nil
	if err := a.commitChecked(ctx, committing, check, nil); err != nil {
		return err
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
