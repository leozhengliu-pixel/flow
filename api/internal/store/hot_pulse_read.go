package store

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// PulseRead owns the installed source, selected values, rule indexes and response
// encoding work. Values preserve JSON and instant comparisons, not native time
// Location identity, and must never become mutation preimages. Keep the read
// open until the response has been written.
type PulseRead struct {
	Snapshot    *PulseFeedSnapshot
	store       *SQLiteStore
	workspace   string
	owner       *InstalledMetadataRead
	source      *metadataLogicalSource
	releases    []func()
	search      *pulseSelection
	authorIndex map[string][]metadataLogicalIndexed
	authorWork  *ResourceRead
	authors     map[string]*pulseAuthor
	onAuthor    func() // counts directory projections in tests
	once        sync.Once
}

func (r *PulseRead) Close() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		r.clearAuthors()
		r.Snapshot, r.authors, r.authorIndex = nil, nil, nil
		r.authorWork.Close()
		r.releaseSince(0)
		if r.source != nil {
			r.source.Release()
		}
		if r.owner != nil {
			r.owner.Close()
		}
		r.releases, r.source, r.owner, r.search = nil, nil, nil, nil
	})
}

// TransferOutput retains selected values through the containing operation.
func (r *PulseRead) TransferOutput(ctx context.Context) error {
	if r == nil || !registerMetadataOutputClose(ctx, r.Close) {
		r.Close()
		return recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
	}
	return nil
}

func (r *PulseRead) reserve(ctx context.Context, cost uint64) (func(), error) {
	if cost > uint64(metadataWorkBytes()) {
		return nil, ErrMetadataWorkBudget
	}
	_, release, err := r.store.tryAdmitAdditionalMetadataWork(context.WithValue(ctx, metadataWorkLeaseKey{}, nil), int(cost))
	return release, err
}

func (r *PulseRead) value(ctx context.Context, node metadataLogicalNode) (reflect.Value, error) {
	if node.cost > (uint64(metadataWorkBytes())-256)/8 {
		return reflect.Value{}, ErrMetadataWorkBudget
	}
	release, err := r.reserve(ctx, node.cost*8+256)
	if err != nil {
		return reflect.Value{}, err
	}
	r.releases = append(r.releases, release)
	value, err := node.WireValue(ctx, int(node.cost))
	if err == nil && (node.typ == reflect.TypeFor[domain.ProjectUpdate]() || node.typ == reflect.TypeFor[domain.InitiativeUpdate]()) {
		err = r.updateAuthors(ctx, value, len(r.releases)-1)
	}
	return value, err
}

// BeginPulseRead uses the caller’s pinned generation or the installed Pulse source.
// indexed=false skips all update records. It is a trusted read, not authority.
func (s *SQLiteStore) BeginPulseRead(ctx context.Context, workspace string, indexed bool) (_ *PulseRead, found bool, err error) {
	return s.beginPulseRead(ctx, workspace, indexed, pulseReadSources)
}

// BeginPulseUnreadRead opens with workspace identity and feature settings.
// The caller resolves the viewer and their last visit before selecting updates.
func (s *SQLiteStore) BeginPulseUnreadRead(ctx context.Context, workspace string) (*PulseRead, bool, error) {
	return s.beginPulseRead(ctx, workspace, true, pulseReadUnread)
}

// BeginPulseScheduleRead first loads only identity and feature settings. A
// disabled scheduler never visits per-user settings or update collections.
func (s *SQLiteStore) BeginPulseScheduleRead(ctx context.Context, workspace string) (*PulseRead, bool, error) {
	read, found, err := s.beginPulseRead(ctx, workspace, false, pulseReadSchedule)
	if batch, _ := ctx.Value(pulseScheduleKey{}).(*pulseScheduleSnapshot); batch != nil && err == nil && found {
		batch.read = read
	}
	return read, found, err
}

// pulseReadSelection controls which installed records the read opens.
type pulseReadSelection int

const (
	pulseReadSources pulseReadSelection = iota
	pulseReadSchedule
	pulseReadNothing
	pulseReadUnread
)

func (s *SQLiteStore) beginPulseRead(ctx context.Context, workspace string, indexed bool, selection pulseReadSelection) (result *PulseRead, found bool, err error) {
	schedule := selection == pulseReadSchedule
	if !s.BoundedMetadataEnabled() {
		var snapshot *PulseFeedSnapshot
		if schedule {
			snapshot, found = s.legacyPulseSchedule(workspace, false)
		} else if indexed {
			snapshot, found = s.PulseFeed(workspace)
		} else {
			snapshot, found = s.PulseSources(workspace)
		}
		if !found {
			return nil, false, nil
		}
		return &PulseRead{Snapshot: snapshot, store: s, workspace: workspace}, true, nil
	}
	read := &PulseRead{Snapshot: &PulseFeedSnapshot{}, store: s, workspace: workspace}
	defer func() {
		if result == nil {
			read.Close()
		}
	}()
	if binding, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding); pinned && (selection == pulseReadUnread || selection == pulseReadSources) {
		if _, _, ok := s.pinnedSnapshotStamp(ctx, binding.reader, workspace); !ok {
			return nil, false, ErrPeerSnapshotRequired
		}
		owner := &ResourceRead{store: s, deltaOnly: true}
		read.releases = append(read.releases, owner.Close)
		err = owner.recoverSnapshotSource(ctx, binding.reader, workspace, binding.stamp, nil)
		read.source, owner.source = owner.source, nil
	} else if read.owner, found, err = s.BeginInstalledMetadataRead(ctx, workspace); err != nil || !found {
		return nil, found, err
	} else if batch, _ := ctx.Value(pulseScheduleKey{}).(*pulseScheduleSnapshot); schedule && batch != nil && batch.owner.source != nil {
		if err = batch.owner.source.Retain(); err == nil {
			read.source = batch.owner.source
		}
	} else {
		read.source, err = read.owner.retainSource(ctx, read.owner.workspace)
	}
	if err != nil {
		return nil, true, err
	}
	release, err := read.reserve(ctx, 128<<10)
	if err != nil {
		return nil, true, err
	}
	read.releases = append(read.releases, release)
	if schedule || selection == pulseReadUnread {
		for _, item := range []struct {
			name   string
			target any
		}{
			{"workspace", &read.Snapshot.Workspace}, {"workspaceSettings", &read.Snapshot.WorkspaceSettings},
		} {
			value, err := read.value(ctx, read.field(item.name))
			if err != nil {
				return nil, true, err
			}
			reflect.ValueOf(item.target).Elem().Set(value)
		}
	} else if selection == pulseReadSources {
		if err := read.sources(ctx, false); err != nil {
			return nil, true, err
		}
	}
	if indexed && selection != pulseReadUnread {
		if err := read.index(ctx, nil); err != nil {
			return nil, true, err
		}
	}
	return read, true, nil
}

// LoadSchedule adds only scheduler-consumed settings. The settings map is
// limited to the exact pulseDeliveryCursors key, preserving its native value.
func (r *PulseRead) LoadSchedule(ctx context.Context) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if r.source == nil {
		snapshot, found := r.store.legacyPulseSchedule(r.workspace, true)
		if !found {
			return ErrResourceAccessChanged
		}
		r.Snapshot = snapshot
		return nil
	}
	for _, name := range []string{"settings", "userSettings", "teamSettings"} {
		if err := r.field(name).MapEntries(ctx, func(key, node metadataLogicalNode) error {
			if name == "settings" {
				match, err := key.StringEqual(ctx, "pulseDeliveryCursors")
				if err != nil || !match {
					return err
				}
				value, err := r.value(ctx, node)
				if err == nil {
					r.Snapshot.Settings = map[string]any{"pulseDeliveryCursors": value.Interface()}
				}
				return err
			}
			value, err := r.value(ctx, key)
			if err != nil {
				return err
			}
			id := value.String()
			if name == "userSettings" {
				var settings domain.UserSettings
				if err := r.project(ctx, node, reflect.ValueOf(&settings).Elem(), strings.Fields("PulseSchedule Timezone")); err != nil {
					return err
				}
				if r.Snapshot.UserSettings == nil {
					r.Snapshot.UserSettings = map[string]domain.UserSettings{}
				}
				r.Snapshot.UserSettings[id] = settings
			} else {
				var settings domain.TeamSettings
				if err := r.project(ctx, node, reflect.ValueOf(&settings).Elem(), []string{"Timezone"}); err != nil {
					return err
				}
				if r.Snapshot.TeamSettings == nil {
					r.Snapshot.TeamSettings = map[string]domain.TeamSettings{}
				}
				r.Snapshot.TeamSettings[id] = settings
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

type PulseScheduleMember struct {
	UserID, Role string
	Application  bool
}

// ScheduleMembers preserves the member order used by the scheduler's batch
// limit. App members still participate in cursor advancement.
func (r *PulseRead) ScheduleMembers(ctx context.Context) ([]PulseScheduleMember, error) {
	if r.Snapshot == nil {
		return nil, errMetadataLogicalClosed
	}
	query := `SELECT u.id,m.role FROM workspace_memberships m
		JOIN auth_users u ON u.id=m.user_id WHERE m.workspace_id=? AND m.status='active'`
	args := []any{r.Snapshot.Workspace.ID}
	if batch, _ := ctx.Value(pulseScheduleKey{}).(*pulseScheduleSnapshot); batch != nil {
		// Directory erasure can precede the final membership removal.
		deleted := r.store.jsonText("d.data", "deleted")
		if r.store.dialect == "sqlite" {
			deleted = "CAST(" + deleted + " AS TEXT)"
		}
		query += ` AND u.active=1 AND u.deleted_at IS NULL AND NOT EXISTS (
			SELECT 1 FROM workspace_metadata_records d WHERE d.workspace_key=? AND d.field='users' AND d.record_key=u.id AND ` + deleted + ` IN ('1','true'))`
		args = append(args, r.workspace)
	}
	rows, err := r.store.db.QueryContext(ctx, query+" ORDER BY lower(u.display_name)", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []PulseScheduleMember
	for rows.Next() {
		var member PulseScheduleMember
		if err := rows.Scan(&member.UserID, &member.Role); err != nil {
			return nil, err
		}
		if r.source != nil {
			release, err := r.reserve(ctx, 256+2*uint64(len(member.UserID)+len(member.Role)))
			if err != nil {
				return nil, err
			}
			r.releases = append(r.releases, release)
		}
		member.Application = strings.HasPrefix(member.UserID, "app_")
		members = append(members, member)
	}
	return members, rows.Err()
}

func (s *SQLiteStore) legacyPulseSchedule(workspace string, settings bool) (*PulseFeedSnapshot, bool) {
	if s.BoundedMetadataEnabled() {
		// Off-mode only: a bounded image holds no settings collections.
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, found := s.workspaces[workspace]
	if !found {
		return nil, false
	}
	snapshot := &PulseFeedSnapshot{Workspace: domain.Workspace{ID: data.Workspace.ID, URLKey: data.Workspace.URLKey}}
	if enabled, configured := data.WorkspaceSettings.FeatureFlags["pulse"]; configured {
		snapshot.WorkspaceSettings.FeatureFlags = map[string]bool{"pulse": enabled}
	}
	snapshot.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule = data.WorkspaceSettings.FeatureSettings.PulseWorkspaceSchedule
	if settings {
		if cursor, found := data.Settings["pulseDeliveryCursors"]; found {
			snapshot.Settings = map[string]any{"pulseDeliveryCursors": cloneSnapshotValue(reflect.ValueOf(&cursor).Elem()).Interface()}
		}
		if len(data.UserSettings) > 0 {
			snapshot.UserSettings = make(map[string]domain.UserSettings, len(data.UserSettings))
			for id, user := range data.UserSettings {
				snapshot.UserSettings[id] = domain.UserSettings{PulseSchedule: user.PulseSchedule, Timezone: user.Timezone}
			}
		}
		if len(data.TeamSettings) > 0 {
			snapshot.TeamSettings = make(map[string]domain.TeamSettings, len(data.TeamSettings))
			for id, team := range data.TeamSettings {
				snapshot.TeamSettings[id] = domain.TeamSettings{Timezone: team.Timezone}
			}
		}
	}
	return snapshot, true
}

// LoadFeed adds source rules and ordered entries to a scheduler read.
func (r *PulseRead) LoadFeed(ctx context.Context) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if r.source == nil {
		snapshot, found := r.store.PulseFeed(r.workspace)
		if !found {
			return ErrResourceAccessChanged
		}
		r.Snapshot = snapshot
		return nil
	}
	if err := r.sources(ctx, false); err != nil {
		return err
	}
	return r.index(ctx, nil)
}

func (r *PulseRead) field(name string) metadataLogicalNode {
	index, _, _ := metadataLogicalField(name)
	return r.source.fields[index]
}

// errPulseFieldsRead ends a record's field walk once every wanted field was
// read: the remaining fields are not visited (each visit reads its header).
var errPulseFieldsRead = errors.New("pulse record fields read")

func (r *PulseRead) project(ctx context.Context, node metadataLogicalNode, target reflect.Value, fields []string) error {
	remaining := len(fields)
	err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if !slices.Contains(fields, key.String()) {
			return nil
		}
		if err := r.projectField(ctx, key.String(), child, target); err != nil {
			return err
		}
		if remaining--; remaining == 0 {
			return errPulseFieldsRead
		}
		return nil
	})
	if errors.Is(err, errPulseFieldsRead) {
		return nil
	}
	return err
}

func (r *PulseRead) projectField(ctx context.Context, name string, child metadataLogicalNode, target reflect.Value) error {
	if child.typ == reflect.TypeFor[*domain.User]() {
		return child.Children(ctx, func(_ reflect.Value, user metadataLogicalNode) error {
			value := reflect.New(reflect.TypeFor[domain.User]())
			if err := r.project(ctx, user, value.Elem(), strings.Fields("ID Name DisplayName")); err != nil {
				return err
			}
			target.FieldByName(name).Set(value)
			return nil
		})
	}
	if name == "Milestones" {
		return child.Children(ctx, func(_ reflect.Value, milestone metadataLogicalNode) error {
			var value domain.ProjectMilestone
			if err := r.project(ctx, milestone, reflect.ValueOf(&value).Elem(), strings.Fields("ID Name TargetDate")); err != nil {
				return err
			}
			field := target.FieldByName("Milestones")
			field.Set(reflect.Append(field, reflect.ValueOf(value)))
			return nil
		})
	}
	value, err := r.value(ctx, child)
	if err == nil {
		target.FieldByName(name).Set(value)
	}
	return err
}

var pulseProjectFields = strings.Fields("ID Name SlugID PreviousSlugIDs Icon Color Priority PriorityLabel Status Lead MemberIDs LabelIDs TeamIDs DependencyIDs Initiatives Milestones StartDate TargetDate ArchivedAt")
var pulseInitiativeFields = strings.Fields("ID Name SlugID PreviousSlugIDs Icon Color Status Owner LeadTeamID ContributingTeamIDs ParentInitiativeIDs ProjectIDs TargetDate")

func (r *PulseRead) sources(ctx context.Context, unread bool) error {
	for _, item := range []struct {
		name   string
		target any
	}{
		{"workspace", &r.Snapshot.Workspace},
		{"workspaceSettings", &r.Snapshot.WorkspaceSettings},
		{"initiativeRelations", &r.Snapshot.InitiativeRelations},
		{"subscriptions", &r.Snapshot.Subscriptions},
		{"savedViews", &r.Snapshot.SavedViews},
	} {
		if unread && (item.name == "workspace" || item.name == "workspaceSettings" || item.name == "savedViews") {
			continue
		}
		value, err := r.value(ctx, r.field(item.name))
		if err != nil {
			return err
		}
		reflect.ValueOf(item.target).Elem().Set(value)
	}
	if err := r.field("teams").Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		var team domain.Team
		if err := r.project(ctx, node, reflect.ValueOf(&team).Elem(), strings.Fields("ID Name Private ArchivedAt")); err != nil {
			return err
		}
		r.Snapshot.Teams = append(r.Snapshot.Teams, team)
		return nil
	}); err != nil {
		return err
	}
	if err := r.field("teamSettings").MapEntries(ctx, func(key, node metadataLogicalNode) error {
		value, err := r.value(ctx, key)
		if err != nil {
			return err
		}
		var settings domain.TeamSettings
		if err := r.project(ctx, node, reflect.ValueOf(&settings).Elem(), strings.Fields("ParentTeamID Access MembershipRestriction Timezone")); err != nil {
			return err
		}
		if r.Snapshot.TeamSettings == nil {
			r.Snapshot.TeamSettings = map[string]domain.TeamSettings{}
		}
		r.Snapshot.TeamSettings[value.String()] = settings
		return nil
	}); err != nil {
		return err
	}
	projectFields, initiativeFields := pulseProjectFields, pulseInitiativeFields
	if unread {
		projectFields = strings.Fields("ID Name Lead MemberIDs TeamIDs Initiatives ArchivedAt")
		initiativeFields = strings.Fields("ID Name Owner LeadTeamID ContributingTeamIDs ParentInitiativeIDs ProjectIDs")
	}
	return r.sourceHeaders(ctx, projectFields, initiativeFields, "", "projects", "initiatives")
}

func (r *PulseRead) sourceHeaders(ctx context.Context, projectFields, initiativeFields []string, commentID string, kinds ...string) error {
	for _, kind := range kinds {
		err := r.field(kind).Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
			start := len(r.releases)
			var retained uint64
			if kind == "projects" {
				var project domain.Project
				if err := r.project(ctx, node, reflect.ValueOf(&project).Elem(), projectFields); err != nil {
					return err
				}
				r.Snapshot.Projects = append(r.Snapshot.Projects, project)
				retained = pulseRetainedUpdateBytes(reflect.ValueOf(project))
			} else {
				var initiative domain.Initiative
				if err := r.project(ctx, node, reflect.ValueOf(&initiative).Elem(), initiativeFields); err != nil {
					return err
				}
				if commentID != "" {
					if err := r.findComment(ctx, node, commentID, &initiative.Comments); !errors.Is(err, errPulseFieldsRead) {
						r.releaseSince(start)
						return err
					}
				}
				r.Snapshot.Initiatives = append(r.Snapshot.Initiatives, initiative)
				retained = pulseRetainedUpdateBytes(reflect.ValueOf(initiative))
			}
			release, err := r.reserve(ctx, retained)
			r.releaseSince(start)
			if err == nil {
				r.releases = append(r.releases, release)
			}
			if err == nil && commentID != "" {
				return errPulseFieldsRead
			}
			return err
		})
		if errors.Is(err, errPulseFieldsRead) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// LoadUserSettings selects only the exact installed map key. It deliberately
// does not substitute a canonical user-settings row or normalize defaults.
func (r *PulseRead) LoadUserSettings(ctx context.Context, userID string) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if r.source == nil {
		return nil
	}
	return r.field("userSettings").MapEntries(ctx, func(key, node metadataLogicalNode) error {
		match, err := key.StringEqual(ctx, userID)
		if err != nil || !match {
			return err
		}
		var settings domain.UserSettings
		err = r.project(ctx, node, reflect.ValueOf(&settings).Elem(), []string{"FeedLastSeenTime"})
		if err == nil {
			if r.Snapshot.UserSettings == nil {
				r.Snapshot.UserSettings = map[string]domain.UserSettings{}
			}
			r.Snapshot.UserSettings[userID] = settings
		}
		return err
	})
}

// LoadLatestSnapshot visits history without decoding update details and retains
// the first nonnil snapshot, matching the legacy composer preview.
func (r *PulseRead) LoadLatestSnapshot(ctx context.Context, kind, sourceID string) (*domain.PulseSnapshot, error) {
	if r.Snapshot == nil {
		return nil, errMetadataLogicalClosed
	}
	if r.source == nil {
		if kind == "project" {
			for _, update := range r.Snapshot.ProjectUpdates[sourceID] {
				if update.Snapshot != nil {
					return update.Snapshot, nil
				}
			}
		} else {
			for _, update := range r.Snapshot.InitiativeUpdates[sourceID] {
				if update.Snapshot != nil {
					return update.Snapshot, nil
				}
			}
		}
		return nil, nil
	}
	if kind != "project" && kind != "initiative" {
		return nil, ErrMetadataRecordQuery
	}
	var result *domain.PulseSnapshot
	err := r.field(kind+"Updates").MapEntries(ctx, func(key, updates metadataLogicalNode) error {
		match, err := key.StringEqual(ctx, sourceID)
		if err != nil || !match {
			return err
		}
		return updates.Children(ctx, func(_ reflect.Value, update metadataLogicalNode) error {
			if result != nil {
				return nil
			}
			return update.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
				if key.String() != "Snapshot" {
					return nil
				}
				value, err := r.value(ctx, node)
				if err == nil {
					result = value.Interface().(*domain.PulseSnapshot)
				}
				return err
			})
		})
	})
	return result, err
}

type pulseSelection struct {
	work                           streamedWork
	nodes                          map[*PulseFeedEntry]*metadataLogicalNode
	sources                        map[string]metadataLogicalNode
	handles                        map[string]string
	cursor                         *PulseFeedEntry
	sidebar, eager, separateUnread bool
	compare                        func(*PulseFeedEntry, *PulseFeedEntry) int
	entries                        []*PulseFeedEntry
	since                          time.Time
	viewer                         string
}

func (r *PulseRead) mentionHandles(ctx context.Context) (map[string]string, error) {
	// Handles are the only user fields used by PulseMentions.
	handles := map[string]string{}
	err := r.field("users").Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		var user domain.User
		if err := r.project(ctx, node, reflect.ValueOf(&user).Elem(), strings.Fields("ID Email Name DisplayName Username")); err != nil {
			return err
		}
		for _, handle := range []string{user.Email, user.Name, strings.ReplaceAll(user.DisplayName, " ", ""), user.Username} {
			if handle = strings.ToLower(strings.TrimSpace(handle)); handle != "" {
				handles[handle] = user.ID
			}
		}
		return nil
	})
	return handles, err
}

func (r *PulseRead) releaseSince(start int) {
	for _, release := range r.releases[start:] {
		release()
	}
	clear(r.releases[start:])
	r.releases = r.releases[:start]
}

// LoadFeedPage also keeps unread candidates preceding the cursor.
func (r *PulseRead) LoadFeedPage(ctx context.Context, view string, cursor *PulseFeedEntry, since time.Time, viewer string) ([]*PulseFeedEntry, error) {
	p := &pulseSelection{compare: ComparePulseRecent, sidebar: view == "", separateUnread: cursor != nil || view == "popular", cursor: cursor, since: since, viewer: viewer}
	if view == "popular" {
		p.compare = ComparePulsePopular
	}
	err := r.index(ctx, p)
	if err == nil && p.sidebar && len(p.entries) > 0 {
		err = r.sources(ctx, true)
	}
	return p.entries, err
}

func (r *PulseRead) index(ctx context.Context, p *pulseSelection) error {
	if p == nil {
		p = &pulseSelection{eager: true, compare: ComparePulseRecent}
	}
	r.search = p
	p.nodes = make(map[*PulseFeedEntry]*metadataLogicalNode)
	p.sources = make(map[string]metadataLogicalNode)
	p.work.owner = &ResourceRead{store: r.store}
	r.releases = append(r.releases, p.work.owner.Close)
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	window := &metadataLogicalWindow{data: make([]byte, metadataLogicalSlideBytes)}
	for _, kind := range []string{"project", "initiative"} {
		field := r.field(kind + "Updates")
		field.sparse = true
		if err := field.MapEntries(ctx, func(key, updates metadataLogicalNode) error {
			var sourceID string
			var sourceLoaded bool
			// Reuse one window across sources. Only frame coordinates escape.
			if !updates.generic && updates.size <= int64(cap(window.data)) {
				window.storage, window.at, window.data = updates.source, updates.offset, window.data[:updates.size]
				if _, err := updates.source.ReadAt(window.data, updates.offset); err != nil {
					return err
				}
				updates.window = window
			}
			return updates.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
				entry := PulseFeedEntry{Kind: kind}
				// metadataStructFields preserves declaration order on write and read for both update structs.
				err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
					var dest any
					var err error
					switch key.String() {
					case "Comments":
						entry.Comments, _, err = metadataLogicalCollectionSize(ctx, child)
						return err
					case "Reactions":
						return child.MapEntries(ctx, func(_, users metadataLogicalNode) error {
							count, _, err := metadataLogicalCollectionSize(ctx, users)
							entry.Reactions += count
							return err
						})
					case "ID":
						dest = &entry.UpdateID
					case "Health":
						dest = &entry.Health
					case "CreatedAt":
						dest = &entry.CreatedAt
					case "User":
						if child, err = legacyMetadataRecordField(ctx, child, "ID"); err != nil {
							return err
						}
						dest = &entry.AuthorID
					default:
						return nil
					}
					if err := p.work.charge(ctx, uint64(max(2*child.size-(16<<10), 0))); err != nil {
						return err
					}
					value, err := child.WireValue(ctx, int(child.cost))
					if err == nil {
						reflect.ValueOf(dest).Elem().Set(value)
						if p.sidebar && (key.String() == "User" || key.String() == "CreatedAt" && !entry.CreatedAt.After(p.since)) {
							return errPulseFieldsRead
						}
					}
					return err
				})
				if err != nil && !errors.Is(err, errPulseFieldsRead) {
					return err
				}
				unread := entry.CreatedAt.After(p.since) && entry.AuthorID != p.viewer
				entry.Score = PulsePopularScore(entry.Comments, entry.Reactions, entry.CreatedAt)
				keep := p.cursor == nil || p.compare(&entry, p.cursor) >= 0
				if !unread && (p.sidebar || !keep) {
					return nil
				}
				if !sourceLoaded {
					source, err := r.value(ctx, key)
					if err != nil {
						return err
					}
					sourceID, sourceLoaded = source.String(), true
					if !p.sidebar {
						updates.window = nil
						p.sources[kind+":"+sourceID] = updates
					}
				}
				entry.SourceID = sourceID
				cost := uint64(reflect.TypeFor[PulseFeedEntry]().Size()+reflect.TypeFor[metadataLogicalNode]().Size()) + 128 + uint64(len(entry.UpdateID)+len(entry.Health)+len(entry.AuthorID))
				if err := p.work.charge(ctx, cost); err != nil {
					return err
				}
				node.window = nil
				p.nodes[&entry] = &node
				if unread && p.separateUnread {
					r.Snapshot.Recent = append(r.Snapshot.Recent, &entry)
				}
				if keep {
					p.entries = append(p.entries, &entry)
				}
				if p.eager {
					return r.LoadMentions(ctx, &entry)
				}
				return nil
			})
		}); err != nil {
			return err
		}
	}
	slices.SortFunc(p.entries, p.compare)
	if !p.separateUnread {
		r.Snapshot.Recent = p.entries
	} else {
		slices.SortFunc(r.Snapshot.Recent, ComparePulseRecent)
	}
	if p.eager {
		r.Snapshot.Popular = slices.Clone(r.Snapshot.Recent)
		slices.SortFunc(r.Snapshot.Popular, ComparePulsePopular)
	}
	return ctx.Err()
}

// Text mentions require @ and structured mentions require the viewer ID.
// A JSON escape can hide either, so any backslash also triggers decoding.
func pulseMentionBytes(ctx context.Context, n metadataLogicalNode, token string, buf []byte, handles map[string]string) (bool, error) {
	n.sparse = true
	off, end := n.offset, n.offset+n.size
	if !n.generic && n.typ.Kind() == reflect.String {
		off += 24 // frame header and string length
	}
	text := n.typ.Kind() == reflect.String
	for ; off < end && (!text || len(handles) > 0); off += int64(len(buf) - len(token) + 1) {
		c := metadataLogicalCursor{n, off, ctx}
		chunk := buf[:min(int64(len(buf)), end-off)]
		if err := c.read(chunk); err != nil {
			return false, err
		}
		split := off+int64(len(chunk)) < end && bytes.LastIndexByte(chunk, '@') > bytes.LastIndexAny(chunk, " \n\r\t")
		match := bytes.Contains(chunk, []byte(token)) && (!text || split || len(PulseMentions(string(chunk), nil, handles)) > 0)
		if len(token) > len(buf) || match || bytes.IndexByte(chunk, '\\') >= 0 {
			return true, nil
		}
	}
	return false, nil
}

type PulseMentionDecodeForTesting struct{}

// LoadMentions releases the text and retains only the viewer match on page reads.
func (r *PulseRead) LoadMentions(ctx context.Context, entry *PulseFeedEntry) error {
	p := r.search
	if p == nil || p.nodes[entry] == nil {
		return ErrMetadataRecordQuery
	}
	node := p.nodes[entry]
	if p.handles == nil {
		var err error
		if p.handles, err = r.mentionHandles(ctx); err != nil {
			return err
		}
		maps.DeleteFunc(p.handles, func(_, id string) bool { return !p.eager && id != p.viewer })
	}
	if !p.eager {
		entry.Mentions = []string{}
		for _, field := range []struct{ name, token string }{{"Body", "@"}, {"BodyData", p.viewer}} {
			child, err := legacyMetadataRecordField(ctx, *node, field.name)
			if err != nil {
				return err
			}
			possible, err := pulseMentionBytes(ctx, child, field.token, p.work.owner.buffer[:], p.handles)
			if err != nil || !possible && field.name == "BodyData" {
				return err
			}
			if possible {
				break
			}
		}
	}
	defer r.releaseSince(len(r.releases))
	var update domain.ProjectUpdate
	err := r.project(ctx, *node, reflect.ValueOf(&update).Elem(), []string{"Body", "BodyData"})
	if err != nil {
		return err
	}
	if observe, ok := ctx.Value(PulseMentionDecodeForTesting{}).(func()); ok {
		observe()
	}
	entry.Mentions = PulseMentions(update.Body, update.BodyData, p.handles)
	if p.eager {
		return p.work.charge(ctx, uint64(decodedValueBytes(reflect.ValueOf(entry.Mentions))))
	}
	match := slices.Contains(entry.Mentions, p.viewer)
	entry.Mentions = []string{}
	if match {
		entry.Mentions = []string{p.viewer}
	}
	return ctx.Err()
}

// MatchSearch streams the exact lowercase body + newline + display name +
// newline + name predicate used by the legacy index. search is already
// normalized by the caller. No body or lowercase copy is retained.
func (r *PulseRead) MatchSearch(ctx context.Context, entry *PulseFeedEntry, search string) (bool, error) {
	if r.Snapshot == nil {
		return false, errMetadataLogicalClosed
	}
	if r.source == nil {
		return search == "" || strings.Contains(entry.Search, search), nil
	}
	if r.search == nil || r.search.nodes[entry] == nil {
		return false, ErrMetadataRecordQuery
	}
	if search == "" {
		return true, ctx.Err()
	}
	if len(search) > (metadataWorkBytes()-64<<10)/16 {
		return false, ErrMetadataWorkBudget
	}
	release, err := r.reserve(ctx, uint64(64<<10+len(search)*16))
	if err != nil {
		return false, err
	}
	defer release()
	// KMP retains only the query, so even a match straddling field or UTF-8
	// reader boundaries does not require retaining any source text.
	prefix := make([]int, len(search))
	for i, j := 1, 0; i < len(search); i++ {
		for j > 0 && search[i] != search[j] {
			j = prefix[j-1]
		}
		if search[i] == search[j] {
			j++
		}
		prefix[i] = j
	}
	position := 0
	accept := func(value byte) bool {
		for position > 0 && value != search[position] {
			position = prefix[position-1]
		}
		if value == search[position] {
			position++
		}
		return position == len(search)
	}
	consume := func(reader io.RuneReader) error {
		var encoded [utf8.UTFMax]byte
		for {
			value, _, err := reader.ReadRune()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			size := utf8.EncodeRune(encoded[:], unicode.ToLower(value))
			for _, value := range encoded[:size] {
				if accept(value) {
					return nil
				}
			}
		}
	}
	update := *r.search.nodes[entry]
	var author *pulseAuthor
	for index, name := range []string{"Body", "DisplayName", "Name"} {
		if index > 0 && accept('\n') {
			return true, nil
		}
		if index == 1 {
			if update, err = legacyMetadataRecordField(ctx, update, "User"); err != nil {
				return false, err
			}
			if author, err = r.author(ctx, entry.AuthorID); err != nil {
				return false, err
			}
			if author != nil {
				deleted, err := legacyMetadataRecordField(ctx, update, "Deleted")
				if err != nil {
					return false, err
				}
				if flag, err := deleted.WireValue(ctx, int(deleted.cost)); err != nil {
					return false, err
				} else if flag.Bool() {
					author = nil
				}
			}
		}
		if author != nil {
			err = consume(strings.NewReader([2]string{author.DisplayName, author.Name}[index-1]))
		} else {
			node, fieldErr := legacyMetadataRecordField(ctx, update, name)
			if fieldErr != nil {
				return false, fieldErr
			}
			err = node.StreamBytes(ctx, func(input io.Reader) error { return consume(bufio.NewReaderSize(input, 32<<10)) })
		}
		if err != nil || position == len(search) {
			return position == len(search), err
		}
	}
	return false, nil
}

type pulseAuthor struct {
	Name, DisplayName, AvatarURL string
	Deleted                      bool
	refs                         int
	release                      func()
}

func (a *pulseAuthor) drop() {
	a.refs--
	if a.refs == 0 {
		a.release()
	}
}

func (r *PulseRead) clearAuthors() {
	for _, author := range r.authors {
		author.drop()
	}
	clear(r.authors)
}

func (r *PulseRead) author(ctx context.Context, id string) (*pulseAuthor, error) {
	if cached := r.authors[id]; cached != nil || id == "" {
		return cached, nil
	}
	if r.authors == nil {
		if users := r.field("users"); users.source != nil {
			if index, ok := users.source.userIndex(users); ok && index.complete {
				r.authorIndex = index.users
			} else {
				// One pass per read. Keep only the last frame for each ID and
				// charge it independently of temporary update projections.
				work := &ResourceRead{store: r.store}
				local := map[string][]metadataLogicalIndexed{}
				err := users.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
					defer r.releaseSince(len(r.releases))
					var user domain.User
					if err := r.project(ctx, node, reflect.ValueOf(&user).Elem(), []string{"ID"}); err != nil {
						return err
					}
					if err := work.reserve(ctx, uint64(len(user.ID))+512); err != nil {
						return err
					}
					node.window = nil
					local[user.ID] = []metadataLogicalIndexed{{node: node}}
					return nil
				})
				if err != nil {
					work.Close()
					return nil, err
				}
				r.authorIndex, r.authorWork = local, work
			}
		}
		r.authors = make(map[string]*pulseAuthor)
	}
	rows := r.authorIndex[id]
	if len(rows) == 0 {
		return nil, nil
	}
	if len(r.authors) == 256 {
		r.clearAuthors()
	}
	if r.onAuthor != nil {
		r.onAuthor()
	}
	// WireValue copies strings out of the frame. Only the projection survives.
	defer r.releaseSince(len(r.releases))
	user := &pulseAuthor{}
	if err := r.project(ctx, rows[len(rows)-1].node, reflect.ValueOf(user).Elem(), []string{"Name", "DisplayName", "AvatarURL", "Deleted"}); err != nil {
		return nil, err
	}
	if user.Deleted {
		erased := domain.DeletedUserIdentity(id)
		user.Name, user.DisplayName, user.AvatarURL = erased.Name, erased.DisplayName, erased.AvatarURL
	}
	// Charge the profile, key and map/lease overhead independently of temporary decodes.
	cost := int(decodedValueBytes(reflect.ValueOf(user))) + len(id) + 128
	if _, release, err := r.store.tryMetadataWork(ctx, cost, true); err == nil {
		user.release, user.refs = release, 1
		r.authors[id] = user
	}
	return user, nil
}

func (r *PulseRead) updateAuthors(ctx context.Context, update reflect.Value, lease int) error {
	var profiles []*pulseAuthor
	refresh := func(user *domain.User) error {
		if user.Deleted {
			return nil
		}
		current, err := r.author(ctx, user.ID)
		if err != nil || current == nil {
			return err
		}
		if current.Deleted {
			*user = domain.DeletedUserIdentity(user.ID)
		} else {
			// The cache and the update share the projected strings. Keep
			// their charge through the update's own decode or output lease.
			if current.release == nil {
				current.release, err = r.reserve(ctx, uint64(decodedValueBytes(reflect.ValueOf(current))))
				if err != nil {
					return err
				}
			}
			if profiles == nil {
				release := r.releases[lease]
				r.releases[lease] = func() {
					for _, profile := range profiles {
						profile.drop()
					}
					release()
				}
			}
			current.refs++
			profiles = append(profiles, current)
			user.Name, user.DisplayName, user.AvatarURL = current.Name, current.DisplayName, current.AvatarURL
		}
		return nil
	}
	if err := refresh(update.FieldByName("User").Addr().Interface().(*domain.User)); err != nil {
		return err
	}
	comments := update.FieldByName("Comments").Interface().([]domain.Comment)
	for i := range comments {
		if err := refresh(&comments[i].User); err != nil {
			return err
		}
	}
	return nil
}

// LoadUpdates adds complete updates in installed slice order. nil ids loads the
// complete history; a nonnil empty ids slice loads nothing. No summaries replace
// large details: exceeding admission returns an explicit error.
func (r *PulseRead) LoadUpdates(ctx context.Context, kind, sourceID string, ids []string) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if r.source == nil {
		return nil
	}
	if kind != "project" && kind != "initiative" {
		return ErrMetadataRecordQuery
	}
	load := func(node metadataLogicalNode) error {
		return node.Children(ctx, func(_ reflect.Value, update metadataLogicalNode) error {
			wanted := ids == nil
			if !wanted {
				if err := update.Children(ctx, func(key reflect.Value, value metadataLogicalNode) error {
					if key.String() == "ID" {
						for _, id := range ids {
							match, err := value.StringEqual(ctx, id)
							if err != nil {
								return err
							}
							wanted = wanted || match
						}
					}
					return nil
				}); err != nil {
					return err
				}
			}
			if !wanted {
				return nil
			}
			value, err := r.value(ctx, update)
			if err != nil {
				return err
			}
			if kind == "project" {
				if r.Snapshot.ProjectUpdates == nil {
					r.Snapshot.ProjectUpdates = map[string][]domain.ProjectUpdate{}
				}
				r.Snapshot.ProjectUpdates[sourceID] = append(r.Snapshot.ProjectUpdates[sourceID], value.Interface().(domain.ProjectUpdate))
			} else {
				if r.Snapshot.InitiativeUpdates == nil {
					r.Snapshot.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
				}
				r.Snapshot.InitiativeUpdates[sourceID] = append(r.Snapshot.InitiativeUpdates[sourceID], value.Interface().(domain.InitiativeUpdate))
			}
			return nil
		})
	}
	if r.search != nil && r.search.sources[kind+":"+sourceID].source != nil {
		return load(r.search.sources[kind+":"+sourceID])
	}
	return r.field(kind+"Updates").MapEntries(ctx, func(key, node metadataLogicalNode) error {
		match, err := key.StringEqual(ctx, sourceID)
		if err != nil || !match {
			return err
		}
		return load(node)
	})
}

// VisitUpdates lends one complete installed update at a time. The visitor must
// finish encoding/processing it before returning and must not retain its value.
// The pinned generation survives the whole traversal, but decoded bodies do not.
func (r *PulseRead) VisitUpdates(ctx context.Context, kind, sourceID string, visit func(any) error) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if visit == nil || kind != "project" && kind != "initiative" {
		return ErrMetadataRecordQuery
	}
	if r.source == nil {
		if kind == "project" {
			for _, update := range r.Snapshot.ProjectUpdates[sourceID] {
				if err := visit(update); err != nil {
					return err
				}
			}
		} else {
			for _, update := range r.Snapshot.InitiativeUpdates[sourceID] {
				if err := visit(update); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return r.field(kind+"Updates").MapEntries(ctx, func(key, updates metadataLogicalNode) error {
		match, err := key.StringEqual(ctx, sourceID)
		if err != nil || !match {
			return err
		}
		return updates.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
			defer r.releaseSince(len(r.releases))
			value, err := r.value(ctx, node)
			if err != nil {
				return err
			}
			return visit(value.Interface())
		})
	})
}

// LoadUpdatePage selects a native slice window without decoding other details.
// total counts the entire installed source, including duplicate update IDs.
// The caller binds any public cursor to the owning installed generation.
func (r *PulseRead) LoadUpdatePage(ctx context.Context, kind, sourceID string, offset, limit int) (total int, err error) {
	if r.Snapshot == nil {
		return 0, errMetadataLogicalClosed
	}
	if offset < 0 || limit < 1 || limit > 100 || kind != "project" && kind != "initiative" {
		return 0, ErrMetadataRecordQuery
	}
	if r.source == nil {
		if kind == "project" {
			updates := r.Snapshot.ProjectUpdates[sourceID]
			total = len(updates)
			if total > 0 {
				start := min(offset, total)
				r.Snapshot.ProjectUpdates = maps.Clone(r.Snapshot.ProjectUpdates)
				r.Snapshot.ProjectUpdates[sourceID] = slices.Clone(updates[start : start+min(limit, total-start)])
			}
			return total, nil
		}
		updates := r.Snapshot.InitiativeUpdates[sourceID]
		total = len(updates)
		if total > 0 {
			start := min(offset, total)
			r.Snapshot.InitiativeUpdates = maps.Clone(r.Snapshot.InitiativeUpdates)
			r.Snapshot.InitiativeUpdates[sourceID] = slices.Clone(updates[start : start+min(limit, total-start)])
		}
		return total, nil
	}
	err = r.field(kind+"Updates").MapEntries(ctx, func(key, updates metadataLogicalNode) error {
		match, err := key.StringEqual(ctx, sourceID)
		if err != nil || !match {
			return err
		}
		return updates.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
			current := total
			total++
			if current < offset || current-offset >= limit {
				return nil
			}
			value, err := r.value(ctx, node)
			if err != nil {
				return err
			}
			if kind == "project" {
				if r.Snapshot.ProjectUpdates == nil {
					r.Snapshot.ProjectUpdates = map[string][]domain.ProjectUpdate{}
				}
				r.Snapshot.ProjectUpdates[sourceID] = append(r.Snapshot.ProjectUpdates[sourceID], value.Interface().(domain.ProjectUpdate))
			} else {
				if r.Snapshot.InitiativeUpdates == nil {
					r.Snapshot.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
				}
				r.Snapshot.InitiativeUpdates[sourceID] = append(r.Snapshot.InitiativeUpdates[sourceID], value.Interface().(domain.InitiativeUpdate))
			}
			return nil
		})
	})
	return total, err
}

// LoadProjectHeader adds the ID and team IDs of the first installed project
// whose ID matches, which is the record a lookup over the source snapshot's
// projects finds. It reads no other project and stops at the match; a missing
// project adds nothing. Off mode's snapshot already holds the project.
func (r *PulseRead) LoadProjectHeader(ctx context.Context, id string) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if r.source == nil {
		return nil
	}
	err := r.field("projects").Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		match, err := pulseRecordIDEqual(ctx, node, id)
		if err != nil || !match {
			return err
		}
		var project domain.Project
		if err := r.project(ctx, node, reflect.ValueOf(&project).Elem(), []string{"ID", "TeamIDs"}); err != nil {
			return err
		}
		r.Snapshot.Projects = append(r.Snapshot.Projects, project)
		return errPulseFieldsRead
	})
	if errors.Is(err, errPulseFieldsRead) {
		return nil
	}
	return err
}

// VisitUpdateBodies visits a source's updates in installed order without their
// snapshots: no update listing returns a snapshot, and it is often the largest
// part of an update. want, when not nil, selects installed positions; other
// updates are skipped without being decoded. With lend, an update's work is
// released when its visit returns and the visitor must not retain the value,
// as with VisitUpdates; otherwise the read holds it until Close.
func (r *PulseRead) VisitUpdateBodies(ctx context.Context, kind, sourceID string, want func(int) bool, lend bool, visit func(int, any) error) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if visit == nil || kind != "project" && kind != "initiative" {
		return ErrMetadataRecordQuery
	}
	if r.source == nil {
		if kind == "project" {
			for index, update := range r.Snapshot.ProjectUpdates[sourceID] {
				if want == nil || want(index) {
					update.Snapshot = nil
					if err := visit(index, update); err != nil {
						return err
					}
				}
			}
		} else {
			for index, update := range r.Snapshot.InitiativeUpdates[sourceID] {
				if want == nil || want(index) {
					update.Snapshot = nil
					if err := visit(index, update); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return r.field(kind+"Updates").MapEntries(ctx, func(key, updates metadataLogicalNode) error {
		match, err := key.StringEqual(ctx, sourceID)
		if err != nil || !match {
			return err
		}
		index := 0
		return updates.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
			current := index
			index++
			if want != nil && !want(current) {
				return nil
			}
			start := len(r.releases)
			if lend {
				defer r.releaseSince(start)
			}
			value := reflect.New(node.typ).Elem()
			if err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
				if key.String() == "Snapshot" {
					return nil
				}
				field, err := r.value(ctx, child)
				if err == nil {
					value.FieldByName(key.String()).Set(field)
				}
				return err
			}); err != nil {
				return err
			}
			if err := r.updateAuthors(ctx, value, start); err != nil {
				return err
			}
			if !lend {
				// The visitor keeps the update until Close. Hold its measured
				// size from here on, not the decode estimate of its fields
				// (eight times each field's frame cost): a listing holds every
				// update of its source.
				keep, err := r.reserve(ctx, pulseRetainedUpdateBytes(value))
				if err != nil {
					return err
				}
				r.releaseSince(start)
				r.releases = append(r.releases, keep)
			}
			return visit(current, value.Interface())
		})
	})
}

// pulseRetainedUpdateBytes is what a visited update keeps: its value, the
// copy a listing appends (with room for the slice to grow), and the heap its
// fields reference.
func pulseRetainedUpdateBytes(value reflect.Value) uint64 {
	return uint64(value.Type().Size())*3 + uint64(decodedValueBytes(value)) + 256
}

// LoadSource replaces matching compact rule records with the complete installed
// aggregate for a legacy realtime payload. Duplicates preserve installed order.
func (r *PulseRead) LoadSource(ctx context.Context, kind, id string) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if r.source == nil {
		return nil
	}
	if kind != "project" && kind != "initiative" {
		return ErrMetadataRecordQuery
	}
	index := 0
	return r.field(kind+"s").Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		current := index
		index++
		match, err := pulseRecordIDEqual(ctx, node, id)
		if err != nil || !match {
			return err
		}
		value, err := r.value(ctx, node)
		if err == nil {
			if kind == "project" {
				r.Snapshot.Projects[current] = value.Interface().(domain.Project)
			} else {
				r.Snapshot.Initiatives[current] = value.Interface().(domain.Initiative)
			}
		}
		return err
	})
}

// pulseRecordIDEqual compares a project's or initiative's ID field, reading no
// other field.
func pulseRecordIDEqual(ctx context.Context, node metadataLogicalNode, id string) (bool, error) {
	match := false
	err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if key.String() != "ID" {
			return nil
		}
		var err error
		if match, err = child.StringEqual(ctx, id); err != nil {
			return err
		}
		return errPulseFieldsRead
	})
	if errors.Is(err, errPulseFieldsRead) {
		err = nil
	}
	return match, err
}

// BeginPulseSourceRead opens the installed source for one realtime event
// source without selecting the workspace-wide pulse snapshot: the caller loads
// only what the event needs (LoadSourceRoot, or LoadSourceLinks and
// LoadSource). Off mode returns the literal PulseSources read, which already
// holds every record those loads would add.
func (s *SQLiteStore) BeginPulseSourceRead(ctx context.Context, workspace string) (*PulseRead, bool, error) {
	return s.beginPulseRead(ctx, workspace, false, pulseReadNothing)
}

// MatchesEventMetadata checks this read's retained image, even if an
// install has replaced the workspace source since the read began.
func (r *PulseRead) MatchesEventMetadata(version EventSourceVersion) bool {
	if r.source == nil || r.source.behind.Load() {
		return false
	}
	stamp := r.source.Stamp()
	return stamp.workspaceID == version.WorkspaceID && stamp.revision >= 0 && stamp.revision == version.Metadata
}

// LoadSourceRoot adds the complete installed project or initiative whose ID
// matches; with duplicate IDs the last one, which is the one a rule index
// keyed by ID keeps. A missing record adds nothing.
func (r *PulseRead) LoadSourceRoot(ctx context.Context, kind, id string) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if r.source == nil {
		return nil
	}
	if kind != "project" && kind != "initiative" {
		return ErrMetadataRecordQuery
	}
	field := r.field(kind + "s")
	var value reflect.Value
	visit := func(node metadataLogicalNode) error {
		match, err := pulseRecordIDEqual(ctx, node, id)
		if err != nil || !match {
			return err
		}
		value, err = r.value(ctx, node)
		return err
	}
	var err error
	if kind == "project" && !field.generic && !field.blocked && !field.unavailable && field.documentProjectIndex() != nil {
		// Only use the exact-ID ordinals of this retained frame. Slugs
		// cannot select an event root. Preserve the last duplicate.
		err = field.visitProjectIDs(ctx, map[string]bool{id: true}, func(_ int, node metadataLogicalNode) error {
			return visit(node)
		})
	} else {
		err = field.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
			return visit(node)
		})
	}
	if err != nil || !value.IsValid() {
		return err
	}
	if kind == "project" {
		r.Snapshot.Projects = append(r.Snapshot.Projects, value.Interface().(domain.Project))
	} else {
		r.Snapshot.Initiatives = append(r.Snapshot.Initiatives, value.Interface().(domain.Initiative))
	}
	return nil
}

var pulseLinkProjectFields = []string{"ID", "Initiatives"}
var pulseLinkInitiativeFields = strings.Fields("ID LeadTeamID ContributingTeamIDs ParentInitiativeIDs ProjectIDs")

// LoadSourceLinks selects the project/initiative link graph in installed order:
// initiative relations, project IDs and initiatives, and initiative IDs, teams,
// parents and projects. It is what the realtime rule index derives
// initiative parents and projects from; no other field is read.
func (r *PulseRead) LoadSourceLinks(ctx context.Context) error {
	if r.Snapshot == nil {
		return errMetadataLogicalClosed
	}
	if r.source == nil {
		return nil
	}
	value, err := r.value(ctx, r.field("initiativeRelations"))
	if err != nil {
		return err
	}
	reflect.ValueOf(&r.Snapshot.InitiativeRelations).Elem().Set(value)
	return r.sourceHeaders(ctx, pulseLinkProjectFields, pulseLinkInitiativeFields, "", "projects", "initiatives")
}

func (r *PulseRead) findComment(ctx context.Context, node metadataLogicalNode, id string, result *[]domain.Comment) error {
	comments, err := issueHotField(ctx, node, "Comments")
	if err != nil || comments.typ == nil {
		return err
	}
	return comments.Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
		if match, err := pulseRecordIDEqual(ctx, item, id); err != nil || !match {
			return err
		}
		var comment domain.Comment
		if err := r.project(ctx, item, reflect.ValueOf(&comment).Elem(), []string{"ID", "User"}); err != nil {
			return err
		}
		*result = append(*result, comment)
		return errPulseFieldsRead
	})
}

// LoadCommentTargets reads only update identities, the requested comment
// and the initiative fields used to resolve names and check access.
func (r *PulseRead) LoadCommentTargets(ctx context.Context, updateID, commentID string) error {
	if r.source == nil {
		return nil
	}
	if updateID != "" || commentID != "" {
		for _, kind := range []string{"project", "initiative"} {
			err := r.field(kind+"Updates").MapEntries(ctx, func(key, items metadataLogicalNode) error {
				return items.Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
					var comments []domain.Comment
					if commentID != "" {
						if err := r.findComment(ctx, item, commentID, &comments); !errors.Is(err, errPulseFieldsRead) {
							return err
						}
					} else if match, err := pulseRecordIDEqual(ctx, item, updateID); err != nil || !match {
						return err
					}
					parent, err := r.value(ctx, key)
					if err != nil {
						return err
					}
					var header struct{ ID string }
					if err := r.project(ctx, item, reflect.ValueOf(&header).Elem(), []string{"ID"}); err != nil {
						return err
					}
					if kind == "project" {
						r.Snapshot.ProjectUpdates = map[string][]domain.ProjectUpdate{parent.String(): {{ID: header.ID, Comments: comments}}}
					} else {
						r.Snapshot.InitiativeUpdates = map[string][]domain.InitiativeUpdate{parent.String(): {{ID: header.ID, Comments: comments}}}
					}
					return errPulseFieldsRead
				})
			})
			if errors.Is(err, errPulseFieldsRead) {
				if kind == "project" {
					return nil
				}
				commentID = ""
				break
			}
			if err != nil {
				return err
			}
		}
	}
	return r.sourceHeaders(ctx, nil, strings.Fields("ID Name SlugID PreviousSlugIDs LeadTeamID ContributingTeamIDs ProjectIDs"), commentID, "initiatives")
}
