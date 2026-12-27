package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"time"

	"flow/api/internal/domain"
)

const (
	taskIssueBatchRows  = 50
	taskIssueBatchBytes = 256 << 10
	taskIssueChunkBytes = 32 << 10
)

// ApplicationTaskContextRequest names the non-issue task's rendering inputs.
// MetadataOnly preserves the paged accessor's native actors and zero counts.
type ApplicationTaskContextRequest struct {
	ResourceType, ResourceID, TeamID string
	ActorIDs                         []string
	MetadataOnly                     bool
	NeedProjectIssueCount            bool
}

// ApplicationTaskContextRead owns policy, rendering inputs and the selected
// resource. Data is incomplete and must not be used as a mutation preimage.
type ApplicationTaskContextRead struct {
	Data              domain.Bootstrap
	ProjectIssueCount int
	owner             *ResourceRead
	actors            []any
}

func (r *ApplicationTaskContextRead) Close() {
	if r != nil {
		r.Data = domain.Bootstrap{}
		r.owner.Close()
	}
}

func (r *ApplicationTaskContextRead) TransferOutput(ctx context.Context) error {
	if r == nil || !registerMetadataOutputClose(ctx, r.Close) {
		r.Close()
		return recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
	}
	return nil
}

// BeginApplicationTaskContextRead retains the literal installed source used by
// BootstrapForUser, rather than substituting paged detail's canonical fallback.
// Empty userID is the trusted development accessor, not an authorization grant.
func (s *SQLiteStore) BeginApplicationTaskContextRead(ctx context.Context, workspace, userID string, key *domain.APIKey, request ApplicationTaskContextRequest) (_ *ApplicationTaskContextRead, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	if request.ResourceType != "document" && request.ResourceType != "project" && request.ResourceType != "codingEnvironment" {
		return nil, ErrMetadataRecordQuery
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	installed, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		if err == nil {
			err = ErrAuthForbidden
		}
		return nil, err
	}
	defer installed.Close()
	source, err := installed.retainSource(ctx, installed.workspace)
	if err != nil {
		return nil, err
	}
	read := &ApplicationTaskContextRead{owner: &ResourceRead{store: s, source: source}}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err = read.owner.reserve(ctx, 2<<20); err != nil {
		return nil, err
	}
	if request.MetadataOnly && userID != "" {
		if caller, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && caller.database == s.db && caller.workspace == installed.workspace {
			if caller.metadata.Workspace.ID == "" {
				return nil, ErrAuthForbidden
			}
			selected, captureErr := read.callerSource(ctx, caller.metadata, userID, request)
			if captureErr != nil {
				return nil, captureErr
			}
			read.owner.source.Release()
			read.owner.source = selected
			source = selected
		}
	}
	ctx = read.owner.metadataOutputContext(ctx)
	count := request.NeedProjectIssueCount && request.ResourceType == "project" && !request.MetadataOnly
	var access AccessContext
	if count {
		access, err = read.projectCountAccess(ctx, installed.workspace, userID, key, request.ResourceID)
	} else if userID != "" {
		access, err = s.ResolveAccess(ctx, installed.workspace, userID, key)
	}
	if err != nil {
		return nil, err
	}
	if err = read.native(ctx, userID, request); err != nil {
		return nil, err
	}
	if userID != "" {
		if err = s.validateMetadataLogicalOrigin(ctx, metadataLogicalOrigin{workspace: installed.workspace, stamp: source.Stamp()}, access.WorkspaceID); err != nil {
			return nil, err
		}
	}
	if !request.MetadataOnly {
		refreshDisplayReferences(&read.Data)
	}
	if userID != "" {
		if len(read.actors) != 0 {
			ctx = context.WithValue(ctx, taskDirectoryKey{}, read.actors)
		}
		document := &DocumentRead{Data: read.Data, owner: read.owner}
		if err = document.documentProjectionWork(ctx, access.WorkspaceID, userID); err != nil {
			return nil, err
		}
		var ok bool
		read.Data, ok, err = s.projectBootstrapForUser(ctx, read.Data, userID)
		if err != nil || !ok {
			if err == nil {
				err = ErrAuthForbidden
			}
			return nil, err
		}
	} else {
		read.Data.ViewerRole = "admin"
	}
	if count {
		for i := range read.Data.Projects {
			if read.Data.Projects[i].ID == request.ResourceID {
				read.Data.Projects[i].IssueCount = read.ProjectIssueCount
			}
		}
	}
	read.Data.Issues = nil
	if userID != "" {
		if err = s.ValidateAccess(ctx, access); err != nil {
			// A changed epoch invalidates this read. Resolve the task's access again on the next attempt.
			if (request.ResourceType == "document" || request.ResourceType == "project") && errors.Is(err, ErrAuthForbidden) {
				return nil, errors.Join(err, ErrResourceAccessChanged)
			}
			return nil, err
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return read, nil
}

func (r *ApplicationTaskContextRead) callerSource(ctx context.Context, data domain.Bootstrap, userID string, request ApplicationTaskContextRequest) (*metadataLogicalSource, error) {
	candidate := domain.Bootstrap{
		Workspace: data.Workspace, Viewer: data.Viewer, WorkspaceSettings: taskContextWorkspaceSettings(data.WorkspaceSettings),
		TeamSettings: map[string]domain.TeamSettings{}, InitiativeRelations: data.InitiativeRelations, Favorites: data.Favorites,
	}
	if settings, ok := data.UserSettings[userID]; ok {
		candidate.UserSettings = map[string]domain.UserSettings{userID: {AgentInstructions: settings.AgentInstructions}}
	}
	for _, team := range data.Teams {
		if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.Team]().Size())*2+2048); err != nil {
			return nil, err
		}
		candidate.Teams = append(candidate.Teams, domain.Team{ID: team.ID, Name: team.Name, Key: team.Key, ExternalSource: team.ExternalSource, Private: team.Private, ArchivedAt: team.ArchivedAt, RetiredAt: team.RetiredAt})
	}
	for id, policy := range data.TeamSettings {
		if err := r.owner.reserve(ctx, uint64(len(id))*8+4096); err != nil {
			return nil, err
		}
		candidate.TeamSettings[id] = domain.TeamSettings{ParentTeamID: policy.ParentTeamID, Access: policy.Access, MembershipRestriction: policy.MembershipRestriction}
	}
	seen := map[string]bool{}
	for id := request.TeamID; id != "" && !seen[id] && len(seen) < 16; id = data.TeamSettings[id].ParentTeamID {
		seen[id] = true
		policy := candidate.TeamSettings[id]
		policy.AgentGuidance = data.TeamSettings[id].AgentGuidance
		candidate.TeamSettings[id] = policy
	}
	for _, item := range data.Projects {
		if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.Project]().Size())*2+2048); err != nil {
			return nil, err
		}
		project := domain.Project{ID: item.ID, TeamIDs: item.TeamIDs}
		if request.ResourceType == "project" && item.ID == request.ResourceID {
			project = item
		}
		candidate.Projects = append(candidate.Projects, project)
	}
	for _, item := range data.Initiatives {
		if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.Initiative]().Size())*2+2048); err != nil {
			return nil, err
		}
		candidate.Initiatives = append(candidate.Initiatives, domain.Initiative{ID: item.ID, LeadTeamID: item.LeadTeamID, ContributingTeamIDs: item.ContributingTeamIDs, ProjectIDs: item.ProjectIDs})
	}
	if request.ResourceType == "document" {
		for _, item := range data.Documents {
			if documentReadRank(item, DocumentReadRequest{Ref: request.ResourceID}) == 0 {
				continue
			}
			if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.Document]().Size())*2+2048); err != nil {
				return nil, err
			}
			candidate.Documents = append(candidate.Documents, item)
		}
	}
	for _, label := range data.Labels {
		if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.IssueLabel]().Size())*2+2048); err != nil {
			return nil, err
		}
		candidate.Labels = append(candidate.Labels, domain.IssueLabel{ID: label.ID, Scope: label.Scope})
	}
	return captureMetadataLogicalSource(ctx, candidate, copyStamp{workspaceID: data.Workspace.ID, revision: -1})
}

func (r *ApplicationTaskContextRead) native(ctx context.Context, userID string, request ApplicationTaskContextRequest) error {
	for _, field := range []string{"workspace", "viewer"} {
		index, _, _ := metadataLogicalField(field)
		value, err := r.owner.node(ctx, r.owner.source.fields[index], true)
		if err != nil {
			return err
		}
		reflect.ValueOf(&r.Data).Elem().Field(index).Set(value)
	}
	settingsIndex, _, _ := metadataLogicalField("workspaceSettings")
	settingsNode := r.owner.source.fields[settingsIndex]
	settingsValue, err := r.owner.projectNode(ctx, settingsNode, "AgentInstructions", "FeatureFlags", "HIPAACompliance", "PreventGuestAgents", "AgentWebAccess", "AgentWebSearchDisabled")
	if err != nil {
		return err
	}
	r.Data.WorkspaceSettings = settingsValue.Interface().(domain.WorkspaceSettings)
	if err := settingsNode.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if key.String() != "FeatureSettings" {
			return nil
		}
		value, err := r.owner.projectNode(ctx, node, "ProjectUpdateGuidance", "InitiativeUpdateGuidance")
		if err == nil {
			r.Data.WorkspaceSettings.FeatureSettings = value.Interface().(domain.FeatureSettings)
		}
		return err
	}); err != nil {
		return err
	}
	if userID == "" {
		userID = r.Data.Viewer.ID
	}
	r.Data.TeamSettings = map[string]domain.TeamSettings{}
	for _, collection := range []struct {
		name   string
		fields []string
	}{
		{"teams", []string{"ID", "Name", "Key", "ExternalSource", "Private", "ArchivedAt", "RetiredAt"}},
		{"projects", []string{"ID", "TeamIDs"}},
		{"initiatives", []string{"ID", "LeadTeamID", "ContributingTeamIDs", "ProjectIDs"}},
		{"initiativeRelations", nil},
		{"labels", []string{"ID", "Scope"}},
	} {
		index, _, _ := metadataLogicalField(collection.name)
		if err := r.owner.source.fields[index].Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
			full := collection.fields == nil
			if collection.name == "projects" && request.ResourceType == "project" {
				var err error
				full, err = r.owner.nativeID(ctx, node, request.ResourceID)
				if err != nil {
					return err
				}
			}
			var value reflect.Value
			var err error
			if full {
				value, err = r.owner.node(ctx, node, true)
			} else {
				value, err = r.owner.projectNode(ctx, node, collection.fields...)
			}
			if err == nil {
				field := reflect.ValueOf(&r.Data).Elem().Field(index)
				field.Set(reflect.Append(field, value))
			}
			return err
		}); err != nil {
			return err
		}
	}
	settings, _, _ := metadataLogicalField("teamSettings")
	if err := r.owner.source.fields[settings].MapEntries(ctx, func(key, node metadataLogicalNode) error {
		value, err := r.owner.node(ctx, key, true)
		if err != nil {
			return err
		}
		policy, err := r.owner.projectNode(ctx, node, "ParentTeamID", "Access", "MembershipRestriction")
		if err == nil {
			r.Data.TeamSettings[value.String()] = policy.Interface().(domain.TeamSettings)
		}
		return err
	}); err != nil {
		return err
	}
	seen := map[string]bool{}
	for id := request.TeamID; id != "" && !seen[id] && len(seen) < 16; id = r.Data.TeamSettings[id].ParentTeamID {
		seen[id] = true
		if err := r.owner.source.fields[settings].MapEntries(ctx, func(key, node metadataLogicalNode) error {
			match, err := key.StringEqual(ctx, id)
			if err != nil || !match {
				return err
			}
			value, err := r.owner.projectNode(ctx, node, "AgentGuidance")
			if err == nil {
				policy := r.Data.TeamSettings[id]
				policy.AgentGuidance = value.Interface().(domain.TeamSettings).AgentGuidance
				r.Data.TeamSettings[id] = policy
			}
			return err
		}); err != nil {
			return err
		}
	}
	settings, _, _ = metadataLogicalField("userSettings")
	if err := r.owner.source.fields[settings].MapEntries(ctx, func(key, node metadataLogicalNode) error {
		match, err := key.StringEqual(ctx, userID)
		if err != nil || !match {
			return err
		}
		value, err := r.owner.projectNode(ctx, node, "AgentInstructions")
		if err == nil {
			r.Data.UserSettings = map[string]domain.UserSettings{userID: value.Interface().(domain.UserSettings)}
		}
		return err
	}); err != nil {
		return err
	}
	if request.ResourceType == "document" {
		if err := r.owner.visitNative(ctx, "documents", func(_ int, node metadataLogicalNode) error {
			return r.owner.withHeader(ctx, node, []string{"ID", "SlugID", "PreviousSlugIDs"}, func(value reflect.Value) error {
				if documentReadRank(value.Interface().(domain.Document), DocumentReadRequest{Ref: request.ResourceID}) == 0 {
					return nil
				}
				value, err := r.owner.node(ctx, node, true)
				if err == nil {
					r.Data.Documents = append(r.Data.Documents, value.Interface().(domain.Document))
				}
				return err
			})
		}); err != nil {
			return err
		}
		document := &DocumentRead{Data: r.Data, owner: r.owner}
		if err := document.documentFavorites(ctx); err != nil {
			return err
		}
		r.Data = document.Data
	}
	// Stored actors refresh embedded references. The authenticated directory
	// supplies the current identities for the prompt and the viewer's grants.
	ids := map[string]bool{userID: true}
	for _, id := range request.ActorIDs {
		ids[id] = true
	}
	for i := range r.Data.Projects {
		project := &r.Data.Projects[i]
		if project.Creator != nil {
			ids[project.Creator.ID] = true
		}
		if project.Lead != nil {
			ids[project.Lead.ID] = true
		}
		for _, comment := range ChildrenOf(project).Comments() {
			ids[comment.User.ID] = true
		}
	}
	for _, doc := range r.Data.Documents {
		ids[doc.Creator.ID] = true
	}
	if request.ActorIDs != nil {
		for id := range ids {
			r.actors = append(r.actors, id)
		}
	}
	return r.owner.visitNative(ctx, "users", func(_ int, node metadataLogicalNode) error {
		return r.owner.withHeader(ctx, node, []string{"ID"}, func(header reflect.Value) error {
			if !ids[header.Interface().(domain.User).ID] {
				return nil
			}
			value, err := r.owner.node(ctx, node, true)
			if err == nil {
				r.Data.Users = append(r.Data.Users, value.Interface().(domain.User))
			}
			return err
		})
	})
}

type taskDirectoryKey struct{}

// Use the same membership selection for admission and projection.
func taskMemberSelection(ctx context.Context, workspaceID string) (string, []any) {
	ids, _ := ctx.Value(taskDirectoryKey{}).([]any)
	if len(ids) == 0 {
		return "", []any{workspaceID}
	}
	return " AND m.user_id IN (" + placeholders(len(ids)) + ")", append([]any{workspaceID}, ids...)
}

func taskContextWorkspaceSettings(settings domain.WorkspaceSettings) domain.WorkspaceSettings {
	return domain.WorkspaceSettings{
		AgentInstructions: settings.AgentInstructions, FeatureFlags: settings.FeatureFlags,
		HIPAACompliance: settings.HIPAACompliance, PreventGuestAgents: settings.PreventGuestAgents,
		AgentWebAccess: settings.AgentWebAccess, AgentWebSearchDisabled: settings.AgentWebSearchDisabled,
		FeatureSettings: domain.FeatureSettings{ProjectUpdateGuidance: settings.FeatureSettings.ProjectUpdateGuidance, InitiativeUpdateGuidance: settings.FeatureSettings.InitiativeUpdateGuidance},
	}
}

// Resolve the webhook's scope and count on one snapshot. Release an owned
// transaction before directory projection and the final live epoch check.
func (r *ApplicationTaskContextRead) projectCountAccess(ctx context.Context, workspace, userID string, key *domain.APIKey, id string) (AccessContext, error) {
	s := r.owner.store
	if s.db == nil {
		// A standalone native source has no index or authenticated principal.
		if userID != "" {
			return AccessContext{}, ErrAuthForbidden
		}
		err := r.owner.visitNative(ctx, "issues", func(_ int, node metadataLogicalNode) error {
			return r.owner.withHeader(ctx, node, []string{"Project", "ArchivedAt"}, func(value reflect.Value) error {
				issue := value.Interface().(domain.Issue)
				if issue.ArchivedAt == nil && issue.Project != nil && issue.Project.ID == id {
					r.ProjectIssueCount++
				}
				return nil
			})
		})
		return AccessContext{}, err
	}
	var err error
	tx, held := heldWorkspaceReader(ctx, s, workspace)
	if !held {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return AccessContext{}, err
		}
		defer tx.Rollback()
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
	}
	var access AccessContext
	query := IssueRecordQuery{Workspace: workspace}
	if userID != "" {
		access, err = s.ResolveAccess(ctx, workspace, userID, key)
		if err != nil {
			return AccessContext{}, err
		}
		query = access.policy.bootstrapIssueQuery()
	}
	page := []domain.Project{{ID: id}}
	if err := refreshProjectPageIssueCounts(ctx, tx, query, page); err != nil {
		return AccessContext{}, err
	}
	r.ProjectIssueCount = page[0].IssueCount
	return access, nil
}

func taskIssueSpoolError(err error) error {
	if errors.Is(err, ErrRecordSpoolBudget) {
		return errors.Join(ErrMetadataWorkBudget, err)
	}
	return errors.Join(ErrBoundedMetadataCoverage, err)
}

type taskIssueJSON struct {
	ctx    context.Context
	input  io.ReaderAt
	owner  *ResourceRead
	fields map[reflect.Type][]string
}

func (p taskIssueJSON) first(part metadataCollectionRange) (byte, error) {
	scanner := credentialScanner(p.ctx, p.input, part.offset, part.size)
	if err := scanner.spaces(); err != nil {
		return 0, err
	}
	return scanner.peek()
}

func (p taskIssueJSON) scalar(part metadataCollectionRange, target any, retained bool) error {
	if part.size < 0 || part.size > (int64(metadataWorkBytes())-4096)/16 {
		return ErrMetadataWorkBudget
	}
	cost := uint64(part.size)*16 + 4096
	if retained {
		if err := p.owner.reserve(p.ctx, cost); err != nil {
			return err
		}
		if metadataLogicalSpoolCounting.Load() {
			metadataLogicalDecodedBytes.Add(part.size)
		}
	} else {
		_, release, err := p.owner.store.tryAdmitAdditionalMetadataWork(p.ctx, int(cost))
		if err != nil {
			return err
		}
		defer release()
	}
	return json.NewDecoder(io.NewSectionReader(p.input, part.offset, part.size)).Decode(target)
}

var taskIssueHeaderFields = map[reflect.Type][]string{
	reflect.TypeFor[domain.Issue]():           {"ID", "Team", "Project", "ArchivedAt", "ParentID", "Permissions"},
	reflect.TypeFor[domain.Team]():            {"ID"},
	reflect.TypeFor[domain.ProjectSummary]():  {"ID"},
	reflect.TypeFor[domain.IssuePermission](): {"SubjectType", "SubjectID", "Role"},
}

func (p taskIssueJSON) project(part metadataCollectionRange, target reflect.Value, depth int) error {
	if depth >= metadataLogicalDepth {
		return ErrMetadataWorkBudget
	}
	first, err := p.first(part)
	if err != nil {
		return err
	}
	if first == 'n' {
		if target.Kind() == reflect.Pointer || target.Kind() == reflect.Slice {
			target.SetZero()
		}
		return nil
	}
	if target.Kind() == reflect.Pointer {
		if target.IsNil() {
			if err := p.owner.reserve(p.ctx, uint64(target.Type().Elem().Size())*2+512); err != nil {
				return err
			}
			target.Set(reflect.New(target.Type().Elem()))
		}
		return p.project(part, target.Elem(), depth+1)
	}
	if target.Type() == reflect.TypeFor[time.Time]() {
		value, err := teamTime(p.ctx, io.NewSectionReader(p.input, part.offset, part.size))
		if err == nil && value != nil {
			target.Set(reflect.ValueOf(*value))
		}
		return err
	}
	switch target.Kind() {
	case reflect.String:
		return p.scalar(part, target.Addr().Interface(), true)
	case reflect.Struct:
		fields := p.fields
		if fields == nil {
			fields = taskIssueHeaderFields
		}
		scanner := credentialScanner(p.ctx, p.input, part.offset, part.size)
		if err := scanner.spaces(); err != nil {
			return err
		}
		return scanner.object(func(key, value metadataCollectionRange) error {
			index, err := credentialField(p.input, key, target.Type())
			if err != nil || index < 0 || !slices.Contains(fields[target.Type()], target.Type().Field(index).Name) {
				return err
			}
			return p.project(value, target.Field(index), depth+1)
		}, 0)
	case reflect.Slice:
		target.SetLen(0)
		index := 0
		scanner := credentialScanner(p.ctx, p.input, part.offset, part.size)
		err := scanner.array(func(value metadataCollectionRange) error {
			if index == target.Cap() {
				if err := p.owner.reserve(p.ctx, uint64(target.Type().Elem().Size())*4+512); err != nil {
					return err
				}
				target.Set(reflect.Append(target, reflect.Zero(target.Type().Elem())))
			} else {
				target.SetLen(index + 1)
			}
			err := p.project(value, target.Index(index), depth+1)
			index++
			return err
		}, 0)
		if err == nil && index == 0 {
			target.Set(reflect.MakeSlice(target.Type(), 0, 0))
		}
		return err
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return p.scalar(part, target.Addr().Interface(), true)
	default:
		return ErrBoundedMetadataCoverage
	}
}
