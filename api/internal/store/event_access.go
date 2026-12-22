package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
)

var ErrEventSourceBudget = errors.New("realtime source exceeds its budget")

// ErrEventAccessStale reports that an event access could not be proven
// against its policy source because the workspace metadata revision moved
// while it was resolved or validated (an unrelated metadata write, such as
// API key usage telemetry, committed in between). It is not a denial: the
// caller selects a current source and resolves again. It still matches
// ErrAuthForbidden, so a caller that cannot retry keeps failing closed.
var ErrEventAccessStale = fmt.Errorf("%w: event policy source changed during resolution", ErrAuthForbidden)

const eventSourceMaxReferences = 4096

// EventSourceVersion includes legacy issue writers as well as metadata
// writers. A team move must retire a source even when no metadata row changed.
type EventSourceVersion struct {
	WorkspaceID      string
	Metadata, Issues int64
}

const realtimeSourceVersionColumns = `workspace_id,
	 (SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind='metadata'),
	 ` + issueProjectionRevisionSQL

func (s *SQLiteStore) RealtimeSourceVersion(ctx context.Context, workspace string) (EventSourceVersion, error) {
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return EventSourceVersion{}, err
	}
	// Route only the live proof. Sync pages call eventSourceVersionAt
	// directly and must retain their bound SQL snapshot.
	return s.eventSourceVersionAt(s.db.withCriticalReads(ctx), workspace)
}

func (s *SQLiteStore) eventSourceVersionAt(ctx context.Context, workspace string) (EventSourceVersion, error) {
	var version EventSourceVersion
	err := s.db.QueryRowContext(ctx, `SELECT `+realtimeSourceVersionColumns+` FROM workspace_states WHERE workspace_key=?`, workspace, workspace, workspace, workspace).Scan(&version.WorkspaceID, &version.Metadata, &version.Issues)
	return version, err
}

// RealtimeSourceVersionAndEpoch checks both delivery proofs in one live read.
func (s *SQLiteStore) RealtimeSourceVersionAndEpoch(ctx context.Context, workspace string) (EventSourceVersion, string, error) {
	if !s.RealtimeEpochsReady() {
		version, err := s.RealtimeSourceVersion(ctx, workspace)
		return version, "", err
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return EventSourceVersion{}, "", err
	}
	var version EventSourceVersion
	var epoch int64
	var generation string
	var enabled int
	err = s.db.QueryRowContext(s.db.withCriticalReads(ctx), `SELECT `+realtimeSourceVersionColumns+`,
	 COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=`+recordJournalIdentity(s.db, "workspace_states.workspace_id")+`),0),m.generation,m.enabled
	 FROM workspace_states CROSS JOIN record_journal_mode m WHERE workspace_key=? AND m.id=1`, workspace, workspace, workspace, workspace).
		Scan(&version.WorkspaceID, &version.Metadata, &version.Issues, &epoch, &generation, &enabled)
	if err != nil || enabled == 0 {
		return version, "", err
	}
	return version, generation + ":" + strconv.FormatInt(epoch, 10), nil
}

// EventForeignEpoch binds a cross-workspace OAuth application registration
// to its home workspace's authorization epoch. Suspending the app or reducing
// its scopes in that home workspace moves only the home epoch.
type EventForeignEpoch struct {
	WorkspaceKey string
	WorkspaceID  string
	AuthzEpoch   string
}

// LiveEventAccessPolicy supplies the server's shared connect-path validators
// for ResolveLiveEventAccess so live delivery enforces the exact same session
// and application policies without duplicating them.
type LiveEventAccessPolicy struct {
	ApplicationApproved func(*domain.Bootstrap, string, []string) bool
	CheckSession        func(context.Context, domain.WorkspaceSettings, string, SessionAuthentication) error
}

// EventAccess binds immutable resource access policy to a source snapshot. Cached policy
// must match live authority at delivery, never just when an event is queued.
type EventAccess struct {
	AccessContext
	version       EventSourceVersion
	source        *EventPolicySource
	expiresAt     *time.Time
	foreignEpochs []EventForeignEpoch
}

func (a EventAccess) ForeignEpochs() []EventForeignEpoch { return a.foreignEpochs }

// EventPolicySource is the immutable workspace policy shared by an event's
// viewers. Principal contexts are validated by epoch at the delivery boundary.
type EventPolicySource struct {
	store        *SQLiteStore
	workspace    string
	version      EventSourceVersion
	metadata     domain.Bootstrap
	authSettings domain.WorkspaceSettings
	bytes        int
	live         *liveTeamSlot
	installed    bool // projected from a matching logical image, not sparse SQL
}

type eventPolicySourceKey struct{}

func eventPolicySourceFor(ctx context.Context, s *SQLiteStore, workspace string, stamp copyStamp) (domain.Bootstrap, bool) {
	source, ok := ctx.Value(eventPolicySourceKey{}).(*EventPolicySource)
	if !ok || source.store != s || source.workspace != workspace || source.version.WorkspaceID != stamp.workspaceID || source.version.Metadata != stamp.revision {
		return domain.Bootstrap{}, false
	}
	return source.metadata, true
}

func (source *EventPolicySource) Bytes() int                  { return source.bytes }
func (source *EventPolicySource) WorkspaceKey() string        { return source.workspace }
func (source *EventPolicySource) Version() EventSourceVersion { return source.version }
func (source *EventPolicySource) AuthWorkspaceSettings() domain.WorkspaceSettings {
	return source.authSettings
}
func (source *EventPolicySource) HasTeam(id string) bool {
	return slices.ContainsFunc(source.metadata.Teams, func(team domain.Team) bool { return team.ID == id })
}
func (source *EventPolicySource) DocumentClosedTeams(document domain.Document) []string {
	return NewDocumentLinkScope(source.metadata.Teams, source.metadata.TeamSettings).ClosedTeams(document)
}

func (s *SQLiteStore) ReadEventPolicySource(ctx context.Context, workspace string, version EventSourceVersion) (*EventPolicySource, error) {
	if s.BoundedMetadataEnabled() {
		return s.readBoundedEventPolicySource(ctx, workspace, version)
	}
	s.mu.RLock()
	data, ok := s.workspaces[workspace]
	known, exact := s.copyRevisionLocked(workspace)
	current := ok && exact && known.workspaceID == version.WorkspaceID && known.revision == version.Metadata
	if current {
		data = resourcePolicyMetadata(data)
	}
	s.mu.RUnlock()
	if !current {
		var err error
		data, err = s.resourcePolicyRecords(ctx, workspace, version.WorkspaceID)
		if err != nil {
			return nil, err
		}
	}
	return newEventPolicySource(s, workspace, version, data)
}

func (a EventAccess) SourceVersion() EventSourceVersion { return a.version }
func (a EventAccess) PolicySource() *EventPolicySource  { return a.source }
func (a EventAccess) WorkspaceKey() string {
	if a.policy == nil {
		return ""
	}
	return a.policy.workspace
}

func (a EventAccess) Validate(ctx context.Context) error {
	if a.policy == nil {
		return ErrAuthForbidden
	}
	return a.policy.store.ValidateEventAccess(ctx, a)
}

func (s *SQLiteStore) RefreshEventAccess(ctx context.Context, source *EventPolicySource, previous EventAccess) (EventAccess, error) {
	if err := previous.checkBinding(s); err != nil {
		return EventAccess{}, err
	}
	return s.ResolveEventAccessFromSource(ctx, source, previous.PrincipalID, previous.policy.key)
}

func (a EventAccess) PermissionFingerprint() string {
	if a.policy == nil {
		return ""
	}
	data := a.policy.metadata
	query, err := a.RealtimeQuery()
	if err != nil {
		return ""
	}
	rows, members := []string{}, []string{}
	for _, team := range data.Teams {
		if TeamRowVisible(data, team.ID, a.PrincipalID, data.ViewerRole) {
			rows = append(rows, team.ID)
		}
	}
	for _, member := range data.TeamMembers {
		members = append(members, member.TeamID)
	}
	slices.Sort(rows)
	slices.Sort(members)
	slices.Sort(query.Access.VisibleTeamIDs)
	slices.Sort(query.Access.ArchivedTeamIDs)
	raw, _ := json.Marshal(struct {
		Workspace, Principal, Credential, Role string
		Active, Deleted, App                   bool
		AppTeams, Members, Rows                []string
		Access                                 *IssueRecordAccess
	}{a.WorkspaceID, a.PrincipalID, a.CredentialScope, data.ViewerRole, data.Viewer.Active, data.Viewer.Deleted, data.Viewer.App, data.Viewer.AppTeamIDs, members, rows, query.Access})
	sum := sha256.Sum256(raw)
	return string(sum[:])
}

// eventAccessAttempts bounds how often ResolveEventAccess reads a new source
// after a metadata write raced the previous one (ErrEventAccessStale).
const eventAccessAttempts = 3

func (s *SQLiteStore) ResolveEventAccess(ctx context.Context, workspace, principal string, key *domain.APIKey) (EventAccess, error) {
	for attempt := 1; ; attempt++ {
		version, err := s.RealtimeSourceVersion(ctx, workspace)
		if err != nil {
			return EventAccess{}, err
		}
		source, err := s.ReadEventPolicySource(ctx, workspace, version)
		if err != nil {
			return EventAccess{}, err
		}
		access, err := s.ResolveEventAccessFromSource(ctx, source, principal, key)
		if !errors.Is(err, ErrEventAccessStale) || attempt == eventAccessAttempts || ctx.Err() != nil {
			return access, err
		}
	}
}

// RefreshEventResetAccess proves that a session can request a new
// baseline after an authorization epoch change. The fingerprint covers
// workspace and team access. It does not authorize reuse of projected data.
func (s *SQLiteStore) RefreshEventResetAccess(ctx context.Context, previous EventAccess) (EventAccess, error) {
	if !s.RecordJournalReady() || previous.checkBinding(s) != nil || !previous.MatchesCredential(nil) {
		return EventAccess{}, ErrAuthForbidden
	}
	current, err := s.ResolveEventAccess(ctx, previous.WorkspaceKey(), previous.PrincipalID, nil)
	if err != nil {
		return EventAccess{}, err
	}
	fingerprint := previous.PermissionFingerprint()
	if current.AuthzEpoch == previous.AuthzEpoch || current.version == previous.version ||
		fingerprint == "" || current.PermissionFingerprint() != fingerprint {
		return EventAccess{}, ErrAuthForbidden
	}
	return current, nil
}

func (s *SQLiteStore) ResolveEventAccessFromSource(ctx context.Context, source *EventPolicySource, principal string, key *domain.APIKey) (EventAccess, error) {
	return s.resolveEventAccess(ctx, source, principal, key, "")
}

// ResolveLiveProjectAccess allows unrelated writes between the live authority
// sample and a cache miss. The caller must prove the project version, epoch and
// credential again at delivery. This does not certify a replay snapshot.
func (s *SQLiteStore) ResolveLiveProjectAccess(ctx context.Context, source *EventPolicySource, version EventSourceVersion, epoch, principal string, key *domain.APIKey) (EventAccess, error) {
	if !s.RealtimeEpochsReady() || epoch == "" ||
		source == nil || source.version != version || version.Metadata < 0 || version.WorkspaceID == "" {
		return EventAccess{}, ErrEventAccessStale
	}
	if !s.BoundedMetadataEnabled() || !s.metadataResidency.requireCoverage {
		return s.ResolveEventAccessFromSource(ctx, source, principal, key)
	}
	return s.resolveEventAccess(ctx, source, principal, key, epoch)
}

func (s *SQLiteStore) resolveEventAccess(ctx context.Context, source *EventPolicySource, principal string, key *domain.APIKey, liveEpoch string) (EventAccess, error) {
	if source == nil || source.store != s || principal == "" {
		return EventAccess{}, ErrAuthForbidden
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return EventAccess{}, err
	}
	return s.resolveEventAccessAt(ctx, source, principal, key, liveEpoch)
}

func (s *SQLiteStore) resolveEventAccessAt(ctx context.Context, source *EventPolicySource, principal string, key *domain.APIKey, liveEpoch string) (EventAccess, error) {
	workspace := source.workspace
	var expiresAt *time.Time
	if key != nil {
		var raw []byte
		if err := s.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?`, workspace, key.ID).Scan(&raw); err != nil {
			return EventAccess{}, err
		}
		var live domain.APIKey
		if err := json.Unmarshal(raw, &live); err != nil {
			return EventAccess{}, err
		}
		if live.RevokedAt != nil || live.ExpiresAt != nil && !live.ExpiresAt.After(time.Now()) || live.SubjectID() != principal || !reflect.DeepEqual(resourceAccessCredential(key), resourceAccessCredential(&live)) {
			return EventAccess{}, ErrAuthForbidden
		}
		if live.ExpiresAt != nil {
			deadline := *live.ExpiresAt
			expiresAt = &deadline
		}
	}
	var live *EventPolicySource
	if liveEpoch == "" {
		ctx = context.WithValue(ctx, eventPolicySourceKey{}, source)
	} else {
		// Never let the borrowed source verify its own label. Only a
		// matching independent SQL proof can supply the team directory.
		ctx = context.WithValue(ctx, eventPolicySourceKey{}, struct{}{})
		live = source
	}
	access, err := s.resolveAccess(ctx, workspace, principal, key, false, live)
	if err != nil {
		return EventAccess{}, err
	}
	// The viewer state comes from the policy ResolveAccess just read, so a
	// suspended or deleted viewer is denied even when that policy is newer
	// than the source.
	if !access.policy.metadata.Viewer.Active || access.policy.metadata.Viewer.Deleted {
		return EventAccess{}, ErrAuthForbidden
	}
	stamp := access.policy.stamp
	if stamp.workspaceID != source.version.WorkspaceID {
		return EventAccess{}, ErrEventAccessStale
	}
	if liveEpoch != "" {
		current, shared := &access.policy.metadata, &source.metadata
		if access.AuthzEpoch != liveEpoch || stamp.revision < source.version.Metadata ||
			current.Workspace != shared.Workspace || !reflect.DeepEqual(current.Teams, shared.Teams) ||
			!sameProjectEventSettings(current.TeamSettings, shared.TeamSettings, source.installed) {
			return EventAccess{}, ErrEventAccessStale
		}
		// Retain one charged directory and the newly resolved principal and scope.
		current.Workspace, current.Teams, current.TeamSettings = shared.Workspace, shared.Teams, shared.TeamSettings
	} else if stamp.revision != source.version.Metadata {
		// ResolveAccess read a newer policy than the source: a revision race,
		// not a denial. Live principal and credential checks above and in
		// ResolveAccess still deny genuinely revoked access first.
		return EventAccess{}, ErrEventAccessStale
	}
	return EventAccess{AccessContext: access, version: source.version, source: source, expiresAt: expiresAt}, nil
}

// A certified installed image may supply these four defaults for sparse
// SQL settings. No project visibility check distinguishes an empty membership
// restriction from "open". Preserve the grants derived from the live SQL read.
func sameProjectEventSettings(current, shared map[string]domain.TeamSettings, installed bool) bool {
	if !installed {
		return reflect.DeepEqual(current, shared)
	}
	if (current == nil) != (shared == nil) || len(current) != len(shared) {
		return false
	}
	for id, row := range current {
		other, ok := shared[id]
		if !ok {
			return false
		}
		if row.MembershipRestriction == "" && other.MembershipRestriction == "open" {
			row.MembershipRestriction = "open"
		}
		if row.SettingsPermission == "" && other.SettingsPermission == "allMembers" {
			row.SettingsPermission = "allMembers"
		}
		if row.LabelPermission == "" && other.LabelPermission == "allMembers" {
			row.LabelPermission = "allMembers"
		}
		if row.MemberPermission == "" && other.MemberPermission == "allMembers" {
			row.MemberPermission = "allMembers"
		}
		if !reflect.DeepEqual(row, other) {
			return false
		}
	}
	return true
}

func (s *SQLiteStore) ValidateEventAccess(ctx context.Context, access EventAccess) error {
	if err := access.checkBinding(s); err != nil {
		return err
	}
	p := access.policy
	version, err := s.RealtimeSourceVersion(ctx, p.workspace)
	if err != nil {
		return err
	}
	if version != access.version {
		return ErrEventAccessStale
	}
	if err := access.CheckCredential(); err != nil {
		return err
	}
	epoch, err := s.AuthzEpoch(ctx, access.WorkspaceID)
	if errors.Is(err, ErrRecordJournalUnavailable) {
		current, resolveErr := s.ResolveEventAccessFromSource(ctx, access.source, p.principal, p.key)
		if resolveErr != nil {
			return resolveErr
		}
		epoch, err = current.AuthzEpoch, nil
	}
	if err != nil {
		return err
	}
	if epoch != access.AuthzEpoch {
		return ErrAuthForbidden
	}
	return nil
}

// RealtimePolicy returns an owned small view; mutable policy maps never escape.
func (a EventAccess) RealtimePolicy() (domain.Bootstrap, IssueRecordQuery, error) {
	query, err := a.RealtimeQuery()
	if err != nil {
		return domain.Bootstrap{}, query, err
	}
	return cloneBootstrap(a.policy.metadata), query, nil
}

func (a EventAccess) RealtimeQuery() (IssueRecordQuery, error) {
	if a.policy == nil {
		return IssueRecordQuery{}, ErrAuthForbidden
	}
	if err := a.checkBinding(a.policy.store); err != nil {
		return IssueRecordQuery{}, err
	}
	data := a.policy.metadata
	visible := visibleIssueTeams(data, data.Viewer.ID, data.ViewerRole)
	active := 0
	for _, team := range data.Teams {
		if team.ArchivedAt == nil {
			active++
		}
	}
	admin := isWorkspaceAdminRole(data.ViewerRole)
	query := IssueRecordQuery{Workspace: a.policy.workspace, Access: &IssueRecordAccess{UserID: data.Viewer.ID, WorkspaceID: data.Workspace.ID, Admin: admin && len(visible) == active, WorkspaceAdmin: admin, VisibleTeamIDs: visible, ArchivedTeamIDs: ArchivedTeamIDs(data)}}
	if a.policy.selected() {
		query.AllowedTeamIDs = append([]string{}, a.policy.key.TeamIDs...)
		query.AllowedTeamsAppKey = a.policy.key.Actor == "app"
	}
	return query, nil
}

type realtimeIssueScope struct {
	team, parent string
	grants       []domain.IssuePermission
}

func realtimeIssueScopeRowBytes(id, team, parent string) int {
	return len(id) + len(team) + len(parent) + 256
}

// RealtimeIssueSource contains only the touched records, their referenced
// scopes and ancestor grants. Projection below does no SQL and owns its slices.
type RealtimeIssueSource struct {
	workspace string
	version   EventSourceVersion
	issues    map[string]domain.Issue
	scopes    map[string]realtimeIssueScope
	projects  map[string][]string
	labels    map[string]string
	bytes     int
}

func (source *RealtimeIssueSource) Bytes() int { return source.bytes }

func (source *RealtimeIssueSource) AuthorizationFingerprint() string {
	type scope struct {
		Team, Parent string
		Grants       []domain.IssuePermission
	}
	values := map[string]scope{}
	for id, item := range source.scopes {
		values[id] = scope{item.team, item.parent, item.grants}
	}
	type actors struct {
		Creator            domain.User
		Assignee, Delegate *domain.User
	}
	users := map[string]actors{}
	for id, item := range source.issues {
		users[id] = actors{item.Creator, item.Assignee, item.Delegate}
	}
	raw, _ := json.Marshal(struct {
		Scopes   map[string]scope
		Projects map[string][]string
		Labels   map[string]string
		Actors   map[string]actors
	}{values, source.projects, source.labels, users})
	sum := sha256.Sum256(raw)
	return string(sum[:])
}

func (s *SQLiteStore) ReadRealtimeIssueSource(ctx context.Context, workspace string, ids []string, version EventSourceVersion) (*RealtimeIssueSource, error) {
	return s.readRealtimeIssueSource(ctx, workspace, ids, version, true)
}

func (s *SQLiteStore) ReadRealtimeIssueAccess(ctx context.Context, workspace string, ids []string, version EventSourceVersion) (*RealtimeIssueSource, error) {
	return s.readRealtimeIssueSource(ctx, workspace, ids, version, false)
}

func (s *SQLiteStore) readRealtimeIssueSource(ctx context.Context, workspace string, ids []string, version EventSourceVersion, hydrate bool) (*RealtimeIssueSource, error) {
	source, err := s.readRealtimeIssueSourceSnapshot(ctx, workspace, ids, version, hydrate)
	if err != nil {
		return nil, err
	}
	// A sync page builds the source in the transaction that supplied its
	// version. Delivery rechecks the live credential and epoch after End.
	if pinned, ok := ctx.Value(syncChangesPolicyKey{}).(*EventPolicySource); ok {
		binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
		held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
		if !binding.matches(s, held) || held.workspace != workspace || pinned.store != s || pinned.version != version {
			return nil, ErrPeerSnapshotRequired
		}
		return source, nil
	}
	// Detect changes during the source build, including a grant being removed.
	current, err := s.RealtimeSourceVersion(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if current != version {
		return nil, ErrAuthForbidden
	}
	return source, nil
}

func (s *SQLiteStore) readRealtimeIssueSourceSnapshot(ctx context.Context, workspace string, ids []string, version EventSourceVersion, hydrate bool) (*RealtimeIssueSource, error) {
	if hydrate && len(ids) > 50 || len(ids) > eventSourceMaxReferences {
		return nil, ErrEventSourceBudget
	}
	source := &RealtimeIssueSource{workspace: workspace, version: version, issues: map[string]domain.Issue{}, scopes: map[string]realtimeIssueScope{}, projects: map[string][]string{}, labels: map[string]string{}}
	refs, projectIDs, labelIDs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, id := range ids {
		refs[id] = true
		if !hydrate {
			continue
		}
		if _, seen := source.issues[id]; seen {
			continue
		}
		var raw []byte
		var size int
		var storedID, team, parent string
		var hasGrants bool
		var err error
		const body = `SELECT LENGTH(data),CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END`
		const point = ` FROM issue_records WHERE workspace_key=? AND id=?`
		if len(ids) == 1 {
			// Check the same indexed keys as the scope join in the body read.
			// Joining the grants here would repeat the body once per grant.
			const scope = `,id,team_id,parent_id,EXISTS (SELECT 1 FROM issue_permission_records p
				WHERE p.workspace_key=issue_records.workspace_key AND p.issue_id=issue_records.id)`
			err = s.db.QueryRowContext(ctx, body+scope+point, (1<<20)-source.bytes, workspace, id).
				Scan(&size, &raw, &storedID, &team, &parent, &hasGrants)
		} else {
			err = s.db.QueryRowContext(ctx, body+point, (1<<20)-source.bytes, workspace, id).Scan(&size, &raw)
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return nil, err
		}
		if raw == nil {
			return nil, ErrEventSourceBudget
		}
		issue, err := unmarshalIssueRecord(raw)
		if err != nil {
			return nil, err
		}
		// Dedicated progress events can change this state without advancing an
		// issue version. Keep the established live decoration for those issues.
		if issue.AgentSessionID != "" {
			return nil, ErrEventSourceBudget
		}
		source.bytes += size*2 + 512
		if source.bytes > 2<<20 {
			return nil, ErrEventSourceBudget
		}
		issue, err = s.resolveRealtimeIssueReferences(ctx, workspace, issue)
		if err != nil {
			return nil, err
		}
		source.issues[id] = issue
		if issue.ParentID != nil {
			refs[*issue.ParentID] = true
		}
		for _, ref := range append(append(slices.Clone(issue.SubIssueIDs), issue.SuggestedDuplicateIDs...), issue.SuggestedRelatedIDs...) {
			refs[ref] = true
		}
		for _, relation := range issue.Relations {
			refs[relation.RelatedIssueID] = true
		}
		// The join would return exactly one row with NULL grant columns.
		// A case-insensitive SQL match need not be the requested map key.
		if len(ids) == 1 && storedID == id && !hasGrants && parent == "" && issue.ParentID == nil && len(refs) == 1 {
			source.bytes += realtimeIssueScopeRowBytes(storedID, team, parent)
			if source.bytes > 2<<20 {
				return nil, ErrEventSourceBudget
			}
			source.scopes[storedID] = realtimeIssueScope{team: team}
			delete(refs, id)
		}
		if issue.Project != nil {
			projectIDs[issue.Project.ID] = true
		}
		for _, ref := range issue.SuggestedProjectIDs {
			projectIDs[ref] = true
		}
		for _, label := range issue.Labels {
			labelIDs[label.ID] = true
		}
		for _, ref := range issue.SuggestedLabelIDs {
			labelIDs[ref] = true
		}
	}
	agentIDs := []string{}
	for _, issue := range source.issues {
		if issue.AgentSessionID != "" {
			agentIDs = append(agentIDs, issue.AgentSessionID)
		}
	}
	if len(agentIDs) > 0 {
		states, err := s.AgentSessionStates(ctx, workspace, agentIDs)
		if err != nil {
			return nil, err
		}
		for id, issue := range source.issues {
			if issue.AgentSessionID != "" {
				issue.AgentSessionState = states[issue.AgentSessionID]
				source.issues[id] = issue
			}
		}
	}
	seen := map[string]bool{}
	for len(refs) > 0 {
		keys := []string{}
		for id := range refs {
			if !seen[id] {
				keys = append(keys, id)
				seen[id] = true
			}
		}
		if len(keys) == 0 {
			break
		}
		if len(seen) > eventSourceMaxReferences {
			return nil, ErrEventSourceBudget
		}
		refs = map[string]bool{}
		for start := 0; start < len(keys); start += 200 {
			where, args := bindList("i.id", keys[start:min(start+200, len(keys))])
			rows, err := s.db.QueryContext(ctx, `SELECT i.id,i.team_id,i.parent_id,p.subject_type,p.subject_id,p.role FROM issue_records i LEFT JOIN issue_permission_records p ON p.workspace_key=i.workspace_key AND p.issue_id=i.id WHERE i.workspace_key=? AND `+where+` LIMIT 4097`, append([]any{workspace}, args...)...)
			if err != nil {
				return nil, err
			}
			count := 0
			for rows.Next() {
				var id, team, parent string
				var kind, subject, role sql.NullString
				if err := rows.Scan(&id, &team, &parent, &kind, &subject, &role); err != nil {
					rows.Close()
					return nil, err
				}
				count++
				if count > eventSourceMaxReferences {
					rows.Close()
					return nil, ErrEventSourceBudget
				}
				scope := source.scopes[id]
				scope.team, scope.parent = team, parent
				if kind.Valid {
					scope.grants = append(scope.grants, domain.IssuePermission{SubjectType: kind.String, SubjectID: subject.String, Role: role.String})
				}
				source.scopes[id] = scope
				source.bytes += realtimeIssueScopeRowBytes(id, team, parent) + len(kind.String) + len(subject.String) + len(role.String)
				if source.bytes > 2<<20 {
					rows.Close()
					return nil, ErrEventSourceBudget
				}
				if parent != "" && !seen[parent] {
					refs[parent] = true
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	for _, field := range []string{"projects", "labels"} {
		ids, property := projectIDs, "teamIds"
		if field == "labels" {
			ids, property = labelIDs, "scope"
		}
		keys := []string{}
		for id := range ids {
			keys = append(keys, id)
		}
		if len(keys) > eventSourceMaxReferences {
			return nil, ErrEventSourceBudget
		}
		for start := 0; start < len(keys); start += 200 {
			where, args := bindList("record_key", keys[start:min(start+200, len(keys))])
			rows, err := s.db.QueryContext(ctx, `SELECT record_key,`+s.jsonText("data", property)+` FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+where, append([]any{workspace, field}, args...)...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id string
				var value sql.NullString
				if err := rows.Scan(&id, &value); err != nil {
					rows.Close()
					return nil, err
				}
				source.bytes += len(id) + len(value.String)*2 + 128
				if source.bytes > 2<<20 {
					rows.Close()
					return nil, ErrEventSourceBudget
				}
				if field == "projects" {
					var teams []string
					if value.Valid {
						if err := json.Unmarshal([]byte(value.String), &teams); err != nil {
							rows.Close()
							return nil, err
						}
					}
					source.projects[id] = teams
				} else {
					source.labels[id] = value.String
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	return source, nil
}

func (source *RealtimeIssueSource) Visible(query IssueRecordQuery, id string) bool {
	scope, found := source.scopes[id]
	if !found {
		return false
	}
	access := query.Access
	if query.Workspace != source.workspace || query.AllowedTeamIDs != nil && !slices.Contains(query.AllowedTeamIDs, scope.team) {
		return false
	}
	if access == nil {
		return true
	}
	if slices.Contains(access.ArchivedTeamIDs, scope.team) {
		return false
	}
	if access.Admin || slices.Contains(access.VisibleTeamIDs, scope.team) {
		return true
	}
	seen := map[string]bool{}
	for current := id; current != "" && !seen[current]; {
		seen[current] = true
		ancestor, ok := source.scopes[current]
		if !ok {
			break
		}
		for _, grant := range ancestor.grants {
			if grant.SubjectType == "user" && grant.SubjectID == access.UserID || grant.SubjectType == "workspace" && (grant.SubjectID == "" || grant.SubjectID == access.WorkspaceID || grant.SubjectID == query.Workspace) || grant.SubjectType == "team" && slices.Contains(access.VisibleTeamIDs, grant.SubjectID) {
				return true
			}
		}
		current = ancestor.parent
	}
	return false
}

func (source *RealtimeIssueSource) Project(query IssueRecordQuery, ids []string) ([]json.RawMessage, error) {
	issues := source.project(query, ids)
	encoded := make([]json.RawMessage, 0, len(issues))
	for _, issue := range issues {
		raw, err := json.Marshal(issue)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, raw)
	}
	return encoded, nil
}

func (source *RealtimeIssueSource) project(query IssueRecordQuery, ids []string) []domain.Issue {
	issues := []domain.Issue{}
	allowed := func(team string) bool {
		return (query.Access == nil || query.Access.Admin || slices.Contains(query.Access.VisibleTeamIDs, team)) && (query.AllowedTeamIDs == nil || slices.Contains(query.AllowedTeamIDs, team))
	}
	projectAllowed := func(id string) bool {
		teams, found := source.projects[id]
		return found && (len(teams) == 0 && query.AllowedTeamIDs == nil || slices.ContainsFunc(teams, allowed))
	}
	labelAllowed := func(id string) bool {
		scope, found := source.labels[id]
		normalized := strings.ToLower(strings.TrimSpace(scope))
		return found && (normalized == "" || normalized == "workspace" || allowed(scope))
	}
	for _, id := range ids {
		issue, found := source.issues[id]
		if !found || !source.Visible(query, id) {
			continue
		}
		if (query.Access == nil || query.Access.Admin) && query.AllowedTeamIDs == nil {
			issues = append(issues, issue)
			continue
		}
		if issue.ParentID != nil && !source.Visible(query, *issue.ParentID) {
			issue.ParentID = nil
		}
		issue.SubIssueIDs = slices.DeleteFunc(slices.Clone(issue.SubIssueIDs), func(id string) bool { return !source.Visible(query, id) })
		issue.Relations = slices.DeleteFunc(slices.Clone(issue.Relations), func(relation domain.IssueRelation) bool { return !source.Visible(query, relation.RelatedIssueID) })
		issue.Labels = slices.DeleteFunc(slices.Clone(issue.Labels), func(label domain.IssueLabel) bool { return !labelAllowed(label.ID) })
		issue.SuggestedLabelIDs = slices.DeleteFunc(slices.Clone(issue.SuggestedLabelIDs), func(id string) bool { return !labelAllowed(id) })
		issue.SuggestedProjectIDs = slices.DeleteFunc(slices.Clone(issue.SuggestedProjectIDs), func(id string) bool { return !projectAllowed(id) })
		issue.SuggestedTeamIDs = slices.DeleteFunc(slices.Clone(issue.SuggestedTeamIDs), func(id string) bool { return !allowed(id) })
		issue.SuggestedDuplicateIDs = slices.DeleteFunc(slices.Clone(issue.SuggestedDuplicateIDs), func(id string) bool { return !source.Visible(query, id) })
		issue.SuggestedRelatedIDs = slices.DeleteFunc(slices.Clone(issue.SuggestedRelatedIDs), func(id string) bool { return !source.Visible(query, id) })
		if issue.Project != nil && !projectAllowed(issue.Project.ID) {
			issue.Project, issue.ProjectMilestoneID = nil, nil
		}
		issues = append(issues, issue)
	}
	return issues
}

func (source *RealtimeIssueSource) ProjectionKey(query IssueRecordQuery) string {
	decisions := []string{}
	for id := range source.scopes {
		if source.Visible(query, id) {
			decisions = append(decisions, "i:"+id)
		}
	}
	for id, teams := range source.projects {
		allowed := len(teams) == 0 && query.AllowedTeamIDs == nil
		for _, team := range teams {
			allowed = allowed || (query.Access == nil || query.Access.Admin || slices.Contains(query.Access.VisibleTeamIDs, team)) && (query.AllowedTeamIDs == nil || slices.Contains(query.AllowedTeamIDs, team))
		}
		if allowed {
			decisions = append(decisions, "p:"+id)
		}
	}
	for id, scope := range source.labels {
		normalized := strings.ToLower(strings.TrimSpace(scope))
		if normalized == "" || normalized == "workspace" || (query.Access == nil || query.Access.Admin || slices.Contains(query.Access.VisibleTeamIDs, scope)) && (query.AllowedTeamIDs == nil || slices.Contains(query.AllowedTeamIDs, scope)) {
			decisions = append(decisions, "l:"+id)
		}
	}
	if (query.Access == nil || query.Access.Admin) && query.AllowedTeamIDs == nil {
		decisions = append(decisions, "full")
	}
	for _, issue := range source.issues {
		for _, id := range issue.SuggestedTeamIDs {
			if (query.Access == nil || query.Access.Admin || slices.Contains(query.Access.VisibleTeamIDs, id)) && (query.AllowedTeamIDs == nil || slices.Contains(query.AllowedTeamIDs, id)) {
				decisions = append(decisions, "t:"+id)
			}
		}
	}
	slices.Sort(decisions)
	raw, _ := json.Marshal(decisions)
	sum := sha256.Sum256(raw)
	return string(sum[:])
}

// LiveAuthzEpoch reads only the workspace identity and current authorization
// epoch from SQL. Unrelated non-policy writes never advance this value.
func (s *SQLiteStore) LiveAuthzEpoch(ctx context.Context, workspace string) (string, string, error) {
	if !s.RealtimeEpochsReady() {
		return "", "", ErrRecordJournalUnavailable
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return "", "", err
	}
	var workspaceID, generation string
	var epoch int64
	var enabled int
	err = s.db.QueryRowContext(s.db.withCriticalReads(ctx), `SELECT w.workspace_id,
		COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=`+recordJournalIdentity(s.db, "w.workspace_id")+`),0),m.generation,m.enabled
		FROM workspace_states w CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND m.id=1`, workspace).
		Scan(&workspaceID, &epoch, &generation, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrAuthForbidden
	}
	if err != nil {
		return "", "", err
	}
	if enabled == 0 || generation == "" {
		return "", "", ErrRecordJournalUnavailable
	}
	return workspaceID, generation + ":" + strconv.FormatInt(epoch, 10), nil
}

func (s *SQLiteStore) readLiveEpochInTx(ctx context.Context, tx *sqlTx, workspace string) (string, string, error) {
	var workspaceID, generation string
	var epoch int64
	var enabled int
	err := tx.QueryRowContext(ctx, `SELECT w.workspace_id,
		COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=`+recordJournalIdentity(tx, "w.workspace_id")+`),0),m.generation,m.enabled
		FROM workspace_states w CROSS JOIN record_journal_mode m WHERE w.workspace_key=? AND m.id=1`, workspace).
		Scan(&workspaceID, &epoch, &generation, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrAuthForbidden
	}
	if err != nil {
		return "", "", err
	}
	if enabled == 0 || generation == "" {
		return "", "", ErrRecordJournalUnavailable
	}
	return workspaceID, generation + ":" + strconv.FormatInt(epoch, 10), nil
}

func (s *SQLiteStore) liveSnapshotTxContext(ctx context.Context, workspace string, tx *sqlTx) context.Context {
	return context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
}

func (s *SQLiteStore) readLiveAuthWorkspaceSettingsInTx(ctx context.Context, tx *sqlTx, workspace string) (domain.WorkspaceSettings, error) {
	var settings domain.WorkspaceSettings
	keys := []string{"sessionDurationDays", "emailAuthEnabled", "googleAuthEnabled", "disableAdminBypass", "requireTwoFactor"}
	clause, args := bindList("record_key", keys)
	rows, err := tx.QueryContext(ctx,
		`SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='workspaceSettings' AND `+clause,
		append([]any{workspace}, args...)...)
	if err != nil {
		return settings, err
	}
	seen := map[string]bool{}
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			rows.Close()
			return settings, err
		}
		seen[key] = true
		switch key {
		case "sessionDurationDays":
			if err := json.Unmarshal(raw, &settings.SessionDurationDays); err != nil {
				rows.Close()
				return settings, err
			}
		case "emailAuthEnabled":
			if err := json.Unmarshal(raw, &settings.EmailAuthEnabled); err != nil {
				rows.Close()
				return settings, err
			}
		case "googleAuthEnabled":
			if err := json.Unmarshal(raw, &settings.GoogleAuthEnabled); err != nil {
				rows.Close()
				return settings, err
			}
		case "disableAdminBypass":
			if err := json.Unmarshal(raw, &settings.DisableAdminBypass); err != nil {
				rows.Close()
				return settings, err
			}
		case "requireTwoFactor":
			if err := json.Unmarshal(raw, &settings.RequireTwoFactor); err != nil {
				rows.Close()
				return settings, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return settings, err
	}
	rows.Close()
	if len(seen) == len(keys) {
		return settings, nil
	}
	// Legacy unsplit roots may still keep workspaceSettings inline in workspace_states.data.
	var inlineDays, inlineEmail, inlineGoogle, inlineBypass, inlineMFA sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT `+
		journalPolicyExtract(tx.dialect, "data", "workspaceSettings.sessionDurationDays")+`,`+
		journalPolicyExtract(tx.dialect, "data", "workspaceSettings.emailAuthEnabled")+`,`+
		journalPolicyExtract(tx.dialect, "data", "workspaceSettings.googleAuthEnabled")+`,`+
		journalPolicyExtract(tx.dialect, "data", "workspaceSettings.disableAdminBypass")+`,`+
		journalPolicyExtract(tx.dialect, "data", "workspaceSettings.requireTwoFactor")+
		` FROM workspace_states WHERE workspace_key=?`, workspace).
		Scan(&inlineDays, &inlineEmail, &inlineGoogle, &inlineBypass, &inlineMFA)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, ErrAuthForbidden
	}
	if err != nil {
		return settings, err
	}
	parseInlineBool := func(val sql.NullString) (bool, bool, error) {
		if !val.Valid {
			return false, false, nil
		}
		s := strings.TrimSpace(val.String)
		if s == "" || s == "null" {
			return false, false, nil
		}
		switch s {
		case "true", "1":
			return true, true, nil
		case "false", "0":
			return false, true, nil
		default:
			var b bool
			if err := json.Unmarshal([]byte(s), &b); err != nil {
				return false, false, err
			}
			return b, true, nil
		}
	}
	if !seen["sessionDurationDays"] && inlineDays.Valid {
		if raw := strings.TrimSpace(inlineDays.String); raw != "" && raw != "null" {
			days, err := strconv.Atoi(raw)
			if err != nil {
				return settings, err
			}
			settings.SessionDurationDays = days
		}
	}
	if !seen["emailAuthEnabled"] {
		if b, ok, err := parseInlineBool(inlineEmail); err != nil {
			return settings, err
		} else if ok {
			settings.EmailAuthEnabled = b
		}
	}
	if !seen["googleAuthEnabled"] {
		if b, ok, err := parseInlineBool(inlineGoogle); err != nil {
			return settings, err
		} else if ok {
			settings.GoogleAuthEnabled = b
		}
	}
	if !seen["disableAdminBypass"] {
		if b, ok, err := parseInlineBool(inlineBypass); err != nil {
			return settings, err
		} else if ok {
			settings.DisableAdminBypass = b
		}
	}
	if !seen["requireTwoFactor"] {
		if b, ok, err := parseInlineBool(inlineMFA); err != nil {
			return settings, err
		} else if ok {
			settings.RequireTwoFactor = b
		}
	}
	return settings, nil
}

func (s *SQLiteStore) readLiveSessionAuthInTx(ctx context.Context, tx *sqlTx, token string) (SessionAuthentication, error) {
	result := SessionAuthentication{Provider: "legacy"}
	var date sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT provider,issuer,mfa_verified_at FROM auth_session_security WHERE token_hash=?`, tokenHash(token)).
		Scan(&result.Provider, &result.Issuer, &date)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if date.Valid {
		if parsed, err := time.Parse(time.RFC3339Nano, date.String); err == nil {
			result.MFAVerifiedAt = &parsed
		}
	}
	return result, nil
}

func (s *SQLiteStore) findForeignOAuthRegistrationWorkspacesInTx(ctx context.Context, tx *sqlTx, workspace, clientID string) ([]string, error) {
	if clientID == "" || strings.ContainsRune(clientID, '\x00') {
		return nil, nil
	}
	stringColumn := func(field string) string {
		if s.dialect == "mysql" {
			column := "JSON_EXTRACT(CONVERT(data USING utf8mb4), '$." + field + "')"
			return "CASE WHEN JSON_TYPE(" + column + ")='STRING' THEN JSON_UNQUOTE(" + column + ") ELSE '' END"
		}
		return "COALESCE(" + s.jsonText("data", field) + ",'')"
	}
	table, predicate, args := s.oauthClientLookup("("+stringColumn("clientId")+")", clientID)
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT workspace_key FROM `+table+` WHERE field='oauthApplications' AND workspace_key<>? AND `+predicate+` ORDER BY workspace_key ASC`,
		append([]any{workspace}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var homes []string
	for rows.Next() {
		var home string
		if err := rows.Scan(&home); err != nil {
			return nil, err
		}
		if home != "" && home != workspace {
			homes = append(homes, home)
		}
	}
	return homes, rows.Err()
}

func earliestEventDeadline(current *time.Time, candidate time.Time) *time.Time {
	if candidate.IsZero() {
		return current
	}
	if current == nil || candidate.Before(*current) {
		value := candidate
		return &value
	}
	return current
}

// ReadLiveEventPolicy reads the workspace team/settings policy and its
// authorization epoch from one repeatable-read SQL snapshot, independent of
// the installed workspace image.
func (s *SQLiteStore) ReadLiveEventPolicy(ctx context.Context, workspace string) (*EventPolicySource, string, error) {
	if !s.BoundedMetadataEnabled() || !s.RealtimeEpochsReady() {
		return nil, "", ErrRecordJournalUnavailable
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return nil, "", err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	workspaceID, epoch, err := s.readLiveEpochInTx(ctx, tx, workspace)
	if err != nil {
		return nil, "", err
	}
	txCtx := s.liveSnapshotTxContext(ctx, workspace, tx)
	data, err := s.readLegacyEventPolicyRecords(txCtx, workspace, workspaceID)
	if err != nil {
		return nil, "", err
	}
	authSettings, err := s.readLiveAuthWorkspaceSettingsInTx(txCtx, tx, workspace)
	if err != nil {
		return nil, "", err
	}
	source, err := newEventPolicySource(s, workspace, EventSourceVersion{WorkspaceID: workspaceID}, data)
	if err != nil {
		return nil, "", err
	}
	source.authSettings = authSettings
	source.live = &liveTeamSlot{owner: source}
	return source, epoch, nil
}

// ResolveLiveEventAccess resolves the viewer's role, team memberships and live
// credential against an epoch-bound policy source in one repeatable-read SQL
// snapshot. Revoked credentials or memberships always fail with ErrAuthForbidden
// before checking whether the policy epoch moved.
func (s *SQLiteStore) ResolveLiveEventAccess(ctx context.Context, source *EventPolicySource, epoch, principal string, key *domain.APIKey, sessionToken string, opts LiveEventAccessPolicy) (EventAccess, error) {
	if source == nil || source.store != s || principal == "" || epoch == "" {
		return EventAccess{}, ErrAuthForbidden
	}
	if !s.RealtimeEpochsReady() {
		return EventAccess{}, ErrRecordJournalUnavailable
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return EventAccess{}, err
	}
	if s.metadataResidency != nil {
		admitted, release, err := s.admitMetadataWork(ctx, 2<<20)
		if err != nil {
			return EventAccess{}, err
		}
		defer release()
		ctx = admitted
	}
	workspace := source.workspace
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return EventAccess{}, err
	}
	defer tx.Rollback()
	var ownedClosers []func()
	defer func() {
		for i := len(ownedClosers) - 1; i >= 0; i-- {
			ownedClosers[i]()
		}
	}()
	txCtx := WithMetadataOutputOwner(s.liveSnapshotTxContext(ctx, workspace, tx), func(fn func()) bool {
		ownedClosers = append(ownedClosers, fn)
		return true
	})
	liveWorkspaceID, liveEpoch, err := s.readLiveEpochInTx(ctx, tx, workspace)
	if err != nil {
		return EventAccess{}, err
	}
	var expiresAt *time.Time
	var foreignEpochs []EventForeignEpoch
	var sessionCreated, sessionExpiry string
	var sessionAuth SessionAuthentication
	if key != nil {
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?`, workspace, key.ID).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return EventAccess{}, ErrAuthForbidden
			}
			return EventAccess{}, err
		}
		var live domain.APIKey
		if err := json.Unmarshal(raw, &live); err != nil {
			return EventAccess{}, err
		}
		hash := key.SecretHash
		if hash == "" {
			hash = live.SecretHash
		}
		var foreignKeys []string
		addForeign := func(home string) {
			if home != "" && home != workspace && !slices.Contains(foreignKeys, home) {
				foreignKeys = append(foreignKeys, home)
			}
		}
		auth, err := s.checkLiveKeyRecord(txCtx, APIKeyAuthentication{Key: live}, workspace, hash, opts.ApplicationApproved, func(home, _ string) error {
			addForeign(home)
			return nil
		})
		if err != nil {
			return EventAccess{}, err
		}
		if auth.Key.ID != key.ID || auth.User.ID != principal || auth.Key.SubjectID() != principal ||
			!reflect.DeepEqual(resourceAccessCredential(key), resourceAccessCredential(&auth.Key)) {
			return EventAccess{}, ErrAuthForbidden
		}
		if auth.Key.ExpiresAt != nil {
			expiresAt = earliestEventDeadline(expiresAt, *auth.Key.ExpiresAt)
		}
		if auth.User.App && auth.Key.OAuthClientID != "" {
			homes, err := s.findForeignOAuthRegistrationWorkspacesInTx(txCtx, tx, workspace, auth.Key.OAuthClientID)
			if err != nil {
				return EventAccess{}, err
			}
			for _, home := range homes {
				addForeign(home)
			}
		}
		for _, fk := range foreignKeys {
			fkID, fkEpoch, err := s.readLiveEpochInTx(ctx, tx, fk)
			if err != nil {
				return EventAccess{}, err
			}
			foreignEpochs = append(foreignEpochs, EventForeignEpoch{
				WorkspaceKey: fk,
				WorkspaceID:  fkID,
				AuthzEpoch:   fkEpoch,
			})
		}
	} else if sessionToken != "" {
		var owner string
		if err := tx.QueryRowContext(ctx, `SELECT user_id,created_at,expires_at FROM auth_sessions WHERE token_hash=?`, tokenHash(sessionToken)).Scan(&owner, &sessionCreated, &sessionExpiry); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return EventAccess{}, ErrAuthForbidden
			}
			return EventAccess{}, err
		}
		until, err := time.Parse(time.RFC3339Nano, sessionExpiry)
		if err != nil || owner != principal || !time.Now().Before(until) {
			return EventAccess{}, ErrAuthForbidden
		}
		expiresAt = earliestEventDeadline(expiresAt, until)
		sessionAuth, err = s.readLiveSessionAuthInTx(txCtx, tx, sessionToken)
		if err != nil {
			return EventAccess{}, err
		}
	}
	user, role, members, err := s.resourceAccessPrincipal(txCtx, liveWorkspaceID, principal)
	if err != nil {
		return EventAccess{}, err
	}
	user.AppTeamIDs = slices.Clone(user.AppTeamIDs)
	user.AppScopes = slices.Clone(user.AppScopes)
	if !user.Active || user.Deleted {
		return EventAccess{}, ErrAuthForbidden
	}
	if liveWorkspaceID != source.version.WorkspaceID || liveEpoch != epoch {
		return EventAccess{}, ErrEventAccessStale
	}
	if key == nil && sessionToken != "" {
		days := source.authSettings.SessionDurationDays
		if days < 1 {
			days = 30
		}
		duration := time.Duration(days) * 24 * time.Hour
		deadline, err := sessionDeadline(sessionCreated, sessionExpiry, duration)
		if err != nil {
			return EventAccess{}, ErrAuthForbidden
		}
		expiresAt = earliestEventDeadline(expiresAt, deadline)
		if source.authSettings.RequireTwoFactor && sessionAuth.MFAVerifiedAt != nil {
			expiresAt = earliestEventDeadline(expiresAt, sessionAuth.MFAVerifiedAt.Add(duration))
		}
		if expiresAt == nil || !time.Now().Before(*expiresAt) {
			return EventAccess{}, ErrAuthForbidden
		}
		if opts.CheckSession != nil {
			if err := opts.CheckSession(txCtx, source.authSettings, role, sessionAuth); err != nil {
				return EventAccess{}, err
			}
		}
	}
	data := domain.Bootstrap{
		Workspace:    source.metadata.Workspace,
		Teams:        source.metadata.Teams,
		TeamSettings: source.metadata.TeamSettings,
		Viewer:       user,
		ViewerRole:   role,
		TeamMembers:  members,
	}
	policy := &resourceAccessPolicy{
		store:     s,
		workspace: workspace,
		principal: principal,
		stamp:     copyStamp{workspaceID: liveWorkspaceID, revision: source.version.Metadata},
		metadata:  data,
		epoch:     epoch,
	}
	policy.key = resourceAccessCredential(key)
	raw, err := json.Marshal(policy.key)
	if err != nil {
		return EventAccess{}, err
	}
	policy.scope = fmt.Sprintf("%x", sha256.Sum256(raw))
	allowed := visibleTeamSet(&data, principal, role)
	policy.teams = viewerTeamScope(data, allowed, principal, role)
	policy.settingsTeams = resourceSettingsTeams(data)
	return EventAccess{
		AccessContext: AccessContext{liveWorkspaceID, principal, policy.scope, epoch, policy},
		version:       source.version,
		source:        source,
		expiresAt:     expiresAt,
		foreignEpochs: foreignEpochs,
	}, nil
}

// ReadLiveRealtimeIssueSource reads the issue record(s), references, ancestor
// scopes and grants inside one repeatable-read SQL snapshot, independent of
// the installed image and unrelated workspace writes.
func (s *SQLiteStore) ReadLiveRealtimeIssueSource(ctx context.Context, workspace, workspaceID string, ids []string, hydrate bool) (*RealtimeIssueSource, error) {
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	txCtx := s.liveSnapshotTxContext(ctx, workspace, tx)
	return s.readRealtimeIssueSourceSnapshot(txCtx, workspace, ids, EventSourceVersion{WorkspaceID: workspaceID}, hydrate)
}

const liveInitiativeCollectionLimit = 256

func (s *SQLiteStore) resolveLiveDocumentSlugInTx(ctx context.Context, tx *sqlTx, workspace, ref string) (string, bool, error) {
	if ref == "" {
		return "", false, nil
	}
	var phase int
	var omissions int64
	err := tx.QueryRowContext(ctx, `SELECT phase,omissions FROM metadata_catalog_collections WHERE workspace_key=? AND field='documents'`, workspace).Scan(&phase, &omissions)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if phase != 2 || omissions != 0 {
		return "", false, ErrRecordJournalCoverage
	}
	var id string
	err = tx.QueryRowContext(ctx, `SELECT r.record_key FROM metadata_catalog_relations r
		JOIN metadata_catalog c ON c.workspace_key=r.workspace_key AND c.field=r.field AND c.record_key=r.record_key
		WHERE r.workspace_key=? AND r.field='documents' AND r.relation='slugId' AND r.value_hash=?
		ORDER BY c.collection_order ASC, r.record_key ASC LIMIT 1`,
		workspace, metadataFingerprint([]byte(ref))).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

// ReadLiveRealtimeDocument reads a document by ID (or indexed current slug when
// allowSlug is true), its inherited team scope and optional comments from one
// repeatable-read SQL snapshot, independent of the installed workspace image.
func (s *SQLiteStore) ReadLiveRealtimeDocument(ctx context.Context, workspace, ref string, withComments, allowSlug bool, policy *EventPolicySource) (*domain.Document, []domain.Comment, int, bool, error) {
	if policy == nil || policy.store != s || policy.workspace != workspace {
		return nil, nil, 0, false, ErrAuthForbidden
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return nil, nil, 0, false, err
	}
	if ref == "" {
		return nil, nil, 0, true, nil
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, nil, 0, false, err
	}
	defer tx.Rollback()
	txCtx := s.liveSnapshotTxContext(ctx, workspace, tx)
	lengthSQL := metadataByteLength(s.dialect, "data")
	var raw []byte
	var found bool
	var matchedBySlug bool
	if validMetadataKey(RecordKey{"documents", ref}) {
		var size int64
		err = tx.QueryRowContext(ctx,
			`SELECT `+lengthSQL+`,CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND `+s.metadataRecordKeyEquals("record_key", "?"),
			MetadataRecordPageMaxBytes, workspace, ref).Scan(&size, &raw)
		if err == nil {
			if raw == nil {
				return nil, nil, 0, false, ErrEventSourceBudget
			}
			found = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, 0, false, err
		}
	}
	if !found {
		if !allowSlug {
			return nil, nil, 0, true, nil
		}
		resolvedID, ok, err := s.resolveLiveDocumentSlugInTx(ctx, tx, workspace, ref)
		if err != nil {
			return nil, nil, 0, false, err
		}
		if !ok || !validMetadataKey(RecordKey{"documents", resolvedID}) {
			return nil, nil, 0, true, nil
		}
		var size int64
		err = tx.QueryRowContext(ctx,
			`SELECT `+lengthSQL+`,CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND `+s.metadataRecordKeyEquals("record_key", "?"),
			MetadataRecordPageMaxBytes, workspace, resolvedID).Scan(&size, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, 0, true, nil
		}
		if err != nil {
			return nil, nil, 0, false, err
		}
		if raw == nil {
			return nil, nil, 0, false, ErrEventSourceBudget
		}
		matchedBySlug = true
	}
	document, err := DecodeRealtimeDocument(raw)
	if err != nil {
		return nil, nil, 0, false, err
	}
	if matchedBySlug && document.SlugID != ref {
		return nil, nil, 0, true, nil
	}
	if len(document.Permissions) == 0 && document.Creator.ID != "" {
		normalizeDocumentPermissions(&document)
	}
	teams, _, err := s.ReadRealtimeProjectTeams(txCtx, workspace, document.ProjectIDs)
	if err != nil {
		return nil, nil, 0, false, err
	}
	projects := make([]domain.Project, 0, len(document.ProjectIDs))
	for _, id := range document.ProjectIDs {
		if ids, exists := teams[id]; exists {
			projects = append(projects, domain.Project{ID: id, TeamIDs: ids})
		}
	}
	issueTeam := ""
	if document.IssueID != "" {
		issueTeam = document.IssueTeamID
		var currentTeam string
		err := tx.QueryRowContext(ctx, `SELECT team_id FROM issue_records WHERE workspace_key=? AND id=?`, workspace, document.IssueID).Scan(&currentTeam)
		if err == nil && currentTeam != "" {
			issueTeam = currentTeam
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, 0, false, err
		}
	}
	document.InheritedTeamIDs = domain.InheritedDocumentTeams(issueTeam, document.ProjectIDs, projects, policy.metadata.Teams)
	document.IssueTeamID = issueTeam
	cost := len(raw) * 3
	for _, permission := range document.Permissions {
		cost += len(permission.ID) + len(permission.SubjectID) + len(permission.SubjectType) + len(permission.Role) + 256
	}
	var comments []domain.Comment
	if withComments {
		loaded, commentCost, commentErr := s.ReadRealtimeDocumentComments(txCtx, workspace, document.ID)
		if commentErr != nil {
			return nil, nil, 0, false, commentErr
		}
		comments = loaded
		cost += commentCost
	}
	return &document, comments, cost, false, nil
}

// ReadLiveRealtimeProject reads a project, its direct dependency teams and
// optional updates from one repeatable-read SQL snapshot, bound to epoch.
// found is false when the project does not exist (e.g. deleted).
func (s *SQLiteStore) ReadLiveRealtimeProject(ctx context.Context, workspace, workspaceID, epoch, id string, withUpdates bool) (domain.Project, []domain.Project, []ProjectEventDependency, []domain.ProjectUpdate, string, bool, error) {
	if !s.RealtimeEpochsReady() || workspace == "" || workspaceID == "" || epoch == "" || id == "" || !validMetadataKey(RecordKey{"projects", id}) {
		return domain.Project{}, nil, nil, nil, "", false, ErrEventAccessStale
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return domain.Project{}, nil, nil, nil, "", false, err
	}
	admitted, release, err := s.admitMetadataWork(ctx, 4*ProjectEventProofBytes)
	if err != nil {
		return domain.Project{}, nil, nil, nil, "", false, err
	}
	defer release()
	ctx = admitted
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return domain.Project{}, nil, nil, nil, "", false, err
	}
	defer tx.Rollback()
	txCtx := s.liveSnapshotTxContext(ctx, workspace, tx)
	coverage, args := recordJournalCoverageSQL(tx, workspace)
	var liveKey, liveID, generation string
	var policyNum, revision int64
	var gaps, phase int
	var raw []byte
	split := s.db.projectSplitReads.Load()
	body := ",CASE WHEN " + metadataByteLength(s.dialect, "p.data") + "<=? THEN p.data END"
	args = append(args, ProjectEventProofBytes)
	fields := []any{&liveKey, &liveID, &generation, &policyNum, &revision, &gaps, &raw}
	if split {
		body += ",COALESCE((SELECT phase FROM project_split_state WHERE workspace_id=w.workspace_id),0)"
		fields = append(fields, &phase)
	}
	join := " JOIN workspace_metadata_records p ON " + s.metadataRecordKeyEquals("p.workspace_key", "w.workspace_key") + " AND " + s.metadataRecordKeyEquals("p.field", "v.field") + " AND " + s.metadataRecordKeyEquals("p.record_key", "v.record_key")
	q := "SELECT w.workspace_key,w.workspace_id,m.generation,COALESCE(a.epoch,0),v.version," + coverage + body +
		" FROM workspace_states w CROSS JOIN record_journal_mode m LEFT JOIN workspace_authz_epochs a ON a.workspace_id=" + recordJournalIdentity(tx, "w.workspace_id") +
		" JOIN record_versions v ON v.workspace_key=" + recordJournalIdentity(tx, "w.workspace_key") + join +
		" WHERE w.workspace_key=? AND m.id=1 AND m.enabled=1 AND " + s.metadataRecordKeyEquals("v.field", "'projects'") + " AND " + s.metadataRecordKeyEquals("v.record_key", "?") + " AND v.deleted=0"
	err = tx.QueryRowContext(ctx, q, append(args, workspace, id)...).Scan(fields...)
	if errors.Is(err, sql.ErrNoRows) {
		wsID, liveEpoch, checkErr := s.readLiveEpochInTx(ctx, tx, workspace)
		if checkErr != nil {
			return domain.Project{}, nil, nil, nil, "", false, checkErr
		}
		if wsID != workspaceID || liveEpoch != epoch {
			return domain.Project{}, nil, nil, nil, "", false, ErrEventAccessStale
		}
		return domain.Project{}, nil, nil, nil, "", false, nil
	}
	if err != nil {
		return domain.Project{}, nil, nil, nil, "", false, err
	}
	if gaps != 0 {
		return domain.Project{}, nil, nil, nil, "", false, ErrRecordJournalCoverage
	}
	if liveKey != workspace || liveID != workspaceID || generation == "" || generation+":"+strconv.FormatInt(policyNum, 10) != epoch {
		return domain.Project{}, nil, nil, nil, "", false, ErrEventAccessStale
	}
	current := strconv.FormatInt(revision, 10)
	if split && len(raw) > 0 {
		var users int64
		raw, users, err = s.expandEventProject(txCtx, tx, workspace, id, raw, phase, true)
		if err != nil {
			return domain.Project{}, nil, nil, nil, "", false, err
		}
		if users > 0 {
			current += "@users=" + strconv.FormatInt(users, 10)
		}
	}
	if len(raw) == 0 || len(raw) > ProjectEventProofBytes {
		return domain.Project{}, nil, nil, nil, "", false, ErrEventSourceBudget
	}
	var item domain.Project
	ok, err := s.decodeProjectEvent(txCtx, raw, id, &item)
	if err != nil {
		return domain.Project{}, nil, nil, nil, "", false, err
	}
	if !ok {
		return domain.Project{}, nil, nil, nil, "", false, ErrEventSourceBudget
	}
	var deps []domain.Project
	var refs []ProjectEventDependency
	if len(item.DependencyIDs) > 0 {
		var depsOK bool
		deps, refs, depsOK, err = s.readProjectEventDependenciesAt(txCtx, workspace, id, item.DependencyIDs, true)
		if err != nil {
			return domain.Project{}, nil, nil, nil, "", false, err
		}
		if !depsOK {
			teams, _, teamErr := s.ReadRealtimeProjectTeams(txCtx, workspace, item.DependencyIDs)
			if teamErr != nil {
				return domain.Project{}, nil, nil, nil, "", false, teamErr
			}
			deps = make([]domain.Project, 0, len(teams))
			for depID, teamIDs := range teams {
				if depID != id {
					deps = append(deps, domain.Project{ID: depID, TeamIDs: teamIDs})
				}
			}
			refs = nil
		}
	}
	var updates []domain.ProjectUpdate
	if withUpdates {
		updates, err = s.readLiveProjectUpdatesInTx(ctx, tx, workspace, id)
		if err != nil {
			return domain.Project{}, nil, nil, nil, "", false, err
		}
	}
	return item, deps, refs, updates, current, true, nil
}

func (s *SQLiteStore) readLiveProjectUpdatesInTx(ctx context.Context, tx *sqlTx, workspace, parentID string) ([]domain.ProjectUpdate, error) {
	const maxBytes = 256 << 10
	lengthSQL := metadataByteLength(s.dialect, "data")
	updates := []domain.ProjectUpdate{}
	used := 0
	scanRow := func(raw []byte) error {
		if raw == nil {
			return ErrEventSourceBudget
		}
		used += len(raw)*3 + 128
		if used > maxBytes {
			return ErrEventSourceBudget
		}
		trimmed := strings.TrimSpace(string(raw))
		if strings.HasPrefix(trimmed, "[") {
			var list []domain.ProjectUpdate
			if err := json.Unmarshal(raw, &list); err != nil {
				return err
			}
			updates = append(updates, list...)
			return nil
		}
		var wrapped struct {
			Parent string                `json:"parent"`
			Null   bool                  `json:"null"`
			Item   *domain.ProjectUpdate `json:"item"`
		}
		if err := json.Unmarshal(raw, &wrapped); err != nil {
			return err
		}
		if wrapped.Item != nil && wrapped.Parent == parentID {
			updates = append(updates, *wrapped.Item)
		}
		return nil
	}
	// Check map-layout row first (record_key = parentID).
	var mapRaw []byte
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='projectUpdates' AND `+s.metadataRecordKeyEquals("record_key", "?"), maxBytes, workspace, parentID).Scan(&mapRaw)
	if err == nil {
		if err := scanRow(mapRaw); err != nil {
			return nil, err
		}
		return updates, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// Split updates-layout rows indexed by parent.
	var q string
	var args []any
	switch s.dialect {
	case "mysql":
		digest := sha256.Sum256([]byte(parentID))
		q = `SELECT CASE WHEN ` + lengthSQL + `<=? THEN data ELSE NULL END FROM workspace_metadata_records FORCE INDEX (` + projectUpdateParentIndex + `) WHERE workspace_key=? AND field='projectUpdates' AND project_update_parent_digest=? ORDER BY collection_order ASC, record_key ASC LIMIT 257`
		args = []any{maxBytes, workspace, digest[:]}
	case "postgres":
		q = `SELECT CASE WHEN ` + lengthSQL + `<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='projectUpdates' AND flow_project_update_parent(data)=? ORDER BY collection_order ASC, record_key ASC LIMIT 257`
		args = []any{maxBytes, workspace, parentID}
	default:
		q = `SELECT CASE WHEN ` + lengthSQL + `<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='projectUpdates' AND (` + sqliteProjectUpdateParent + `)=? ORDER BY collection_order ASC, record_key ASC LIMIT 257`
		args = []any{maxBytes, workspace, parentID}
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > 256 {
			return nil, ErrEventSourceBudget
		}
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := scanRow(raw); err != nil {
			return nil, err
		}
	}
	return updates, rows.Err()
}

func normalizeRealtimeInitiative(initiative *domain.Initiative) {
	if initiative.ContributingTeamIDs == nil {
		initiative.ContributingTeamIDs = []string{}
	}
	if initiative.LabelIDs == nil {
		initiative.LabelIDs = []string{}
	}
	if initiative.ParentInitiativeIDs == nil {
		initiative.ParentInitiativeIDs = []string{}
	}
	if initiative.ProjectIDs == nil {
		initiative.ProjectIDs = []string{}
	}
	if initiative.Resources == nil {
		initiative.Resources = []domain.InitiativeResource{}
	}
	if initiative.Comments == nil {
		initiative.Comments = []domain.Comment{}
	}
	if initiative.DescriptionHistory == nil {
		initiative.DescriptionHistory = []domain.InitiativeDescriptionRevision{}
	}
	if initiative.UpdateSchedule.Cadence == "" {
		initiative.UpdateSchedule = domain.InitiativeUpdateSchedule{Cadence: "none", Weekday: 1, TimeRange: "09:00-12:00"}
	}
	if !initiative.NotificationRules.DescriptionChanges && !initiative.NotificationRules.NewUpdate && !initiative.NotificationRules.AllProjectUpdates {
		initiative.NotificationRules = domain.InitiativeNotificationRules{DescriptionChanges: true, NewUpdate: true}
	}
}

// ReadLiveRealtimeInitiative reads an initiative, its parent initiatives,
// linked projects' teams and optional updates from one repeatable-read SQL
// snapshot, independent of the installed workspace image.
func (s *SQLiteStore) ReadLiveRealtimeInitiative(ctx context.Context, workspace, id string, withUpdates bool) (*PulseFeedSnapshot, map[string][]string, int, bool, error) {
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return nil, nil, 0, false, err
	}
	if id == "" || !validMetadataKey(RecordKey{"initiatives", id}) {
		return &PulseFeedSnapshot{ProjectUpdates: map[string][]domain.ProjectUpdate{}, InitiativeUpdates: map[string][]domain.InitiativeUpdate{}}, nil, 0, false, nil
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, nil, 0, false, err
	}
	defer tx.Rollback()
	txCtx := s.liveSnapshotTxContext(ctx, workspace, tx)
	lengthSQL := metadataByteLength(s.dialect, "data")
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='initiatives' AND `+s.metadataRecordKeyEquals("record_key", "?"), 256<<10, workspace, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return &PulseFeedSnapshot{ProjectUpdates: map[string][]domain.ProjectUpdate{}, InitiativeUpdates: map[string][]domain.InitiativeUpdate{}}, nil, 0, false, nil
	}
	if err != nil {
		return nil, nil, 0, false, err
	}
	if raw == nil {
		return nil, nil, 0, false, ErrEventSourceBudget
	}
	var root domain.Initiative
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, nil, 0, false, err
	}
	normalizeRealtimeInitiative(&root)
	cost := len(raw)*3 + 512
	compact := &PulseFeedSnapshot{
		Initiatives:       []domain.Initiative{root},
		ProjectUpdates:    map[string][]domain.ProjectUpdate{},
		InitiativeUpdates: map[string][]domain.InitiativeUpdate{},
	}
	parents := slices.Clone(root.ParentInitiativeIDs)
	// Bounded PK prefix scan on (workspace_key, field='initiativeRelations').
	// Never scan an unbounded collection per event: exceeding the cap returns
	// ErrEventSourceBudget so the stream emits a live-validated resync marker.
	relRows, err := tx.QueryContext(ctx,
		`SELECT collection_order,record_key,CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='initiativeRelations' ORDER BY record_key ASC LIMIT ?`,
		64<<10, workspace, liveInitiativeCollectionLimit+1)
	if err != nil {
		return nil, nil, 0, false, err
	}
	type orderedRelation struct {
		order     int64
		key       string
		relatedID string
	}
	matchedRels := []orderedRelation{}
	relCount := 0
	for relRows.Next() {
		relCount++
		if relCount > liveInitiativeCollectionLimit {
			relRows.Close()
			return nil, nil, 0, false, ErrEventSourceBudget
		}
		var order int64
		var key string
		var relRaw []byte
		if err := relRows.Scan(&order, &key, &relRaw); err != nil {
			relRows.Close()
			return nil, nil, 0, false, err
		}
		if relRaw == nil {
			relRows.Close()
			return nil, nil, 0, false, ErrEventSourceBudget
		}
		var rel domain.InitiativeRelation
		if err := json.Unmarshal(relRaw, &rel); err != nil {
			relRows.Close()
			return nil, nil, 0, false, err
		}
		if rel.Type == "parent" && rel.InitiativeID == id && rel.RelatedInitiativeID != "" {
			matchedRels = append(matchedRels, orderedRelation{order: order, key: key, relatedID: rel.RelatedInitiativeID})
		}
	}
	if err := relRows.Err(); err != nil {
		relRows.Close()
		return nil, nil, 0, false, err
	}
	relRows.Close()
	slices.SortFunc(matchedRels, func(a, b orderedRelation) int {
		if c := cmp.Compare(a.order, b.order); c != 0 {
			return c
		}
		return cmp.Compare(a.key, b.key)
	})
	for _, m := range matchedRels {
		if !slices.Contains(parents, m.relatedID) {
			parents = append(parents, m.relatedID)
			if len(parents) > liveInitiativeCollectionLimit {
				return nil, nil, 0, false, ErrEventSourceBudget
			}
		}
	}
	if len(parents) > 0 {
		parentScopes, err := s.ReadRealtimeMetadataScopes(txCtx, workspace, "initiatives", parents)
		if err != nil {
			return nil, nil, 0, false, err
		}
		for _, parentID := range parents {
			rawScope, exists := parentScopes[parentID]
			if !exists {
				continue
			}
			var parent domain.Initiative
			if err := json.Unmarshal(rawScope, &parent); err != nil {
				return nil, nil, 0, false, err
			}
			normalizeRealtimeInitiative(&parent)
			compact.Initiatives = append(compact.Initiatives, parent)
			compact.InitiativeRelations = append(compact.InitiativeRelations, domain.InitiativeRelation{ID: parentID, Type: "parent", InitiativeID: id, RelatedInitiativeID: parentID})
			cost += len(rawScope)*3 + 128
		}
	}
	projectIDs := []string{}
	initiativeProjects := map[string][]string{}
	for _, item := range compact.Initiatives {
		initiativeProjects[item.ID] = slices.Clone(item.ProjectIDs)
		projectIDs = append(projectIDs, item.ProjectIDs...)
	}
	if len(projectIDs) > 0 {
		teams, teamCost, err := s.ReadRealtimeProjectTeams(txCtx, workspace, projectIDs)
		if err != nil {
			return nil, nil, 0, false, err
		}
		cost += teamCost
		for projectID, teamIDs := range teams {
			compact.Projects = append(compact.Projects, domain.Project{ID: projectID, TeamIDs: teamIDs})
		}
	}
	if withUpdates {
		const maxUpdateBytes = 256 << 10
		used := 0
		updates := []domain.InitiativeUpdate{}
		// 1. Check map-layout row first by PK (record_key = id).
		var mapRaw []byte
		mapErr := tx.QueryRowContext(ctx,
			`SELECT CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='initiativeUpdates' AND `+s.metadataRecordKeyEquals("record_key", "?"),
			maxUpdateBytes, workspace, id).Scan(&mapRaw)
		if mapErr == nil {
			if mapRaw == nil {
				return nil, nil, 0, false, ErrEventSourceBudget
			}
			used = len(mapRaw)*3 + 128
			if used > maxUpdateBytes {
				return nil, nil, 0, false, ErrEventSourceBudget
			}
			if err := json.Unmarshal(mapRaw, &updates); err != nil {
				return nil, nil, 0, false, err
			}
		} else if !errors.Is(mapErr, sql.ErrNoRows) {
			return nil, nil, 0, false, mapErr
		} else {
			// 2. Check split-layout parent marker by PK (sha256("parent:"+id)).
			// If absent, this initiative has no split update rows.
			markerKey := fmt.Sprintf("%x", sha256.Sum256([]byte("parent:"+id)))
			var markerExists int
			markerErr := tx.QueryRowContext(ctx,
				`SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='initiativeUpdates' AND `+s.metadataRecordKeyEquals("record_key", "?"),
				workspace, markerKey).Scan(&markerExists)
			if markerErr != nil && !errors.Is(markerErr, sql.ErrNoRows) {
				return nil, nil, 0, false, markerErr
			}
			if markerErr == nil {
				// 3. Bounded PK prefix read on (workspace_key, field='initiativeUpdates').
				// Exceeding liveInitiativeCollectionLimit returns ErrEventSourceBudget
				// so the stream emits a live-validated resync instead of scanning.
				rows, err := tx.QueryContext(ctx,
					`SELECT collection_order,record_key,CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='initiativeUpdates' ORDER BY record_key ASC LIMIT ?`,
					maxUpdateBytes, workspace, liveInitiativeCollectionLimit+1)
				if err != nil {
					return nil, nil, 0, false, err
				}
				defer rows.Close()
				type orderedUpdate struct {
					order int64
					key   string
					item  domain.InitiativeUpdate
				}
				matched := []orderedUpdate{}
				count := 0
				for rows.Next() {
					count++
					if count > liveInitiativeCollectionLimit {
						return nil, nil, 0, false, ErrEventSourceBudget
					}
					var order int64
					var key string
					var uRaw []byte
					if err := rows.Scan(&order, &key, &uRaw); err != nil {
						return nil, nil, 0, false, err
					}
					if uRaw == nil {
						return nil, nil, 0, false, ErrEventSourceBudget
					}
					var wrapped struct {
						Parent string                   `json:"parent"`
						Item   *domain.InitiativeUpdate `json:"item"`
					}
					if err := json.Unmarshal(uRaw, &wrapped); err != nil {
						return nil, nil, 0, false, err
					}
					if wrapped.Item != nil && wrapped.Parent == id {
						used += len(uRaw)*3 + 128
						if used > maxUpdateBytes {
							return nil, nil, 0, false, ErrEventSourceBudget
						}
						matched = append(matched, orderedUpdate{order: order, key: key, item: *wrapped.Item})
					}
				}
				if err := rows.Err(); err != nil {
					return nil, nil, 0, false, err
				}
				slices.SortFunc(matched, func(a, b orderedUpdate) int {
					if c := cmp.Compare(a.order, b.order); c != 0 {
						return c
					}
					return cmp.Compare(a.key, b.key)
				})
				for _, m := range matched {
					updates = append(updates, m.item)
				}
			}
		}
		for i := range updates {
			if updates[i].Comments == nil {
				updates[i].Comments = []domain.Comment{}
			}
			if updates[i].Reactions == nil {
				updates[i].Reactions = map[string][]string{}
			}
		}
		compact.InitiativeUpdates[id] = updates
		cost += used
	}
	return compact, initiativeProjects, cost, true, nil
}

// LivePolicyRecordResult is one policy-ruled metadata record and its direct
// authorization references read in a single SQL snapshot.
type LivePolicyRecordResult struct {
	Raw          json.RawMessage
	Field        string
	Found        bool
	ProjectTeams map[string][]string
	Issues       *RealtimeIssueSource
	Bytes        int
}

// ReadLiveRealtimePolicyRecord reads one policy-ruled metadata record and any
// referenced project teams or issue visibility scopes from one repeatable-read
// SQL snapshot.
func (s *SQLiteStore) ReadLiveRealtimePolicyRecord(ctx context.Context, workspace, workspaceID string, fields []string, aggregateID string) (LivePolicyRecordResult, error) {
	var result LivePolicyRecordResult
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return result, err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	txCtx := s.liveSnapshotTxContext(ctx, workspace, tx)
	lengthSQL := metadataByteLength(s.dialect, "data")
	for _, field := range fields {
		if !validMetadataKey(RecordKey{field, aggregateID}) {
			continue
		}
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+s.metadataRecordKeyEquals("record_key", "?"), MetadataRecordPageMaxBytes, workspace, field, aggregateID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return result, err
		}
		if raw == nil {
			return result, ErrEventSourceBudget
		}
		result.Raw = raw
		result.Field = field
		result.Found = true
		result.Bytes += len(raw) * 3
		break
	}
	if !result.Found {
		return result, nil
	}
	var refs struct {
		ProjectID string   `json:"projectId"`
		IssueID   string   `json:"issueId"`
		IssueIDs  []string `json:"issueIds"`
	}
	if err := json.Unmarshal(result.Raw, &refs); err != nil {
		return result, err
	}
	if refs.ProjectID != "" {
		teams, cost, err := s.ReadRealtimeProjectTeams(txCtx, workspace, []string{refs.ProjectID})
		if err != nil {
			return result, err
		}
		result.ProjectTeams = teams
		result.Bytes += cost
	}
	issueIDs := slices.Clone(refs.IssueIDs)
	if refs.IssueID != "" {
		issueIDs = append(issueIDs, refs.IssueID)
	}
	if len(issueIDs) > 0 {
		issues, err := s.readRealtimeIssueSourceSnapshot(txCtx, workspace, issueIDs, EventSourceVersion{WorkspaceID: workspaceID}, false)
		if err != nil {
			return result, err
		}
		result.Issues = issues
		result.Bytes += issues.Bytes()
	}
	return result, nil
}

// ReadLivePresenceVisibility resolves issue and document visibility inputs for
// a presence roster from one repeatable-read SQL snapshot, independent of the
// installed workspace image.
func (s *SQLiteStore) ReadLivePresenceVisibility(ctx context.Context, workspace string, issueIDs, docRefs []string, query IssueRecordQuery, policy *EventPolicySource) (map[string]bool, map[string]domain.Document, error) {
	if policy == nil || policy.store != s || policy.workspace != workspace {
		return nil, nil, ErrAuthForbidden
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	txCtx := s.liveSnapshotTxContext(ctx, workspace, tx)
	var visibleIssues map[string]bool
	if len(issueIDs) > 0 {
		visibleIssues, err = s.VisibleIssueRecordIDs(txCtx, query, issueIDs)
		if err != nil {
			return nil, nil, err
		}
	}
	docs := map[string]domain.Document{}
	seen := map[string]bool{}
	lengthSQL := metadataByteLength(s.dialect, "data")
	for _, ref := range docRefs {
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		var raw []byte
		var found bool
		var matchedBySlug bool
		if validMetadataKey(RecordKey{"documents", ref}) {
			err := tx.QueryRowContext(ctx,
				`SELECT CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND `+s.metadataRecordKeyEquals("record_key", "?"),
				MetadataRecordPageMaxBytes, workspace, ref).Scan(&raw)
			if err == nil {
				if raw == nil {
					return nil, nil, ErrEventSourceBudget
				}
				found = true
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, nil, err
			}
		}
		if !found {
			resolvedID, ok, err := s.resolveLiveDocumentSlugInTx(ctx, tx, workspace, ref)
			if err != nil {
				return nil, nil, err
			}
			if !ok || !validMetadataKey(RecordKey{"documents", resolvedID}) {
				continue
			}
			err = tx.QueryRowContext(ctx,
				`SELECT CASE WHEN `+lengthSQL+`<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND `+s.metadataRecordKeyEquals("record_key", "?"),
				MetadataRecordPageMaxBytes, workspace, resolvedID).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			if raw == nil {
				return nil, nil, ErrEventSourceBudget
			}
			matchedBySlug = true
		}
		var header struct {
			ID               string                      `json:"id"`
			SlugID           string                      `json:"slugId"`
			TeamIDs          []string                    `json:"teamIds"`
			InheritedTeamIDs []string                    `json:"inheritedTeamIds"`
			IssueID          string                      `json:"issueId"`
			IssueTeamID      string                      `json:"issueTeamId"`
			ProjectIDs       []string                    `json:"projectIds"`
			Restricted       bool                        `json:"restricted"`
			Creator          domain.User                 `json:"creator"`
			Permissions      []domain.DocumentPermission `json:"permissions"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			return nil, nil, err
		}
		if matchedBySlug && header.SlugID != ref {
			continue
		}
		doc := domain.Document{
			ID:               header.ID,
			SlugID:           header.SlugID,
			TeamIDs:          header.TeamIDs,
			InheritedTeamIDs: header.InheritedTeamIDs,
			IssueID:          header.IssueID,
			IssueTeamID:      header.IssueTeamID,
			ProjectIDs:       header.ProjectIDs,
			Restricted:       header.Restricted,
			Creator:          header.Creator,
			Permissions:      header.Permissions,
		}
		if len(doc.Permissions) == 0 && doc.Creator.ID != "" {
			normalizeDocumentPermissions(&doc)
		}
		if len(doc.ProjectIDs) > 0 || doc.IssueID != "" {
			teams, _, err := s.ReadRealtimeProjectTeams(txCtx, workspace, doc.ProjectIDs)
			if err != nil {
				return nil, nil, err
			}
			projects := make([]domain.Project, 0, len(doc.ProjectIDs))
			for _, id := range doc.ProjectIDs {
				if ids, exists := teams[id]; exists {
					projects = append(projects, domain.Project{ID: id, TeamIDs: ids})
				}
			}
			issueTeam := doc.IssueTeamID
			if doc.IssueID != "" {
				var currentTeam string
				err := tx.QueryRowContext(ctx, `SELECT team_id FROM issue_records WHERE workspace_key=? AND id=?`, workspace, doc.IssueID).Scan(&currentTeam)
				if err == nil && currentTeam != "" {
					issueTeam = currentTeam
				} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, nil, err
				}
			}
			doc.InheritedTeamIDs = domain.InheritedDocumentTeams(issueTeam, doc.ProjectIDs, projects, policy.metadata.Teams)
			doc.IssueTeamID = issueTeam
		}
		docs[ref] = doc
	}
	return visibleIssues, docs, nil
}
