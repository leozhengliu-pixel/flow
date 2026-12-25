package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
)

const (
	applicationAccessMaxWork = 64 << 20
	applicationAccessWebhook = "webhook-reconcile"

	// ApplicationAccessTeams is the projection of a caller that uses only
	// whether the application is active and which teams it may read.
	ApplicationAccessTeams = "teams"
)

// ApplicationAccessRead owns the installation and every value shared with User.
// Keep it open while derived credentials, actors or response values are in use.
type ApplicationAccessRead struct {
	Installation domain.ApplicationInstallation
	User         domain.User
	store        *SQLiteStore
	work         MemberDirectoryRead
	once         sync.Once
}

func (r *ApplicationAccessRead) Close() {
	if r != nil {
		r.once.Do(func() {
			r.Installation = domain.ApplicationInstallation{}
			r.User = domain.User{}
			r.work.Close()
		})
	}
}

func (r *ApplicationAccessRead) charge(ctx context.Context, cost int64) error {
	if cost < 0 || cost > applicationAccessMaxWork {
		return ErrMetadataWorkBudget
	}
	return r.work.charge(ctx, r.store, int(cost))
}

// BeginApplicationAccessRead preserves installation JSON identities. Credential
// and request authorization use the installation's SQL snapshot for policy.
// Other consumers continue to use the installed home and global directories.
// Projections are user, delivery, teams, full. With the installed directories,
// all but teams need every workspace covered, because each can hold a
// registration that limits the application's scopes or names it.
// It borrows an enclosing read transaction so a pool-one caller never nests SQL.
func (s *SQLiteStore) BeginApplicationAccessRead(ctx context.Context, userID, projection string) (_ *ApplicationAccessRead, err error) {
	if projection != "user" && projection != "delivery" && projection != ApplicationAccessTeams && projection != "full" {
		return nil, ErrMetadataRecordQuery
	}
	r := &ApplicationAccessRead{store: s}
	if !s.BoundedMetadataEnabled() {
		r.Installation, err = s.ApplicationByUser(ctx, userID)
		r.User = r.Installation.User()
		return r, err
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	defer func() {
		if err != nil {
			r.Close()
			recordMetadataOutputError(ctx, err)
		}
	}()
	if err = r.charge(ctx, 256<<10); err != nil {
		return nil, err
	}
	snapshot, held := ctx.Value(workspaceReadKey{}).(workspaceRead)
	binding, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	if pinned && !binding.matches(s, snapshot) {
		return nil, ErrPeerSnapshotRequired
	}
	var tx *sqlTx
	if held && snapshot.database == s.db {
		if snapshot.reader == nil {
			return nil, ErrMetadataRecordQuery
		}
		tx = snapshot.reader
	} else {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
	}
	input, size, err := s.applicationInstallationInput(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	ranges, err := r.installation(ctx, input, size, projection)
	if err != nil {
		return nil, err
	}
	var found, skipped bool
	if workspaceID, live := ctx.Value(applicationPolicyKey{}).(string); pinned || live {
		if pinned && snapshot.workspace != r.Installation.WorkspaceKey {
			return nil, ErrAuthForbidden
		}
		found, err = r.snapshotPolicy(ctx, tx, workspaceID, pinned, snapshot.metadata)
	} else {
		found, skipped, err = r.installedPolicy(ctx, projection == ApplicationAccessTeams)
	}
	if err != nil {
		return nil, err
	}
	if !found && skipped {
		// The registration can be in a workspace that was skipped.
		return nil, ErrBoundedMetadataCoverage
	}
	if !found {
		for _, field := range []string{"Name", "AvatarURL"} {
			if part, ok := ranges[field]; ok {
				if err = r.stringAt(ctx, input, part, reflect.ValueOf(&r.Installation).Elem().FieldByName(field)); err != nil {
					return nil, err
				}
			}
		}
		if strings.HasPrefix(r.Installation.ClientID, "flow_client_") {
			r.Installation.Active = false
		}
	}
	r.User = r.Installation.User()
	return r, ctx.Err()
}

// Strings retain the last non-null occurrence. Selected arrays decode every
// occurrence into their previous typed slice: null elements reuse old slots.
func (r *ApplicationAccessRead) installation(ctx context.Context, input io.ReaderAt, size int64, projection string) (map[string]metadataCollectionRange, error) {
	ranges := map[string]metadataCollectionRange{}
	typ := reflect.TypeFor[domain.ApplicationInstallation]()
	target := reflect.ValueOf(&r.Installation).Elem()
	err := visitCredentialFields(ctx, input, size, typ, func(index int, part metadataCollectionRange) error {
		field := typ.Field(index)
		reader := io.NewSectionReader(input, part.offset, part.size)
		selected := projection == "full" || !slices.Contains([]string{"ID", "InstalledBy", "WebhookURL", "CreatedAt", "UpdatedAt"}, field.Name)
		if projection == "delivery" && (field.Name == "ID" || field.Name == "WebhookURL") {
			selected = true
		}
		if projection == applicationAccessWebhook {
			selected = field.Name == "WorkspaceKey" || field.Name == "ClientID" || field.Name == "UserID" || field.Name == "InstalledBy"
		}
		switch field.Type {
		case reflect.TypeFor[string]():
			null, err := VisitMetadataJSONStringChunks(ctx, reader, func([]byte) error { return nil })
			if err == nil && !null && selected {
				ranges[field.Name] = part
			}
			return err
		case reflect.TypeFor[bool]():
			if part.size > 5 {
				return ErrMetadataRecordQuery
			}
			return json.NewDecoder(reader).Decode(target.Field(index).Addr().Interface())
		case reflect.TypeFor[time.Time]():
			value, err := teamTime(ctx, reader)
			if err == nil && selected && value != nil {
				target.Field(index).Set(reflect.ValueOf(*value))
			}
			return err
		case reflect.TypeFor[[]string]():
			scanner := credentialScanner(ctx, input, part.offset, part.size)
			first, err := scanner.peek()
			if err != nil {
				return err
			}
			if first == 'n' {
				if err := scanner.literal("null"); err != nil {
					return err
				}
			} else if first == '[' {
				if err := scanner.array(func(item metadataCollectionRange) error {
					_, err := VisitMetadataJSONStringChunks(ctx, io.NewSectionReader(input, item.offset, item.size), func([]byte) error { return nil })
					return err
				}, 0); err != nil {
					return err
				}
			} else {
				return ErrMetadataRecordQuery
			}
			return nil
		default:
			return ErrBoundedMetadataCoverage
		}
	})
	if err != nil {
		return nil, err
	}
	err = visitCredentialFields(ctx, input, size, typ, func(index int, part metadataCollectionRange) error {
		field := typ.Field(index)
		if field.Type != reflect.TypeFor[[]string]() || projection == applicationAccessWebhook && field.Name != "TeamIDs" ||
			projection != "full" && field.Name == "TeamIDs" && r.Installation.AllTeams {
			return nil
		}
		if part.size > applicationAccessMaxWork/16 {
			return ErrMetadataWorkBudget
		}
		if err := r.charge(ctx, part.size*16+512); err != nil {
			return err
		}
		scanner := credentialScanner(ctx, input, part.offset, part.size)
		if first, err := scanner.peek(); err != nil {
			return err
		} else if first == '[' {
			if err := scanner.array(func(metadataCollectionRange) error { return r.charge(ctx, 128) }, 0); err != nil {
				return err
			}
		}
		return json.NewDecoder(io.NewSectionReader(input, part.offset, part.size)).Decode(target.Field(index).Addr().Interface())
	})
	if err != nil {
		return nil, err
	}
	for name, part := range ranges {
		if name != "Name" && name != "AvatarURL" {
			if err := r.stringAt(ctx, input, part, target.FieldByName(name)); err != nil {
				return nil, err
			}
		}
	}
	return ranges, nil
}

func (r *ApplicationAccessRead) stringAt(ctx context.Context, input io.ReaderAt, part metadataCollectionRange, target reflect.Value) error {
	if part.size > applicationAccessMaxWork/16 {
		return ErrMetadataWorkBudget
	}
	if err := r.charge(ctx, part.size*16+512); err != nil {
		return err
	}
	return json.NewDecoder(io.NewSectionReader(input, part.offset, part.size)).Decode(target.Addr().Interface())
}

// installedPolicy reports whether an installed registration was found and
// whether a workspace that is not covered was skipped.
func (r *ApplicationAccessRead) installedPolicy(ctx context.Context, skip bool) (found, skipped bool, err error) {
	home, sources, skipped, err := r.sources(ctx, skip)
	if err != nil {
		return false, skipped, err
	}
	defer func() {
		for _, source := range sources {
			source.Release()
		}
	}()
	if err := r.teams(ctx, home); err != nil {
		return false, skipped, err
	}
	found, err = r.global(ctx, sources)
	return found, skipped, err
}

// sources retains the installed workspaces. With skip, one that is not covered
// is left out and reported, unless it is the application's home.
func (r *ApplicationAccessRead) sources(ctx context.Context, skip bool) (home *metadataLogicalSource, sources []*metadataLogicalSource, skipped bool, err error) {
	if err := requireUnpinnedWorkspace(ctx); err != nil {
		return nil, nil, false, err
	}
	s := r.store
	s.mu.RLock()
	defer s.mu.RUnlock()
	resident := s.metadataResidency
	resident.mu.Lock()
	defer resident.mu.Unlock()
	if err := r.charge(ctx, int64(len(s.workspaces))*256); err != nil {
		return nil, nil, false, err
	}
	defer func() {
		if err != nil {
			for _, source := range sources {
				source.Release()
			}
		}
	}()
	for key := range s.workspaces {
		source := resident.logical[key]
		if source == nil {
			if skip && key != r.Installation.WorkspaceKey {
				skipped = true
				continue
			}
			return nil, sources, skipped, ErrBoundedMetadataCoverage
		}
		if err := source.Retain(); err != nil {
			return nil, sources, skipped, err
		}
		sources = append(sources, source)
		if key == r.Installation.WorkspaceKey {
			home = source
		}
	}
	return home, sources, skipped, nil
}

func applicationAccessField(source *metadataLogicalSource, field string) metadataLogicalNode {
	index, _, _ := metadataLogicalField(field)
	return source.fields[index]
}

func applicationAccessChild(ctx context.Context, record metadataLogicalNode, name string) (metadataLogicalNode, error) {
	var result metadataLogicalNode
	err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if key.String() == name {
			result = node
		}
		return nil
	})
	if err == nil && result.typ == nil {
		err = ErrBoundedMetadataCoverage
	}
	return result, err
}

func (r *ApplicationAccessRead) value(ctx context.Context, node metadataLogicalNode) (reflect.Value, error) {
	if node.cost > applicationAccessMaxWork/16 {
		return reflect.Value{}, ErrMetadataWorkBudget
	}
	if err := r.charge(ctx, int64(node.cost)*16+512); err != nil {
		return reflect.Value{}, err
	}
	return node.Value(ctx, int(node.cost))
}

func applicationTeamHeader(ctx context.Context, record metadataLogicalNode, valueOf func(metadataLogicalNode) (reflect.Value, error)) (domain.Team, error) {
	var team domain.Team
	err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		switch key.String() {
		case "ID", "Private":
			value, err := valueOf(node)
			if err != nil {
				return err
			}
			reflect.ValueOf(&team).Elem().FieldByName(key.String()).Set(value)
		case "ArchivedAt", "RetiredAt":
			return node.Children(ctx, func(_ reflect.Value, _ metadataLogicalNode) error {
				value := new(time.Time)
				reflect.ValueOf(&team).Elem().FieldByName(key.String()).Set(reflect.ValueOf(value))
				return nil
			})
		}
		return nil
	})
	return team, err
}

func applicationTeamPolicy(ctx context.Context, record metadataLogicalNode, valueOf func(metadataLogicalNode) (reflect.Value, error)) (domain.TeamSettings, error) {
	var policy domain.TeamSettings
	err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if key.String() != "ParentTeamID" && key.String() != "Access" && key.String() != "MembershipRestriction" {
			return nil
		}
		value, err := valueOf(node)
		if err == nil {
			reflect.ValueOf(&policy).Elem().FieldByName(key.String()).Set(value)
		}
		return err
	})
	return policy, err
}

// ClosedApplicationTeams lists the active teams omitted by all public teams.
// The caller releases the read after encoding the IDs.
func (s *SQLiteStore) ClosedApplicationTeams(ctx context.Context, workspace string) ([]string, func(), error) {
	closed := []string{}
	collect := func(teams []domain.Team, settings map[string]domain.TeamSettings) {
		public := domain.PublicTeams(teams, settings)
		for _, team := range teams {
			if team.RetiredAt == nil && team.ArchivedAt == nil && !public(team.ID) {
				closed = append(closed, team.ID)
			}
		}
	}
	if !s.BoundedMetadataEnabled() {
		data, found := s.WorkspaceMetadataFields(workspace, "teams", "teamSettings")
		if !found {
			return nil, func() {}, ErrBoundedMetadataCoverage
		}
		collect(data.Teams, data.TeamSettings)
		return closed, func() {}, nil
	}
	installed, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err == nil && !found {
		err = ErrBoundedMetadataCoverage
	}
	if err != nil {
		return nil, func() {}, err
	}
	defer installed.Close()
	read := &ApplicationAccessRead{store: s, Installation: domain.ApplicationInstallation{AllPublicTeams: true}}
	err = read.visitTeams(ctx, installed.source, collect)
	return closed, read.Close, err
}

func (r *ApplicationAccessRead) teams(ctx context.Context, source *metadataLogicalSource) error {
	return r.visitTeams(ctx, source, r.Installation.ResolveTeamAccess)
}

type applicationTeamVisitor func([]domain.Team, map[string]domain.TeamSettings)

func (r *ApplicationAccessRead) visitTeams(ctx context.Context, source *metadataLogicalSource, visit applicationTeamVisitor) error {
	teams := []domain.Team(nil)
	settings := map[string]domain.TeamSettings{}
	if source == nil || !r.Installation.AllTeams && !r.Installation.AllPublicTeams && len(r.Installation.TeamIDs) == 0 {
		visit(teams, settings)
		return nil
	}
	if err := r.indexedTeams(ctx, source, visit); !errors.Is(err, errDirectoryIndexFull) {
		return err
	}
	valueOf := func(node metadataLogicalNode) (reflect.Value, error) { return r.value(ctx, node) }
	err := applicationAccessField(source, "teams").Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		if !r.Installation.AllTeams && !r.Installation.AllPublicTeams {
			id, err := applicationAccessChild(ctx, record, "ID")
			if err != nil {
				return err
			}
			var selected bool
			for _, wanted := range r.Installation.TeamIDs {
				selected, err = id.StringEqual(ctx, wanted)
				if err != nil || selected {
					break
				}
			}
			if err != nil || !selected {
				return err
			}
		}
		if err := r.charge(ctx, 4096); err != nil {
			return err
		}
		team, err := applicationTeamHeader(ctx, record, valueOf)
		if err != nil {
			return err
		}
		teams = append(teams, team)
		return nil
	})
	if err != nil {
		return err
	}
	// Load only settings reachable from actual team IDs. Map keys remain framed,
	// including unrelated legal keys too large for generic Children.
	var load func(string) error
	load = func(id string) error {
		if id == "" {
			return nil
		}
		if _, found := settings[id]; found {
			return nil
		}
		if err := r.charge(ctx, int64(len(id))*16+4096); err != nil {
			return err
		}
		settings[id] = domain.TeamSettings{}
		var policy domain.TeamSettings
		err := applicationAccessField(source, "teamSettings").MapEntries(ctx, func(key, record metadataLogicalNode) error {
			equal, err := key.StringEqual(ctx, id)
			if err != nil || !equal {
				return err
			}
			policy, err = applicationTeamPolicy(ctx, record, valueOf)
			return err
		})
		if err != nil {
			return err
		}
		settings[id] = policy
		return load(policy.ParentTeamID)
	}
	if r.Installation.AllPublicTeams && !r.Installation.AllTeams {
		for _, team := range teams {
			if err := load(team.ID); err != nil {
				return err
			}
		}
	}
	visit(teams, settings)
	return nil
}

func (r *ApplicationAccessRead) global(ctx context.Context, sources []*metadataLogicalSource) (bool, error) {
	return r.registrationScopes(ctx, sources, true)
}

func (r *ApplicationAccessRead) registrationScopes(ctx context.Context, sources []*metadataLogicalSource, display bool) (bool, error) {
	found := false
	var name, logo metadataLogicalNode
	for _, source := range sources {
		err := visitApplicationRegistrations(ctx, applicationAccessField(source, "oauthApplications"), r.Installation.ClientID, func(record metadataLogicalNode) error {
			var err error
			found = true
			name, err = applicationAccessChild(ctx, record, "Name")
			if err != nil {
				return err
			}
			logo, err = applicationAccessChild(ctx, record, "LogoURL")
			if err != nil {
				return err
			}
			allowed, err := applicationAccessChild(ctx, record, "Scopes")
			if err != nil {
				return err
			}
			// Clone on every match, as the original resolver does, including
			// non-nil empty slices after deleting the final allowed scope.
			if err := r.charge(ctx, int64(len(r.Installation.Scopes))*128+512); err != nil {
				return err
			}
			scopes := slices.Clone(r.Installation.Scopes)
			var matchErr error
			r.Installation.Scopes = slices.DeleteFunc(scopes, func(scope string) bool {
				contains := false
				matchErr = errors.Join(matchErr, allowed.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
					equal, err := node.StringEqual(ctx, scope)
					contains = contains || equal
					return err
				}))
				return !contains
			})
			return matchErr
		})
		if err != nil {
			return false, err
		}
	}
	if found && display {
		value, err := r.value(ctx, name)
		if err != nil {
			return false, err
		}
		r.Installation.Name = value.String()
		value, err = r.value(ctx, logo)
		if err != nil {
			return false, err
		}
		r.Installation.AvatarURL = value.String()
	}
	return found, nil
}

// ApplicationListRead owns the ordered, complete installation output.
type ApplicationListRead struct {
	Applications []domain.ApplicationInstallation
	reads        []*ApplicationAccessRead
	work         MemberDirectoryRead
	once         sync.Once
}

func (r *ApplicationListRead) Close() {
	if r != nil {
		r.once.Do(func() {
			r.Applications = nil
			for _, read := range r.reads {
				read.Close()
			}
			r.reads = nil
			r.work.Close()
		})
	}
}

func (s *SQLiteStore) BeginApplicationListRead(ctx context.Context, workspace string) (*ApplicationListRead, error) {
	if !s.BoundedMetadataEnabled() {
		items, err := s.ListApplications(ctx, workspace)
		return &ApplicationListRead{Applications: items}, err
	}
	return s.beginApplicationListRead(ctx, workspace, nil)
}

func (s *SQLiteStore) beginApplicationListRead(ctx context.Context, workspace string, webhookClient func(string) bool) (_ *ApplicationListRead, err error) {
	r := &ApplicationListRead{}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	defer func() {
		if err != nil {
			r.Close()
			recordMetadataOutputError(ctx, err)
		}
	}()
	var tx *sqlTx
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db {
		if snapshot.reader == nil {
			return nil, ErrMetadataRecordQuery
		}
		tx = snapshot.reader
	} else {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, reader: tx})
	}
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace})
	var count, bytes int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM("+s.attachmentBytes("user_id")+"),0) FROM application_installations WHERE workspace_key=?"+filter, args...).Scan(&count, &bytes); err != nil {
		return nil, err
	}
	if count < 0 || bytes < 0 || count > applicationAccessMaxWork/4096 || bytes > (applicationAccessMaxWork-count*4096)/16 {
		return nil, ErrMetadataWorkBudget
	}
	if err := r.work.charge(ctx, s, int(count*4096+bytes*16)+64<<10); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT user_id FROM application_installations WHERE workspace_key=?"+filter+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, int(count))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	r.Applications = make([]domain.ApplicationInstallation, 0, len(ids))
	for _, id := range ids {
		var read *ApplicationAccessRead
		var err error
		if webhookClient == nil {
			read, err = s.BeginApplicationAccessRead(ctx, id, "full")
		} else {
			read, err = s.readApplicationWebhookInstallation(ctx, tx, id, webhookClient)
		}
		if err != nil {
			return nil, err
		}
		if read == nil {
			continue
		}
		r.reads = append(r.reads, read)
		r.Applications = append(r.Applications, read.Installation)
	}
	return r, ctx.Err()
}
