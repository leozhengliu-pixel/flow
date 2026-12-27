package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// Match the public connection's maximum page size. The record-batch limit
// applies to a different API and would refuse otherwise valid pages here.
const directoryUserMaxPage = 250

// beginDirectorySnapshot measures pool acquisition separately from BEGIN.
// The caller releases the connection as soon as the page has been read.
func (s *SQLiteStore) beginDirectorySnapshot(ctx context.Context) (*sqlTx, func(), error) {
	pool := s.db.DB
	if s.db.snapshots != nil && (s.db.useSQLiteSnapshots || s.db.isSQLiteSearchRead(ctx)) {
		pool = s.db.snapshots
	}
	wait := telemetry.Begin(ctx, telemetry.DirectoryConnection)
	conn, err := pool.Conn(ctx)
	wait.End()
	if err != nil {
		return nil, nil, err
	}
	begin := telemetry.Begin(ctx, telemetry.DirectoryTransaction)
	tx, err := conn.BeginTx(ctx, metadataReadOptions(s.dialect))
	begin.End()
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	read := &sqlTx{Tx: tx, readOnly: true, database: s.db, dialect: s.dialect, ctx: ctx}
	read.watchMySQLRead(metadataReadOptions(s.dialect))
	return read, sync.OnceFunc(func() {
		read.Rollback()
		conn.Close()
	}), nil
}

// PublicDirectoryRead owns a viewer's directory policy and page values. It
// keeps a SQL snapshot only until FinishSQL (or Close on error).
type PublicDirectoryRead struct {
	Data           domain.Bootstrap
	owner          *ResourceRead
	workspace      string
	stamp          copyStamp
	epoch          string
	borrowed       bool
	snapshot       context.Context
	finish         func()
	teams          []DirectoryTeamHeader
	workflowOwners map[string]string
}

func (r *PublicDirectoryRead) FinishSQL() {
	if r.finish != nil {
		r.finish()
		r.finish = nil
	}
	r.snapshot = nil
}

func (r *PublicDirectoryRead) Close() {
	r.FinishSQL()
	r.Data = domain.Bootstrap{}
	r.teams = nil
	r.workflowOwners = nil
	r.owner.Close()
}

var publicDirectorySnapshotFields = map[string][]string{
	"users":  {"workspace", "teams"},
	"teams":  {"workspace", "teams", "teamSettings", "teamParents"},
	"states": {"workspace", "teams", "teamSettings", "states"},
}

// directorySnapshot accepts only the original request transaction. A
// different workspace, a replaced reader or a fabricated stamp must never
// select an installed frame or a shared recovery for another request.
func (s *SQLiteStore) directorySnapshot(ctx context.Context, workspace, userID string) (issueReadBinding, string, error) {
	binding, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if !pinned || !s.BoundedMetadataEnabled() || !s.RecordJournalReady() || binding.workspace != workspace || !binding.matches(s, held) {
		return issueReadBinding{}, "", ErrPeerSnapshotRequired
	}
	if userID == "" || strings.HasPrefix(userID, "app_") {
		return issueReadBinding{}, "", ErrAuthForbidden
	}
	stamp, epoch, err := s.snapshotAccessStamp(ctx, binding.reader, workspace, nil)
	if err != nil {
		return issueReadBinding{}, "", err
	}
	if stamp != binding.stamp || epoch == "" {
		return issueReadBinding{}, "", ErrPeerSnapshotRequired
	}
	return binding, epoch, nil
}

// BeginPinnedPublicDirectory borrows the authorization transaction. The
// caller owns its end and must revalidate authority before sending the page.
func (s *SQLiteStore) BeginPinnedPublicDirectory(ctx context.Context, workspace, userID, kind string) (_ *PublicDirectoryRead, err error) {
	fields, ok := publicDirectorySnapshotFields[kind]
	if !ok {
		return nil, ErrMetadataRecordQuery
	}
	binding, epoch, err := s.directorySnapshot(ctx, workspace, userID)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	owner := &ResourceRead{store: s}
	read := &PublicDirectoryRead{owner: owner, workspace: workspace, borrowed: true, stamp: binding.stamp, epoch: epoch}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err = owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	defer telemetry.Begin(ctx, telemetry.DirectoryProjection).End()
	read.snapshot = owner.metadataOutputContext(ctx)
	return read.projectDirectory(ctx, binding.reader, userID, kind, fields)
}

// ProjectedDirectory applies team visibility using the viewer and grants from
// its SQL snapshot. Users need team policy only for the guest roster; workflow
// states are selected after credential narrowing.
func (r *InstalledMetadataRead) ProjectedDirectory(ctx context.Context, userID, kind string) (_ *PublicDirectoryRead, err error) {
	fields, ok := publicDirectorySnapshotFields[kind]
	if !ok {
		return nil, ErrMetadataRecordQuery
	}
	owner, bound, err := r.commentActionOwner(ctx)
	if err != nil {
		return nil, err
	}
	read := &PublicDirectoryRead{owner: owner, workspace: r.workspace}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	snapshot := owner.metadataOutputContext(bound)
	var tx *sqlTx
	if held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && held.database == r.store.db && held.workspace == r.workspace {
		if held.reader == nil {
			return nil, ErrMetadataRecordQuery
		}
		read.borrowed = true
		tx = held.reader
	} else {
		var finish func()
		tx, finish, err = r.store.beginDirectorySnapshot(ctx)
		if err != nil {
			return nil, err
		}
		read.finish = finish
		snapshot = context.WithValue(snapshot, workspaceReadKey{}, workspaceRead{database: r.store.db, workspace: r.workspace, reader: tx})
	}
	read.snapshot = snapshot
	project := telemetry.Begin(ctx, telemetry.DirectoryProjection)
	defer project.End()
	if read.stamp, read.epoch, err = r.store.accessStampAndEpoch(snapshot, r.workspace); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrAuthForbidden
		}
		return nil, err
	}
	if owner.source.Stamp().workspaceID != read.stamp.workspaceID {
		return nil, ErrAuthForbidden
	}
	return read.projectDirectory(bound, tx, userID, kind, fields)
}

func (read *PublicDirectoryRead) projectDirectory(bound context.Context, tx *sqlTx, userID, kind string, fields []string) (*PublicDirectoryRead, error) {
	owner, snapshot := read.owner, read.snapshot
	var err error
	read.Data.Workspace = domain.Workspace{ID: read.stamp.workspaceID, URLKey: read.workspace}
	if err = owner.directoryPrincipal(snapshot, &read.Data, userID); err != nil {
		return nil, err
	}
	// A non-guest roster is entirely SQL-backed, even when the installed
	// workspace is missing. All other pages need the policy frames.
	if kind != "users" || read.Data.ViewerRole == "guest" || read.epoch == "" {
		if err = owner.bindDirectorySnapshotSource(snapshot, tx, read.workspace, read.stamp, read.epoch, fields); err != nil {
			return nil, err
		}
	}
	if kind != "users" {
		read.FinishSQL()
	}
	if kind == "users" {
		if read.Data.ViewerRole == "guest" {
			if err = owner.directoryGuestTeams(bound, &read.Data); err != nil {
				return nil, err
			}
		}
	} else {
		var remember func(DirectoryTeamHeader)
		if kind == "teams" {
			remember = func(team DirectoryTeamHeader) { read.teams = append(read.teams, team) }
		}
		if err = owner.directoryTeams(bound, &read.Data, remember); err != nil {
			return nil, err
		}
		if kind == "teams" {
			policy := &DocumentRead{Data: read.Data, owner: owner}
			if err = policy.documentNativeField(bound, "teamParents", true); err != nil {
				return nil, err
			}
			read.Data = policy.Data
		}
		workflowSettings := read.Data.TeamSettings
		OmitAdminPrivateTeamsFromDirectory(&read.Data)
		allowed := visibleTeamSet(&read.Data, userID, read.Data.ViewerRole)
		read.Data.Teams = slices.DeleteFunc(read.Data.Teams, func(team domain.Team) bool { return !allowed[team.ID] })
		if kind == "states" {
			// Resolve through the original settings, including hidden parents,
			// and retain only the owner for each visible team.
			read.workflowOwners = make(map[string]string, len(allowed))
			for id := range allowed {
				if owner, ok := domain.WorkflowOwner(workflowSettings, id); ok {
					read.workflowOwners[id] = owner
				}
			}
		}
		for id := range read.Data.TeamSettings {
			if !allowed[id] {
				delete(read.Data.TeamSettings, id)
			}
		}
		for id, parent := range read.Data.TeamParents {
			if !allowed[id] || parent != "" && !allowed[parent] {
				delete(read.Data.TeamParents, id)
			}
		}
	}
	return read, bound.Err()
}

// A guest's roster is determined by their explicit, non-archived teams.
// Team settings and inherited grants do not expand it.
func (r *ResourceRead) directoryGuestTeams(ctx context.Context, data *domain.Bootstrap) error {
	wanted := make(map[string]bool, len(data.TeamMembers))
	for _, grant := range data.TeamMembers {
		if grant.Role != "" {
			wanted[grant.TeamID] = true
		}
	}
	if len(wanted) == 0 {
		return ctx.Err()
	}
	rows, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	defer func() { rows.EndDirectoryRows(examined) }()
	load := func(reserve func(int64) error, selected map[string]bool) (map[string]bool, error) {
		archived := map[string]bool{}
		err := visitDirectoryHeaders(ctx, r, "teams", []string{"ID", "ArchivedAt"}, func(_ metadataLogicalNode, v reflect.Value) error {
			examined++
			team := v.Interface().(domain.Team)
			if selected != nil && !selected[team.ID] {
				return nil
			}
			if _, exists := archived[team.ID]; exists {
				return nil
			}
			if err := reserve(int64(128 + 2*len(team.ID))); err != nil {
				return err
			}
			archived[team.ID] = team.ArchivedAt != nil
			return nil
		})
		return archived, err
	}
	index, err := directoryIndexFor(ctx, r, "teams", func(reserve func(int64) error) (map[string]bool, error) {
		return load(reserve, nil)
	})
	if errors.Is(err, errDirectoryIndexFull) {
		index, err = load(func(bytes int64) error { return r.reserve(ctx, uint64(bytes)) }, wanted)
	}
	if err != nil {
		return err
	}
	for id := range wanted {
		examined++
		if archived, found := index[id]; found && !archived {
			data.Teams = append(data.Teams, domain.Team{ID: id})
		}
	}
	return ctx.Err()
}

func checkDirectorySource(source *metadataLogicalSource, stamp copyStamp) error {
	installed := source.Stamp()
	if installed.workspaceID != stamp.workspaceID {
		return ErrAuthForbidden
	}
	if source.lacksCommit(stamp) {
		return ErrResourceAccessChanged
	}
	return nil
}

func (r *ResourceRead) bindDirectorySnapshotSource(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, epoch string, fields []string) error {
	if r.source == nil && issueRecordSQLSnapshot(ctx) {
		return r.recoverSnapshotSource(ctx, tx, workspace, stamp, fields)
	}
	err := checkDirectorySource(r.source, stamp)
	if epoch != "" && errors.Is(err, ErrResourceAccessChanged) {
		return r.recoverSnapshotSource(ctx, tx, workspace, stamp, fields)
	}
	return err
}

// adoptDirectorySnapshotSource looks for a local install that raced the
// snapshot's first read. The entire stamp must match before sharing frames.
func (r *ResourceRead) adoptDirectorySnapshotSource(ctx context.Context, workspace string, stamp copyStamp) bool {
	var current *metadataLogicalSource
	var err error
	if issueRecordSQLSnapshot(ctx) {
		if state := r.store.pinnedSnapshotState(ctx, workspace, stamp.workspaceID); state != nil && state.browserSource != nil {
			current = state.browserSource
			err = current.Retain()
		} else {
			current, err = r.store.retainInstalledSourceAt(ctx, workspace, stamp)
		}
	} else {
		current, err = r.store.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	}
	if err != nil || current == nil {
		return false
	}
	if current.Stamp() != stamp || current.behind.Load() {
		current.Release()
		return false
	}
	if r.source != nil {
		r.source.Release()
	}
	r.source = current
	return true
}

// The revision selects a coherent projection. The policy epoch and credential
// checks still protect delivery after this snapshot is released.
func (r *ResourceRead) recoverSnapshotSource(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, fields []string) error {
	return r.recoverDirectorySource(ctx, tx, workspace, stamp, fields, true)
}

func (r *ResourceRead) recoverDirectorySource(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, fields []string, normalize bool) error {
	mode := directoryStored
	if normalize {
		mode = directoryNormalized
	}
	return r.recoverDirectoryFields(ctx, tx, workspace, stamp, fields, mode)
}

type directoryRecoveryMode uint8

const (
	directoryStored directoryRecoveryMode = iota
	directoryNormalized
	directoryProjects
	directoryInlineProjects
)

func (r *ResourceRead) recoverDirectoryFields(ctx context.Context, tx *sqlTx, workspace string, stamp copyStamp, fields []string, mode directoryRecoveryMode) error {
	if r.adoptDirectorySnapshotSource(ctx, workspace, stamp) {
		return nil
	}
	key, shared := snapshotRecoveryKeyFor(ctx, workspace, stamp, fields, mode == directoryNormalized || mode == directoryInlineProjects)
	key.inlineProjects = mode == directoryInlineProjects
	key.deltaOnly = r.deltaOnly
	// Only unscoped project pages with complete coverage can share a
	// derivation. Keep them separate from raw reads and other generations.
	if mode == directoryProjects && !key.scoped && r.store.metadataResidency != nil && r.store.metadataResidency.requireCoverage && r.store.RecordJournalReady() {
		coverage, args := recordJournalCoverageSQL(tx, workspace)
		err := tx.QueryRowContext(ctx, `SELECT CASE WHEN (`+coverage+`)=0 AND m.capturing=1
			AND NOT (`+r.store.recordJournalWorkspaceMarkersSQL()+`) THEN m.generation ELSE '' END
			FROM workspace_states w CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND m.id=1`,
			append(args, workspace)...).Scan(&key.projectGeneration)
		if err != nil {
			return err
		}
	}
	if !shared || r.store.metadataResidency == nil {
		return r.recoverDirectorySourceAlone(ctx, tx, fields, key)
	}
	// One recovery per workspace generation and field set runs at a time
	// (snapshot_recovery_flight.go).
	flights := &r.store.metadataResidency.snapshotRecoveries
	for {
		flight, leader := flights.join(key)
		if leader {
			return r.leadSnapshotRecovery(ctx, tx, fields, key, flight)
		}
		source, retry, err := flights.wait(ctx, flight)
		if err == nil {
			if r.source != nil {
				r.source.Release()
			}
			r.source = source
			return nil
		}
		if !retry || ctx.Err() != nil {
			return err
		}
		// The leader stopped for its own reasons. A recovery of this
		// generation may have been installed meanwhile.
		if r.adoptDirectorySnapshotSource(ctx, workspace, stamp) {
			return nil
		}
	}
}

func (r *ResourceRead) leadSnapshotRecovery(ctx context.Context, tx *sqlTx, fields []string, key snapshotRecoveryKey, flight *snapshotRecoveryFlight) (err error) {
	flights := &r.store.metadataResidency.snapshotRecoveries
	finished := false
	defer func() {
		if !finished {
			// A panic: waiters recover on their own.
			flights.finish(key, flight, nil, errSnapshotRecoveryAbandoned, true)
		}
	}()
	if hook := snapshotRecoveryLeading.Load(); hook != nil {
		(*hook)(ctx)
	}
	err = r.recoverDirectorySourceAlone(ctx, tx, fields, key)
	// The leader's own deadline or work admission ended its recovery: a
	// waiter recovers instead. Any other error is the generation's.
	retry := err != nil && (ctx.Err() != nil || errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, errMetadataWorkContended))
	finished = true
	flights.finish(key, flight, r.source, err, retry)
	return err
}

// recoverDirectorySourceAlone recovers the generation at tx's snapshot,
// whose stored stamp is key.stamp. A normalized recovery outside a request's
// authorization scope derives it from the known publication when it can: the
// rows changed since that publication instead of every row of fields (under
// concurrent writers the full read took seconds). The derived generation
// holds every field, normalized as an installed one is.
func (r *ResourceRead) recoverDirectorySourceAlone(ctx context.Context, tx *sqlTx, fields []string, key snapshotRecoveryKey) error {
	parser, release, err := r.store.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	if !key.scoped && !key.inlineProjects && (key.normalize || key.projectGeneration != "") {
		source, derived, err := r.store.snapshotSourceFromKnown(parser, tx, key, r)
		// Changes too large to derive are read in full. A delta reader waits
		// for the installation or uses its own fallback instead.
		if err != nil && !errors.Is(err, ErrMetadataPageBudget) {
			return err
		}
		if derived {
			// Directory readers only need the typed fields. Drop the private
			// build's version maps before sharing it with waiters. An exact
			// publication can also be returned here and owns another reference.
			source.mu.Lock()
			if source.refs == 1 {
				source.fenceState.Store(nil)
			}
			source.mu.Unlock()
			if r.source != nil {
				r.source.Release()
			}
			r.source = source
			return nil
		}
	}
	if r.deltaOnly {
		return ErrPeerSnapshotRequired
	}
	snapshotRecoveryFullReads.Add(1)
	return r.readDirectorySource(parser, tx, key.workspace, fields, key.normalize, nil)
}

func (r *ResourceRead) readDirectorySource(parser context.Context, tx *sqlTx, workspace string, fields []string, normalize bool, shared map[string]metadataLogicalNode) error {
	s := r.store
	part := make(map[string]bool, len(fields))
	for _, field := range fields {
		part[field] = true
	}
	var supplied map[string]reflect.Value
	if scope, ok := parser.Value(authorizationSnapshotKey{}).(authorizationSnapshotScope); ok && scope.projectHeaders != nil {
		supplied = map[string]reflect.Value{"projects": reflect.ValueOf(scope.projectHeaders)}
	}
	requireCoverage := s.metadataResidency != nil && s.metadataResidency.requireCoverage
	raw, err := s.readRawMetadataLogicalSourcePart(parser, tx, workspace, requireCoverage, part, supplied, shared)
	if err != nil {
		return err
	}
	if err := validateMetadataLogicalRootIdentity(parser, raw); err != nil {
		raw.Release()
		return err
	}
	if normalize {
		canonical, err := s.normalizeMetadataLogicalSourceIn(parser, raw, nil, tx.preparation)
		raw.Release()
		if err != nil {
			return err
		}
		raw = canonical
	}
	if r.source != nil {
		r.source.Release()
	}
	r.source = raw
	return nil
}

func (r *ResourceRead) directoryPrincipal(ctx context.Context, data *domain.Bootstrap, userID string) error {
	if userID == "" {
		return ErrAuthForbidden
	}
	rows := telemetry.Begin(ctx, telemetry.DirectoryRows)
	examined := 0
	user, role, members, err := r.store.resourceAccessPrincipal(ctx, data.Workspace.ID, userID, func(bytes uint64) error {
		examined++
		return r.reserve(ctx, bytes)
	})
	rows.EndDirectoryRows(examined)
	if err != nil {
		return err
	}
	data.Viewer, data.ViewerRole, data.TeamMembers = user, role, members
	return nil
}

type DirectoryTeamHeader struct {
	Team domain.Team
	node metadataLogicalNode
}

func (r *PublicDirectoryRead) VisitTeams(ctx context.Context, visit func(DirectoryTeamHeader)) error {
	allowed := make(map[string]bool, len(r.Data.Teams))
	for _, team := range r.Data.Teams {
		allowed[team.ID] = true
	}
	rows, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	defer func() { rows.EndDirectoryRows(examined) }()
	for _, header := range r.teams {
		if err := ctx.Err(); err != nil {
			return err
		}
		if allowed[header.Team.ID] {
			visit(header)
		}
		examined++
	}
	return nil
}

func (r *PublicDirectoryRead) Team(ctx context.Context, header DirectoryTeamHeader) (domain.Team, error) {
	stage := telemetry.Begin(ctx, telemetry.DirectoryRows)
	defer stage.EndDirectoryRows(1)
	value, err := r.owner.node(ctx, header.node, true)
	if err != nil {
		return domain.Team{}, err
	}
	return value.Interface().(domain.Team), nil
}

func (r *ResourceRead) directoryTeams(ctx context.Context, data *domain.Bootstrap, remember func(DirectoryTeamHeader)) error {
	stage, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	defer func() { stage.EndDirectoryRows(examined) }()
	fields := []string{"ID", "Key", "Name", "Private", "ArchivedAt", "RetiredAt", "ExternalSource"}
	if remember != nil {
		fields = append(fields, "CreatedAt", "UpdatedAt")
	}
	if err := r.visitNative(ctx, "teams", func(_ int, node metadataLogicalNode) error {
		examined++
		value, err := r.projectNode(ctx, node, fields...)
		if err != nil {
			return err
		}
		team := value.Interface().(domain.Team)
		data.Teams = append(data.Teams, team)
		if remember != nil {
			node.window = nil
			remember(DirectoryTeamHeader{Team: team, node: node})
		}
		return nil
	}); err != nil {
		return err
	}
	data.TeamSettings = make(map[string]domain.TeamSettings, len(data.Teams))
	field, _, _ := metadataLogicalField("teamSettings")
	return r.source.fields[field].Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		examined++
		value, err := r.projectNode(ctx, node, "Access", "MembershipRestriction", "ParentTeamID", "InheritWorkflowStatuses")
		if err == nil {
			data.TeamSettings[key.String()] = value.Interface().(domain.TeamSettings)
		}
		return err
	})
}

// Validate checks live authority after the page has released its snapshot.
func (r *PublicDirectoryRead) Validate(ctx context.Context) error {
	if r.borrowed {
		return ctx.Err()
	}
	defer telemetry.Begin(ctx, telemetry.DirectoryAuthority).End()
	stamp, epoch, err := r.owner.store.accessStampAndEpoch(ctx, r.workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrResourceAccessChanged
	}
	if err != nil {
		return err
	}
	if stamp.workspaceID != r.stamp.workspaceID || epoch != r.epoch || epoch == "" && stamp != r.stamp {
		return ErrResourceAccessChanged
	}
	return ctx.Err()
}

type DirectoryStateHeader struct {
	State domain.WorkflowState
	node  metadataLogicalNode
}

// EffectiveWorkflowHeaders reads the workflows of matching teams in Data.Teams
// after the caller has applied the credential scope. The returned sequence
// preserves every team occurrence, including teams that share a workflow.
func (r *PublicDirectoryRead) EffectiveWorkflowHeaders(ctx context.Context, match func(domain.Team) bool) ([]string, map[string][]DirectoryStateHeader, error) {
	var sequence []string
	families := map[string]bool{}
	for _, team := range r.Data.Teams {
		if owner, ok := r.workflowOwners[team.ID]; ok && match(team) {
			sequence = append(sequence, owner)
			families[owner] = true
		}
	}
	if len(sequence) > 0 {
		families[""] = true // Workspace defaults for owners without a custom workflow.
	}
	headers, err := r.workflowHeaders(ctx, families)
	if err != nil {
		return nil, nil, err
	}
	for i, owner := range sequence {
		if len(headers[owner]) == 0 {
			sequence[i] = ""
		}
	}
	return sequence, headers, nil
}

// Candidate bodies stay in the installed source until a page selects them.
func (r *PublicDirectoryRead) workflowHeaders(ctx context.Context, teamIDs map[string]bool) (map[string][]DirectoryStateHeader, error) {
	result := make(map[string][]DirectoryStateHeader, len(teamIDs))
	if len(teamIDs) == 0 {
		return result, ctx.Err()
	}
	projection := telemetry.Begin(ctx, telemetry.DirectoryProjection)
	defer projection.End()
	index, err := directoryIndexFor(ctx, r.owner, "states", func(reserve func(int64) error) (map[string][]DirectoryStateHeader, error) {
		return r.buildWorkflowIndex(ctx, nil, reserve)
	})
	if errors.Is(err, errDirectoryIndexFull) {
		return r.buildWorkflowIndex(ctx, teamIDs, func(bytes int64) error { return r.owner.reserve(ctx, uint64(bytes)) })
	}
	if err != nil {
		return nil, err
	}
	for id := range teamIDs {
		result[id] = index[id]
	}
	return result, ctx.Err()
}

func (r *PublicDirectoryRead) buildWorkflowIndex(ctx context.Context, teams map[string]bool, reserve func(int64) error) (map[string][]DirectoryStateHeader, error) {
	result := map[string][]DirectoryStateHeader{}
	rows, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	defer func() { rows.EndDirectoryRows(examined) }()
	err := visitDirectoryHeaders(ctx, r.owner, "states", []string{"ID", "TeamID", "Name", "Type", "Position"}, func(node metadataLogicalNode, v reflect.Value) error {
		examined++
		state := v.Interface().(domain.WorkflowState)
		if teams != nil && !teams[state.TeamID] {
			return nil
		}
		if err := reserve(int64(512 + 4*(len(state.ID)+len(state.TeamID)+len(state.Name)+len(state.Type)))); err != nil {
			return err
		}
		node.window = nil
		result[state.TeamID] = append(result[state.TeamID], DirectoryStateHeader{State: state, node: node})
		return nil
	})
	for _, family := range result {
		slices.SortStableFunc(family, func(a, b DirectoryStateHeader) int {
			if a.State.Position < b.State.Position {
				return -1
			}
			if a.State.Position > b.State.Position {
				return 1
			}
			return strings.Compare(a.State.Name, b.State.Name)
		})
		// Connection order is by descending ID. Equal IDs keep the order
		// established by statesForTeam's position and name sort.
		slices.SortStableFunc(family, func(a, b DirectoryStateHeader) int { return strings.Compare(b.State.ID, a.State.ID) })
	}
	return result, err
}

func (r *PublicDirectoryRead) WorkflowState(ctx context.Context, header DirectoryStateHeader) (domain.WorkflowState, error) {
	if header.node.source == nil {
		return domain.WorkflowState{}, ErrMetadataRecordQuery
	}
	stage := telemetry.Begin(ctx, telemetry.DirectoryRows)
	defer stage.EndDirectoryRows(1)
	value, err := r.owner.node(ctx, header.node, true)
	if err != nil {
		return domain.WorkflowState{}, err
	}
	return value.Interface().(domain.WorkflowState), nil
}

type DirectoryUserHeader struct {
	User     domain.User
	Role     string
	JoinedAt time.Time
}

type DirectoryUserKey struct {
	ID       string
	JoinedAt time.Time
}

type DirectoryUserPage struct {
	Keys            []DirectoryUserKey
	HasPreviousPage bool
	HasNextPage     bool
}

func (r *PublicDirectoryRead) directoryUsersWhere() (string, []any) {
	const members = " FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id"
	workspace := r.Data.Workspace.ID
	if r.Data.ViewerRole != "guest" {
		return members + " WHERE m.workspace_id=?", []any{workspace}
	}
	if len(r.Data.Teams) == 0 {
		return members + " WHERE m.workspace_id=? AND m.user_id=?", []any{workspace, r.Data.Viewer.ID}
	}
	ids := make([]string, 0, len(r.Data.Teams))
	for _, team := range r.Data.Teams {
		ids = append(ids, team.ID)
	}
	// Start with the authorized rosters. The workspace membership index can
	// then look up those users even when the guest sees very few members.
	teams, values := bindList("team_id", ids)
	roster := `SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=?
		UNION SELECT user_id FROM team_memberships WHERE workspace_id=? AND ` + teams
	return ` FROM (` + roster + `) roster JOIN workspace_memberships m ON m.user_id=roster.user_id
		JOIN auth_users u ON u.id=m.user_id WHERE m.workspace_id=?`, append(append([]any{workspace, r.Data.Viewer.ID, workspace}, values...), workspace)
}

// PageUserKeys uses the indexed membership order for unfiltered pages.
func (r *PublicDirectoryRead) PageUserKeys(after, before *DirectoryUserKey, size int, backward, includeDisabled bool) (page DirectoryUserPage, err error) {
	ctx := r.snapshot
	if ctx == nil || size < 1 || size > directoryUserMaxPage || after != nil && before != nil {
		return page, ErrMetadataRecordQuery
	}
	where, args := r.directoryUsersWhere()
	if !includeDisabled {
		// Application decoration can change the auth row's active flag.
		where += ` AND (u.active=1 OR SUBSTR(m.user_id,1,4)='app_')`
	}
	cursor, direction := after, "<"
	if before != nil {
		cursor, direction = before, ">"
	}
	stage, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	defer func() { stage.EndDirectoryRows(examined) }()
	if cursor != nil {
		outside, err := r.seekUserKeys(ctx, where, args, cursor, 1, after != nil, true, includeDisabled, &examined)
		if err != nil {
			return page, err
		}
		page.HasPreviousPage = after != nil && len(outside) != 0
		page.HasNextPage = before != nil && len(outside) != 0
		predicate, values := directoryUserBound(r.owner.store.dialect, cursor.ID, formatStoredTime(cursor.JoinedAt), direction, false)
		where, args = where+predicate, append(args, values...)
	}
	keys, err := r.seekUserKeys(ctx, where, args, nil, size+1, backward, false, includeDisabled, &examined)
	if err != nil {
		return page, err
	}
	page.Keys = keys[:min(len(keys), size)]
	if backward {
		page.HasPreviousPage = page.HasPreviousPage || len(keys) > size
		slices.Reverse(page.Keys)
	} else {
		page.HasNextPage = page.HasNextPage || len(keys) > size
	}
	return page, ctx.Err()
}

func directoryUserBound(dialect, id, at, direction string, inclusive bool) (string, []any) {
	comparison := direction
	if inclusive {
		comparison += "="
	}
	return ` AND (m.joined_at` + direction + `? OR (m.joined_at=? AND ` + directoryUserIDOrder(dialect, "m.") + comparison + `?))`, []any{at, at, id}
}

func (r *PublicDirectoryRead) seekUserKeys(ctx context.Context, where string, args []any, cursor *DirectoryUserKey, limit int, backward, inclusive, includeDisabled bool, examined *int) ([]DirectoryUserKey, error) {
	s := r.owner.store
	order, direction := " DESC", "<"
	if backward {
		order, direction = " ASC", ">"
	}
	idOrder := directoryUserIDOrder(s.dialect, "m.")
	var id, at string
	if cursor != nil {
		id, at = cursor.ID, formatStoredTime(cursor.JoinedAt)
	}
	type candidate struct {
		id, joined string
		active     int
	}
	keys := make([]DirectoryUserKey, 0, limit)
	for len(keys) < limit {
		predicate, values := "", slices.Clone(args)
		if id != "" {
			bound, params := directoryUserBound(s.dialect, id, at, direction, inclusive)
			predicate, values = bound, append(values, params...)
		}
		wanted := limit - len(keys)
		rows, err := s.db.QueryContext(ctx, `SELECT m.user_id,m.joined_at,u.active`+where+predicate+` ORDER BY m.joined_at`+order+`,`+idOrder+order+` LIMIT ?`, append(values, wanted)...)
		if err != nil {
			return nil, err
		}
		batch := make([]candidate, 0, wanted)
		for rows.Next() {
			(*examined)++
			var row candidate
			if err := rows.Scan(&row.id, &row.joined, &row.active); err != nil {
				rows.Close()
				return nil, err
			}
			batch = append(batch, row)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		for _, row := range batch {
			active := row.active == 1
			if !includeDisabled && strings.HasPrefix(row.id, "app_") {
				app, err := s.BeginApplicationAccessRead(ctx, row.id, "user")
				if err != nil {
					return nil, err
				}
				active = app.User.Active
				app.Close()
			}
			if includeDisabled || active {
				joined, _ := time.Parse(time.RFC3339Nano, row.joined)
				keys = append(keys, DirectoryUserKey{ID: row.id, JoinedAt: joined})
			}
		}
		if len(batch) < wanted {
			break
		}
		last := batch[len(batch)-1]
		id, at, inclusive = last.id, last.joined, false
	}
	return keys, ctx.Err()
}

func directoryUserIDOrder(dialect, prefix string) string {
	switch dialect {
	case "mysql":
		return prefix + "directory_user_id"
	case "postgres":
		return prefix + `user_id COLLATE "C"`
	default:
		return prefix + "user_id"
	}
}

// VisitUsers streams filter and order inputs out of the live membership
// snapshot. Identity subjects, avatars and full profiles are read by Users
// only for the chosen page. Guest roster filtering precedes cursor selection.
func (r *PublicDirectoryRead) VisitUsers(visit func(DirectoryUserHeader)) error {
	ctx := r.snapshot
	if ctx == nil {
		return ErrMetadataRecordQuery
	}
	s := r.owner.store
	where, args := r.directoryUsersWhere()
	stage, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	defer func() { stage.EndDirectoryRows(examined) }()
	rows, err := s.db.QueryContext(ctx, `SELECT u.id,u.name,u.display_name,COALESCE(u.email,''),u.active,m.role,m.joined_at`+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var apps []DirectoryUserHeader
	for rows.Next() {
		examined++
		var header DirectoryUserHeader
		var joined string
		var active int
		u := &header.User
		if err := rows.Scan(&u.ID, &u.Name, &u.DisplayName, &u.Email, &active, &header.Role, &joined); err != nil {
			return err
		}
		u.Active = active == 1
		header.JoinedAt, _ = time.Parse(time.RFC3339Nano, joined)
		if strings.HasPrefix(u.ID, "app_") {
			if err := r.owner.reserve(ctx, 8192); err != nil {
				return err
			}
			apps = append(apps, header)
		} else {
			visit(header)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, app := range apps {
		if err := s.decorateAppUser(ctx, &app.User); err != nil {
			return err
		}
		visit(app)
	}
	return ctx.Err()
}

func (r *PublicDirectoryRead) Users(ids []string) (map[string]domain.User, error) {
	users := make(map[string]domain.User, len(ids))
	if len(ids) == 0 {
		return users, nil
	}
	ctx := r.snapshot
	if ctx == nil || len(ids) > directoryUserMaxPage {
		return nil, ErrMetadataRecordQuery
	}
	if err := r.owner.reserve(ctx, uint64(len(ids))*32<<10); err != nil {
		return nil, err
	}
	s := r.owner.store
	where, args := bindList("m.user_id", ids)
	stage, examined := telemetry.Begin(ctx, telemetry.DirectoryRows), 0
	defer func() { stage.EndDirectoryRows(examined) }()
	rows, err := s.db.QueryContext(ctx, workspaceMembersSQL+` AND `+where, append([]any{r.Data.Workspace.ID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		examined++
		member, err := scanWorkspaceMember(rows)
		if err != nil {
			return nil, err
		}
		users[member.User.ID] = member.User
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for id, user := range users {
		if err := s.decorateAppUser(ctx, &user); err != nil {
			return nil, err
		}
		users[id] = user
	}
	return users, ctx.Err()
}
