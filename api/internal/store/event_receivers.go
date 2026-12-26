package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// EventReach names the outbound receivers one event type can have.
type EventReach struct {
	Webhooks, Slack, Loops bool
}

func (reach EventReach) fields() []string {
	var names []string
	if reach.Webhooks {
		names = append(names, "webhooks")
	}
	if reach.Slack {
		names = append(names, "integrationConnections")
	}
	if reach.Loops {
		names = append(names, "loops")
	}
	return names
}

type sharedEventReceiversKey struct{}

// sharedEventReceivers holds the receivers of one event, so that webhooks,
// Slack and loops together check the installed copy once and read SQL once.
type sharedEventReceivers struct {
	store     *SQLiteStore
	reach     EventReach
	comment   *domain.CommentReceiverRange
	mu        sync.Mutex
	workspace string
	checked   bool
	current   bool
	readErr   error
	stamp     copyStamp
	source    *metadataLogicalSource
	names     map[string]bool
	last      bool
	copied    error // Why the installed copy stood in for SQL.
}

// ErrEventReceiversUnavailable asks the dispatcher to retry receiver selection.
var ErrEventReceiversUnavailable = errors.New("event receivers unavailable")

// WithEventReceivers routes one committed event through a single read of the
// receivers it can reach. The returned func releases it after the dispatch.
//
// Receiver selection requires a verified copy on every attempt. Only user
// details may come from an older copy, as reported by the returned func.
func (s *SQLiteStore) WithEventReceivers(ctx context.Context, reach EventReach, last bool, event ...domain.DomainEvent) (context.Context, func() error) {
	shared := &sharedEventReceivers{store: s, reach: reach, last: last}
	if len(event) == 1 && !last && event[0].Type == "comment.created" &&
		reach == (EventReach{Webhooks: true, Slack: true, Loops: true}) {
		if proof := event[0].CommentRange; proof != nil && proof.EventID != "" && proof.EventID == event[0].ID &&
			proof.WorkspaceID != "" && proof.WorkspaceID == DeliveryWorkspaceID(ctx) &&
			proof.From >= 0 && proof.Through > proof.From && s.db != nil && s.standaloneSQLite() {
			shared.comment = proof
		}
	}
	return context.WithValue(ctx, sharedEventReceiversKey{}, shared), func() error {
		shared.mu.Lock()
		defer shared.mu.Unlock()
		if shared.source != nil {
			shared.source.Release()
		}
		shared.source, shared.checked = nil, false
		return shared.copied
	}
}

func (s *SQLiteStore) sharedEventReceivers(ctx context.Context) *sharedEventReceivers {
	if shared, _ := ctx.Value(sharedEventReceiversKey{}).(*sharedEventReceivers); shared != nil && shared.store == s {
		return shared
	}
	return nil
}

// retryEventRouting reports whether err only asks to route this event later.
func (s *SQLiteStore) retryEventRouting(ctx context.Context, err error) bool {
	shared := s.sharedEventReceivers(ctx)
	return shared != nil && !shared.last && MetadataWorkContended(err)
}

// useInstalledCopy records that SQL could not be read for this event.
func (s *SQLiteStore) useInstalledCopy(ctx context.Context, workspace string, err error) {
	if shared := s.sharedEventReceivers(ctx); shared != nil {
		shared.mu.Lock()
		shared.copied = cmp.Or(shared.copied, err)
		shared.mu.Unlock()
		return
	}
	slog.WarnContext(ctx, "event user details read from the installed copy", "workspace", workspace, "error", err)
}

// eventReceivers returns the named collections as of a commit no older than
// the event being routed. A writer admitted from SQL can commit on a server
// whose installed copy still lacks a receiver another server added, or keeps
// one it removed or disabled. Such a copy is not reloaded or waited for: the
// collections are read from SQL, and every other field of the result is empty.
func (s *SQLiteStore) eventReceivers(ctx context.Context, installed *InstalledMetadataRead, names ...string) (*metadataLogicalSource, error) {
	source, err := installed.retainSource(ctx, installed.workspace)
	if err != nil {
		return nil, err
	}
	if deliveryWorkspaceChanged(ctx, source.Stamp().workspaceID) {
		source.Release()
		return nil, ErrResourceAccessChanged
	}
	if installed.pinned {
		return source, nil
	}
	ctx, cancel := context.WithTimeout(ctx, MetadataReadWait())
	defer cancel()
	var current *metadataLogicalSource
	if shared := s.sharedEventReceivers(ctx); shared != nil {
		current, err = shared.read(ctx, source, installed.workspace, names)
	} else {
		var stamp copyStamp
		var exact bool
		if stamp, exact, err = s.installedCopyCurrent(ctx, source, installed.workspace); err == nil && !exact {
			current, _, err = s.readEventReceivers(ctx, stamp, installed.workspace, names, EventReach{}, nil)
		}
	}
	if err != nil {
		source.Release()
		if errors.Is(err, ErrResourceAccessChanged) || errors.Is(err, ErrBoundedMetadataCoverage) ||
			errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, ErrMetadataPageBudget) {
			return nil, err
		}
		return nil, errors.Join(ErrEventReceiversUnavailable, err)
	}
	if current == nil {
		return source, nil
	}
	source.Release()
	return current, nil
}

// read returns nil when the installed copy is exact.
func (r *sharedEventReceivers) read(ctx context.Context, source *metadataLogicalSource, workspace string, names []string) (*metadataLogicalSource, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The combined receiver read serves all steps of this attempt.
	if r.readErr != nil {
		return nil, r.readErr
	}
	if err := r.check(ctx, source, workspace); err != nil || r.current {
		r.readErr = err
		return nil, err
	}
	if r.source == nil {
		var err error
		if r.source, r.names, err = r.store.readEventReceivers(ctx, r.stamp, workspace, r.reach.fields(), r.reach, source); err != nil {
			r.readErr = err
			return nil, err
		}
	}
	for _, name := range names {
		if !r.names[name] {
			current, _, err := r.store.readEventReceivers(ctx, r.stamp, workspace, names, EventReach{}, nil)
			return current, err
		}
	}
	if err := r.source.Retain(); err != nil {
		return nil, err
	}
	return r.source, nil
}

// check compares the installed copy with SQL once per event. The caller
// holds r.mu.
func (r *sharedEventReceivers) check(ctx context.Context, source *metadataLogicalSource, workspace string) error {
	if r.checked && r.workspace == workspace {
		if r.stamp.workspaceID != source.Stamp().workspaceID {
			return ErrResourceAccessChanged
		}
		return nil
	}
	if !r.checked && r.comment != nil && r.retainEmptyCommentReceivers(ctx, source) {
		r.workspace, r.checked = workspace, true
		r.stamp = copyStamp{workspaceID: r.comment.WorkspaceID, revision: r.comment.Through}
		return nil
	}
	stamp, current, err := r.store.installedCopyCurrent(ctx, source, workspace)
	if err != nil {
		return err
	}
	if r.source != nil {
		r.source.Release()
	}
	r.source, r.names = nil, nil
	r.workspace, r.checked, r.stamp, r.current = workspace, true, stamp, current
	return nil
}

// Starting at an exact image, the two SQLite comment journal checks account
// for every metadata advance through the writer's final stamp. Only documents
// and unrelated projects can advance it, and the comment itself wrote no
// metadata. Thus empty lists in that image are still empty at this commit.
// Keep the certification local to these lists on this one event.
func (r *sharedEventReceivers) retainEmptyCommentReceivers(ctx context.Context, source *metadataLogicalSource) bool {
	if source.Stamp() != (copyStamp{workspaceID: r.comment.WorkspaceID, revision: r.comment.From}) || source.behind.Load() {
		return false
	}
	fields := r.reach.fields()
	for _, name := range append(fields, "oauthApplications", "oauthAuthorizations", "subscriptions", "threadSubscriptions", "pushSubscriptions") {
		index, _, ok := metadataLogicalField(name)
		if !ok {
			return false
		}
		node := source.fields[index]
		if node.unavailable || node.blocked || node.sparse {
			return false
		}
		if n, _, err := metadataLogicalCollectionSize(ctx, node); err != nil || n != 0 {
			return false
		}
	}
	if source.behind.Load() || source.Retain() != nil {
		return false
	}
	r.source = source
	r.names = make(map[string]bool, len(fields))
	for _, name := range fields {
		r.names[name] = true
	}
	return true
}

// readEventReceivers reads the named collections, and the settings the found
// receivers of reach depend on, from one snapshot. The number of statements
// does not depend on the number of records.
func (s *SQLiteStore) readEventReceivers(ctx context.Context, stamp copyStamp, workspace string, names []string, reach EventReach, installed *metadataLogicalSource) (_ *metadataLogicalSource, read map[string]bool, err error) {
	ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, s.preparationOptions())
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	// These collections need no workspace-wide catalog audit.
	ctx = context.WithValue(ctx, authorizationSnapshotKey{}, authorizationSnapshotScope{})
	ctx = s.metadataLogicalScratchContext(ctx, workspace)
	a := &smallRecordAttempt{store: s, tx: tx, workspace: workspace, base: stamp}
	root := &MetadataCollectionRead{ctx: ctx}
	defer root.Close()
	if err := a.readReceiverRoot(ctx, root); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrResourceAccessChanged
		}
		return nil, nil, err
	}
	rows := &receiverRows{attempt: a, fields: map[string][]metadataRecoveryRow{}, room: 1 << 20}
	defer rows.close()
	if err := rows.load(ctx, names); err != nil {
		return nil, nil, err
	}
	// Only the webhook list is certified. User lookups still need live rows.
	if reach == (EventReach{Webhooks: true}) && len(rows.fields["webhooks"]) == 0 &&
		installed != nil && installed.Stamp().workspaceID == root.stamp.workspaceID && root.emptyWebhookList() {
		index, _, _ := metadataLogicalField("webhooks")
		if n, _, err := metadataLogicalCollectionSize(ctx, installed.fields[index]); err == nil && n == 0 && installed.Retain() == nil {
			return installed, map[string]bool{"webhooks": true}, nil
		}
	}
	dependents, err := rows.dependents(ctx, root, reach)
	if err != nil {
		return nil, nil, err
	}
	if err := rows.load(ctx, dependents); err != nil {
		return nil, nil, err
	}
	read = map[string]bool{"workspace": true}
	for _, name := range append(slices.Clone(names), dependents...) {
		read[name] = true
	}
	source, err := s.recoverRawMetadataLogicalSource(context.WithValue(ctx, loadedRecordRowsKey{}, rows.fields), tx, workspace, root, root.stamp,
		s.metadataResidency != nil && s.metadataResidency.requireCoverage, read, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	if err := validateMetadataLogicalRootIdentity(ctx, source); err != nil {
		source.Release()
		return nil, nil, err
	}
	return source, read, nil
}

// Check the identity and every spelling of the inline array in the same
// snapshot as the rows. Leave repeated fields to normal typed recovery.
func (root *MetadataCollectionRead) emptyWebhookList() bool {
	scan := &MetadataCollectionRead{ctx: root.ctx, root: root.root, rootBytes: root.rootBytes, rootSize: root.rootSize,
		collections: map[string]*metadataDetachedCollection{"webhooks": {array: true}, "workspace": {}}}
	var workspace struct{ ID string }
	var identity, hooks bool
	err := scan.scanRoot(func(name string, part metadataCollectionRange, null bool) error {
		if name == "workspace" {
			if identity || null || part.size > metadataRecordChunkBytes {
				return ErrMetadataRecordQuery
			}
			identity = true
			return json.NewDecoder(io.NewSectionReader(root.rootSource(), part.offset, part.size)).Decode(&workspace)
		}
		if hooks {
			return ErrMetadataRecordQuery
		}
		hooks = true
		if null {
			return nil
		}
		return scan.scanner(part).array(func(metadataCollectionRange) error { return ErrMetadataRecordQuery }, 0)
	})
	return err == nil && workspace.ID != "" && workspace.ID == root.stamp.workspaceID
}

// receiverRows collects whole collections, one statement for any number of
// them. A body too large for a page is left out; recovery reads it by key.
type receiverRows struct {
	attempt    *smallRecordAttempt
	fields     map[string][]metadataRecoveryRow
	used, room int
	release    []func()
}

func (r *receiverRows) close() {
	for _, release := range r.release {
		release()
	}
}

func (r *receiverRows) load(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	a := r.attempt
	recovery := &metadataLogicalRecovery{store: a.store}
	_, data, size, _, physical := recovery.canonicalColumns()
	table := "workspace_metadata_records"
	if a.store.dialect == "mysql" {
		table += " FORCE INDEX (workspace_metadata_order_idx)"
	}
	args := []any{MetadataRecordPageMaxBytes, a.workspace}
	for _, name := range names {
		args = append(args, name)
	}
	type positioned struct {
		metadataRecoveryRow
		position int64
	}
	loaded := map[string][]positioned{}
	query := `SELECT field,record_key,collection_order,` + physical + `,` + size + `,CASE WHEN ` + size + `<=? THEN ` + data + ` END
		FROM ` + table + ` WHERE workspace_key=? AND field IN (` + placeholders(len(names)) + `)`
	err := a.store.db.visitAuthorizationRowsFrom(ctx, a.tx, telemetry.AuthorizationMetadataRows, telemetry.SQL, query, args, func(rows *sql.Rows) error {
		var field string
		var row positioned
		var raw sql.RawBytes
		if err := rows.Scan(&field, &row.key.id, &row.position, &row.key.blob, &row.size, &raw); err != nil {
			return err
		}
		// A collation may also match another spelling of the field.
		if !slices.Contains(names, field) {
			return nil
		}
		if raw != nil {
			if int64(len(raw)) != row.size {
				return io.ErrUnexpectedEOF
			}
			if err := r.reserve(ctx, len(raw)); err != nil {
				return err
			}
			row.raw = append([]byte{}, raw...)
		}
		loaded[field] = append(loaded[field], row)
		return r.reserve(ctx, len(row.key.id)+128)
	})
	if err != nil {
		return err
	}
	for field, items := range loaded {
		slices.SortFunc(items, func(a, b positioned) int {
			if order := cmp.Or(cmp.Compare(a.position, b.position), cmp.Compare(a.key.id, b.key.id)); order != 0 || a.key.blob == b.key.blob {
				return order
			}
			if a.key.blob {
				return 1
			}
			return -1
		})
		for _, item := range items {
			r.fields[field] = append(r.fields[field], item.metadataRecoveryRow)
		}
	}
	return nil
}

func (r *receiverRows) reserve(ctx context.Context, size int) error {
	r.used += size * 4
	if r.used <= r.room {
		return nil
	}
	more := (r.used - r.room + 1<<20 - 1) >> 20 << 20
	_, release, err := r.attempt.store.tryAdmitAdditionalMetadataWork(ctx, more)
	if err == nil {
		r.release, r.room = append(r.release, release), r.room+more
	}
	return err
}

// dependents names the settings that only matter once a receiver exists: a
// connected Slack posts to team channels, and a live loop is matched against
// teams, states and workspace policy.
func (r *receiverRows) dependents(ctx context.Context, root *MetadataCollectionRead, reach EventReach) ([]string, error) {
	// Collections not split into rows yet are still in the root.
	inline := &MetadataCollectionRead{ctx: ctx, root: root.root, rootBytes: root.rootBytes, rootSize: root.rootSize, collections: map[string]*metadataDetachedCollection{
		"integrationConnections": {array: true}, "loops": {array: true},
	}}
	if err := inline.scanRoot(nil); err != nil {
		return nil, err
	}
	exists := func(name string, live func(raw []byte) (bool, error)) bool {
		if field := inline.collections[name]; !field.inlineNil && field.inline.size > int64(len("[]")) {
			return true
		}
		return slices.ContainsFunc(r.fields[name], func(row metadataRecoveryRow) bool {
			if row.raw == nil {
				return true
			}
			// Recovery reports a body that cannot be decoded.
			usable, err := live(row.raw)
			return usable || err != nil
		})
	}
	var names []string
	if reach.Loops && exists("loops", func(raw []byte) (bool, error) {
		var loop struct {
			Enabled             bool
			Status, TriggerType string
		}
		err := json.Unmarshal(raw, &loop)
		return loop.Enabled && loop.Status != "draft" && loop.TriggerType != "schedule", err
	}) {
		names = append(names, loopRoutingFields[1:]...)
	}
	if reach.Slack && !slices.Contains(names, "teamSettings") && exists("integrationConnections", func(raw []byte) (bool, error) {
		var connection struct {
			Provider, Status string
			OAuthAuthorized  bool
		}
		err := json.Unmarshal(raw, &connection)
		return connection.Provider == "slack" && connection.Status == "connected" && connection.OAuthAuthorized, err
	}) {
		names = append(names, "teamSettings")
	}
	return names, nil
}

// Only a revision change within the installed workspace permits a SQL
// refresh. A missing or reassigned key ends routing for this event.
func (s *SQLiteStore) installedCopyCurrent(ctx context.Context, source *metadataLogicalSource, workspace string) (copyStamp, bool, error) {
	if s.db == nil {
		return source.Stamp(), true, nil
	}
	if r := s.metadataResidency; r != nil {
		r.mu.Lock()
		current := s.localCopyCurrentLocked(workspace, source)
		r.mu.Unlock()
		if current {
			return source.Stamp(), true, nil
		}
	}
	stamp, err := readMetadataStamp(ctx, s.db, workspace)
	if errors.Is(err, sql.ErrNoRows) || err == nil && stamp.workspaceID != source.Stamp().workspaceID {
		return stamp, false, ErrResourceAccessChanged
	}
	return stamp, err == nil && source.Stamp() == stamp && !source.behind.Load(), err
}

// loadCurrentUsers reads the wanted users by key when the installed copy is
// behind: the person who acted may have joined, or been renamed, on another
// server. A user SQL no longer holds is left to the installed copy, as is
// every user when SQL cannot be read: a missing name must not lose the event.
func (r *WebhookDeliveryRead) loadCurrentUsers(ctx context.Context, wanted, loaded map[string]bool) error {
	if r.workspace == "" {
		return nil
	}
	if err := r.readCurrentUsers(ctx, wanted, loaded); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrResourceAccessChanged) || r.store.retryEventRouting(ctx, err) {
			return err
		}
		r.store.useInstalledCopy(ctx, r.workspace, err)
	}
	return nil
}

func (r *WebhookDeliveryRead) readCurrentUsers(ctx context.Context, wanted, loaded map[string]bool) error {
	if shared := r.store.sharedEventReceivers(ctx); shared != nil {
		shared.mu.Lock()
		err, current := shared.check(ctx, r.source, r.workspace), shared.current
		shared.mu.Unlock()
		if err != nil || current {
			return err
		}
	} else if _, current, err := r.store.installedCopyCurrent(ctx, r.source, r.workspace); err != nil || current {
		return err
	}
	for id, full := range wanted {
		var raw []byte
		var owner sql.NullString
		err := r.store.db.QueryRowContext(ctx, `SELECT (SELECT workspace_id FROM workspace_states WHERE workspace_key=?),`+r.store.residentRecordBodyColumn()+` FROM workspace_metadata_records
			WHERE workspace_key=? AND field='users' AND `+r.store.metadataRecordKeyEquals("record_key", "?"), r.workspace, r.workspace, id).Scan(&owner, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if !owner.Valid || owner.String != r.source.Stamp().workspaceID {
			return ErrResourceAccessChanged
		}
		if err := r.store.validateResidentRecordBody(raw); err != nil {
			return err
		}
		if err := r.reserve(ctx, uint64(len(raw))*8+4096); err != nil {
			return err
		}
		var user domain.User
		if err := json.Unmarshal(raw, &user); err != nil {
			return err
		}
		if user.ID != id {
			return ErrMetadataRecordQuery
		}
		if !full {
			user = domain.User{ID: user.ID, App: user.App, Name: user.Name, DisplayName: user.DisplayName, Email: user.Email, Username: user.Username}
		}
		loaded[id] = true
		r.Data.Users = append(r.Data.Users, user)
	}
	return nil
}
