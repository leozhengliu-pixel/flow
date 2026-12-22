package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"flow/api/internal/domain"
)

// A grant is tied to the admission snapshot. Never resample the epoch on
// retry: that could pair a revoked grant with the replacement policy.
type issueLifecycleKey struct{}

type lifecycleFenceHookKey struct{ beforeLocks bool }

// WithIssueLifecycleAdmissionHookForTesting allows a credential revocation
// after admission, before the writer holds locks the revoker also needs.
func WithIssueLifecycleAdmissionHookForTesting(ctx context.Context, hook func()) context.Context {
	return context.WithValue(ctx, lifecycleFenceHookKey{beforeLocks: true}, hook)
}

// WithIssueLifecycleFenceHookForTesting lets a peer change policy before
// the final authority check. SQLite serializes writers, so it must run
// before the writer opens its first transaction there.
func WithIssueLifecycleFenceHookForTesting(ctx context.Context, hook func()) context.Context {
	return context.WithValue(ctx, lifecycleFenceHookKey{}, hook)
}

type issueLifecycleGrant struct {
	*WriteAuthority
	store *SQLiteStore
	event string
	token string
}

// WithIssueLifecycleWrite binds the resource grant to exactly one operation.
// The shared route admission has already ended its SQL snapshot and checked
// the live credential. The original authority stays fixed through retries.
func (s *SQLiteStore) WithIssueLifecycleWrite(ctx context.Context, workspace, event, token string) (context.Context, error) {
	auth := writeAuthorityFrom(ctx)
	actor, ok := actorFromContext(ctx)
	if auth == nil || !ok || actor.ID == "" || actor.App || actor.ID != auth.actor ||
		workspace == "" || workspace != auth.workspace || auth.workspaceID == "" || auth.epoch == "" ||
		!s.BoundedMetadataEnabled() || !s.RecordJournalReady() {
		return ctx, ErrAuthForbidden
	}
	return context.WithValue(ctx, issueLifecycleKey{}, &issueLifecycleGrant{
		WriteAuthority: auth, store: s, event: event, token: token,
	}), nil
}

func HasIssueLifecycleGrant(ctx context.Context, event string) bool {
	return issueLifecycleWrite(ctx, event) != nil
}

func issueLifecycleWrite(ctx context.Context, event string) *issueLifecycleGrant {
	g, _ := ctx.Value(issueLifecycleKey{}).(*issueLifecycleGrant)
	if g != nil && g.event == event {
		return g
	}
	return nil
}

// Only these fields are materialized, in a private SQL snapshot. A partial
// projection can never be published as a complete workspace. The journal
// consumer owns installation, including when this replica has fallen behind.
type issueLifecycleInputs struct {
	grant     *issueLifecycleGrant
	owner     *ResourceRead
	fields    []string
	counters  map[string]int64
	records   map[RecordKey]lockedRecordVersion
	expires   time.Time
	role      string
	next      int
	plan      *issueLockPlan
	rows      *lifecycleDirectory
	slaEvents int
}

func (s *SQLiteStore) issueLifecycleSnapshot(ctx context.Context, owner *ResourceRead, workspace string, grant *issueLifecycleGrant, fields []string, payload any) (*issueLifecycleInputs, error) {
	actor, ok := actorFromContext(ctx)
	if !ok || actor.ID != grant.actor || grant.store != s || grant.workspace != workspace || !s.RecordJournalReady() {
		return nil, ErrAuthForbidden
	}
	if hook, _ := ctx.Value(lifecycleFenceHookKey{beforeLocks: true}).(func()); hook != nil {
		hook()
	}
	if hook, _ := ctx.Value(lifecycleFenceHookKey{}).(func()); hook != nil && s.dialect == "sqlite" {
		hook()
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, workspace)
	if errors.Is(err, sql.ErrNoRows) || err == nil && stamp.workspaceID != grant.workspaceID {
		return nil, ErrAuthForbidden
	}
	if err != nil {
		return nil, err
	}
	if epoch != grant.epoch {
		return nil, ErrResourceAccessChanged
	}
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		return nil, err
	}
	inputs := &issueLifecycleInputs{grant: grant, owner: owner, counters: map[string]int64{}, records: map[RecordKey]lockedRecordVersion{}}
	fields = append(slices.Clone(fields), "workspace", "viewer", "viewerRole", "workspaceSettings")
	slices.Sort(fields)
	fields = slices.Compact(fields)
	parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return nil, err
	}
	defer release()
	directory, err := inputs.directory(parser, tx, stamp, payload)
	if err != nil {
		return nil, err
	}
	if err := s.issueLifecycleSource(directory.context(parser), owner, tx, workspace, stamp, fields); err != nil {
		return nil, err
	}
	inputs.rows = directory
	if err := inputs.readVersions(ctx, tx, fields, directory.versions()); err != nil {
		return nil, err
	}
	if grant.event == "issue.created" {
		// A hint for preparing number-dependent input selection before
		// taking the sequence lock. The lock still assigns every number.
		var last int
		err := tx.QueryRowContext(ctx, "SELECT last_number FROM issue_number_sequences WHERE workspace_key=?", workspace).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		inputs.next = last + 1
	}
	inputs.role, err = (&issueDeleteImage{}).actorRole(ctx, tx, stamp.workspaceID, actor.ID)
	return inputs, err
}

func (in *issueLifecycleInputs) readVersions(ctx context.Context, tx *sqlTx, fields []string, keys []RecordKey) error {
	workspace := in.grant.workspace
	for _, field := range fenceableFields {
		if slices.Contains(fields, field) {
			in.fields = append(in.fields, field)
		}
	}
	where, args := bindList("field", in.fields)
	rows, err := tx.QueryContext(ctx, "SELECT field,version FROM metadata_field_versions WHERE workspace_key=? AND "+where, append([]any{workspace}, args...)...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var field string
		var version int64
		if err := rows.Scan(&field, &version); err != nil {
			rows.Close()
			return err
		}
		in.counters[field] = version
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// The root protects inline references. Split references are checked
	// individually, so updating another project's progress cannot starve us.
	for batch := range slices.Chunk(keys, recordFenceBatch) {
		where, args := recordFencePredicate(workspace, batch, tx.dialect == "sqlite")
		rows, err := tx.QueryContext(ctx, "SELECT field,record_key,version FROM record_versions WHERE deleted=0 AND "+where, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var key RecordKey
			var version int64
			if err := rows.Scan(&key.Kind, &key.ID, &version); err != nil {
				rows.Close()
				return err
			}
			if err := in.owner.reserve(ctx, uint64(len(key.ID))+192); err != nil {
				rows.Close()
				return err
			}
			in.records[key] = lockedRecordVersion{version: version}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

// Lock order for lifecycle writers: journal mode, account/session, SQL
// reference rows, existing issues ordered by ID, workspace number sequence
// (only creates, restores and moves), content, record and field versions,
// then workspace epochs in ID order. Never upgrade a shared epoch lock.
func (in *issueLifecycleInputs) begin(ctx context.Context, tx *sqlTx, payload any, selected *issueCreateInputs) error {
	g := in.grant
	actor, ok := actorFromContext(ctx)
	if !ok || actor.ID != g.actor {
		return ErrAuthForbidden
	}
	a := newSmallRecordAttempt(g.store, tx, in.owner, g.workspace, in.owner.source.Stamp(), in.owner.source)
	if tx.dialect == "sqlite" {
		if err := tx.beginRecordJournal(ctx); err != nil {
			return err
		}
	}
	var mode string
	if err := tx.QueryRowContext(ctx, "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1"+a.shareLock).Scan(&mode); err != nil {
		return err
	}
	// Attribution on an OAuth request is separate from the account row.
	actor.OAuthClientID, actor.Via = "", nil
	if err := a.checkSummaryAccount(ctx, actor, a.shareLock); err != nil {
		return err
	}
	if g.token != "" {
		expires, err := lockSessionLifetime(ctx, tx, g.workspace, g.token, g.actor)
		if errors.Is(err, ErrAuthExpired) {
			return ErrAuthForbidden
		}
		if err != nil {
			return err
		}
		in.expires = expires
	}
	if err := in.checkLifetime(); err != nil {
		return err
	}
	return in.lockReferences(ctx, tx, payload, selected)
}

func (in *issueLifecycleInputs) lock(ctx context.Context, tx *sqlTx, data domain.Bootstrap, policy bool) error {
	g := in.grant
	if hook, _ := ctx.Value(lifecycleFenceHookKey{}).(func()); hook != nil && tx.dialect != "sqlite" {
		hook()
	}
	var keys []RecordKey
	for key := range in.records {
		switch key.Kind {
		case "projects":
			if !slices.ContainsFunc(data.Projects, func(p domain.Project) bool { return p.ID == key.ID }) {
				continue
			}
		case "cycles":
			if !slices.ContainsFunc(data.Cycles, func(c domain.Cycle) bool { return c.ID == key.ID }) {
				continue
			}
		case "userSettings":
			if key.ID != g.actor {
				continue
			}
		}
		keys = append(keys, key)
	}
	slices.SortFunc(keys, compareRecordKeys)
	for len(keys) > 0 {
		update := in.rows.write[keys[0]]
		n := 1
		for n < min(len(keys), recordFenceBatch) && in.rows.write[keys[n]] == update {
			n++
		}
		batch := keys[:n]
		keys = keys[n:]
		actual, err := tx.lockRecordVersions(g.workspace, batch, update)
		if err != nil {
			return err
		}
		for _, key := range batch {
			if actual[key] != in.records[key] {
				return ErrConcurrentWrite
			}
		}
	}
	if err := fenceFieldVersions(tx, g.workspace, in.fields, in.counters); err != nil {
		return err
	}
	mode := authzEpochShared
	if policy {
		mode = authzEpochExclusive
	}
	if err := g.store.lockWriteAuthority(ctx, tx, g.WriteAuthority, mode); err != nil {
		return err
	}
	return checkRecordJournalCoverage(ctx, tx, g.workspace)
}

func (in *issueLifecycleInputs) checkLifetime() error {
	if !in.expires.IsZero() && !time.Now().Before(in.expires) {
		return ErrAuthForbidden
	}
	return in.grant.CheckDeadline()
}

// Called after the attempt's rollback. The event and every row written
// before COMMIT have the same outcome. Never advertise a safe retry after
// a successful or ambiguous commit, including a subsequent install error.
func issueLifecycleAttemptError(ctx context.Context, tx *sqlTx, err error) error {
	if err == nil || tx != nil && tx.commitStarted {
		return err
	}
	if errors.Is(err, sql.ErrTxDone) && ctx.Err() != nil {
		// database/sql can finish rolling back a timed-out transaction
		// before the blocked statement returns.
		err = ctx.Err()
	}
	return PreWriteDatabaseError(err)
}

func (in *issueLifecycleInputs) commit(ctx context.Context, tx *sqlTx) error {
	err := tx.commitChecked(nil, in.checkLifetime)
	if err != nil && tx.commitStarted {
		// An ambiguous commit must never be replayed.
		return errors.New("issue write outcome unknown, check the issue before retrying")
	}
	return err
}
