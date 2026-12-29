package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

type documentInput = domain.DocumentInput

// projectedDocumentVisible is for readers whose rows the workspace projection
// has already judged. A selected key carries the decision from before
// reference redaction. Writes check requestDocumentRole separately.
func (s *server) projectedDocumentVisible(data domain.Bootstrap, document domain.Document) bool {
	return s.projectedDocumentVisibility(data)(document)
}

func (s *server) projectedDocumentVisibility(data domain.Bootstrap) func(domain.Document) bool {
	if data.DocumentRolesProjected && !s.authDisabled {
		return func(document domain.Document) bool { return projectedDocumentRole(document) != "none" }
	}
	all := s.authDisabled || workspaceAdminRole(data.ViewerRole)
	var grants *store.DocumentGrantEvaluator
	return func(document domain.Document) bool {
		if all || document.Creator.ID == data.Viewer.ID {
			return true
		}
		if grants == nil {
			grants = store.NewDocumentGrantEvaluator(data)
		}
		return grants.Role(document) != "none"
	}
}

// A dropped row has no decision. Never recompute from redacted links.
func projectedDocumentRole(document domain.Document) string {
	if document.ProjectedRole == "" {
		return "none"
	}
	return document.ProjectedRole
}

// documentRole is for a viewer without a request credential.
func documentRole(s *server, data domain.Bootstrap, document domain.Document) string {
	if s.authDisabled {
		return "owner"
	}
	if data.DocumentRolesProjected {
		return projectedDocumentRole(document)
	}
	return store.DocumentRole(data, document, nil)
}

// requestDocumentRole checks the credential and both people involved in a
// delegated write. The document always comes from the current operation.
func (s *server) requestDocumentRole(ctx context.Context, data domain.Bootstrap, document domain.Document) string {
	return s.resolveDocumentRole(ctx, data, document, nil)
}

// A batch lasts for one projection. Delegation needs a separate evaluator
// because the requester has a different membership and credential.
type documentRoleBatch struct {
	viewer, requester *store.DocumentRoleEvaluator
}

func (s *server) resolveDocumentRole(ctx context.Context, data domain.Bootstrap, document domain.Document, batch *documentRoleBatch) string {
	if s.authDisabled {
		return "owner"
	}
	role := projectedDocumentRole(document)
	if !data.DocumentRolesProjected {
		key, _ := ctx.Value(apiKeyContextKey{}).(domain.APIKey)
		if batch == nil {
			role = store.DocumentRole(data, document, &key)
		} else {
			if batch.viewer == nil {
				batch.viewer = store.NewDocumentRoleEvaluator(data, &key)
			}
			role = batch.viewer.Role(document)
		}
	}
	auth, _ := ctx.Value(internalRequesterAuthorizationKey{}).(internalRequesterAuthorization)
	if id := auth.actor.AuthorizationUserID; id != "" && id != data.Viewer.ID {
		person := auth.actor.requester
		if person == nil || person.Viewer.ID != id {
			return "none"
		}
		var grant string
		if batch == nil {
			grant = store.DocumentRole(*person, document, nil)
		} else {
			if batch.requester == nil {
				batch.requester = store.NewDocumentRoleEvaluator(*person, nil)
			}
			grant = batch.requester.Role(document)
		}
		if documentRoleRank(grant) < documentRoleRank(role) {
			return grant
		}
	}
	return role
}

// viewerOnTeam reports whether the viewer is a member of the team. Inside a
// mutation the snapshot's TeamMembers can lag the membership records, so the
// actor's teams read for the callback (ViewerTeamIDs) count too.
func viewerOnTeam(data domain.Bootstrap, teamID string) bool {
	return slices.Contains(data.ViewerTeamIDs, teamID) || slices.ContainsFunc(data.TeamMembers, func(member domain.TeamMember) bool {
		return member.UserID == data.Viewer.ID && member.TeamID == teamID
	})
}

func documentRoleRank(role string) int {
	return store.DocumentRoleRank(role)
}

func canEditDocument(role string) bool    { return documentRoleRank(role) >= 3 }
func canCommentDocument(role string) bool { return documentRoleRank(role) >= 2 }

func (s *server) listDocuments(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.serveBoundedDocumentDirectoryList(w, r)
		return
	}
	data := s.workspaceData(r)
	query := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("q")))
	teamID := strings.TrimSpace(r.URL.Query().Get("teamId"))
	archived := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("archived")))
	result := make([]domain.Document, 0, len(data.Documents))
	visible := s.projectedDocumentVisibility(data)
	matches := documentHeaderFilter(r)
	for _, document := range data.Documents {
		if !matches(document) || !visible(document) {
			continue
		}
		if teamID != "" && !slices.Contains(document.TeamIDs, teamID) {
			continue
		}
		if archived != "all" && (archived == "true") != (document.ArchivedAt != nil) {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(document.Title+" "+document.Content), query) {
			continue
		}
		result = append(result, document)
	}
	slices.SortStableFunc(result, func(a, b domain.Document) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	for index := range result {
		result[index] = s.withDocumentVersions(r, result[index])
	}
	writeJSON(w, http.StatusOK, result)
}

type customerRequestInput = publicapi.CustomerRequestInput

type releaseInput struct {
	Name          *string                   `json:"name,omitempty"`
	Version       *string                   `json:"version,omitempty"`
	Description   *string                   `json:"description,omitempty"`
	Status        *string                   `json:"status,omitempty"`
	PipelineID    *string                   `json:"pipelineId,omitempty"`
	Stage         *string                   `json:"stage,omitempty"`
	CommitSHA     *string                   `json:"commitSha,omitempty"`
	ReleaseNotes  *string                   `json:"releaseNotes,omitempty"`
	TargetDate    *string                   `json:"targetDate,omitempty"`
	ProjectIDs    *[]string                 `json:"projectIds,omitempty"`
	IssueIDs      *[]string                 `json:"issueIds,omitempty"`
	SubscriberIDs *[]string                 `json:"subscriberIds,omitempty"`
	Resources     *[]domain.ReleaseResource `json:"resources,omitempty"`
	StageFrozen   *bool                     `json:"stageFrozen,omitempty"`
	Archived      *bool                     `json:"archived,omitempty"`
}

func uniqueReleasePipelineSlug(data *domain.Bootstrap, name string) string {
	base := slug(name)
	if base == "" {
		base = "pipeline"
	}
	candidate := base
	for suffix := 2; slices.ContainsFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool { return item.SlugID == candidate }); suffix++ {
		candidate = fmt.Sprintf("%s-%d", base, suffix)
	}
	return candidate
}

func uniqueReleaseSlug(data *domain.Bootstrap, name string, now time.Time) string {
	base := slug(name)
	if base == "" {
		base = "release"
	}
	candidate := fmt.Sprintf("%s-%x", base, now.UnixNano()&0xffffffffffff)
	for slices.ContainsFunc(data.Releases, func(item domain.Release) bool { return item.SlugID == candidate }) {
		now = now.Add(time.Nanosecond)
		candidate = fmt.Sprintf("%s-%x", base, now.UnixNano()&0xffffffffffff)
	}
	return candidate
}

type askInput struct {
	Title      *string `json:"title,omitempty"`
	Body       *string `json:"body,omitempty"`
	Source     *string `json:"source,omitempty"`
	TeamID     *string `json:"teamId,omitempty"`
	TemplateID *string `json:"templateId,omitempty"`
	IssueID    *string `json:"issueId,omitempty"`
}

type projectTemplateInput struct {
	Name                *string                                  `json:"name,omitempty"`
	ProjectName         *string                                  `json:"projectName,omitempty"`
	TemplateDescription *string                                  `json:"templateDescription,omitempty"`
	Description         *string                                  `json:"description,omitempty"`
	Summary             *string                                  `json:"summary,omitempty"`
	Icon                *string                                  `json:"icon,omitempty"`
	Color               *string                                  `json:"color,omitempty"`
	StatusID            *string                                  `json:"statusId,omitempty"`
	Priority            *int                                     `json:"priority,omitempty"`
	TeamIDs             *[]string                                `json:"teamIds,omitempty"`
	LabelIDs            *[]string                                `json:"labelIds,omitempty"`
	LeadID              *string                                  `json:"leadId,omitempty"`
	MemberIDs           *[]string                                `json:"memberIds,omitempty"`
	DependencyIDs       *[]string                                `json:"dependencyIds,omitempty"`
	InitiativeIDs       *[]string                                `json:"initiativeIds,omitempty"`
	IssueIDs            *[]string                                `json:"issueIds,omitempty"`
	Milestones          *[]domain.TemplateMilestone              `json:"milestones,omitempty"`
	Issues              *[]domain.ProjectTemplateIssue           `json:"issues,omitempty"`
	DependencyRelations *[]domain.ProjectDependencyRelationInput `json:"dependencyRelations,omitempty"`
	Visibility          *string                                  `json:"visibility,omitempty"`
	VisibilityTeamID    *string                                  `json:"visibilityTeamId,omitempty"`
}

type slaRuleInput struct {
	Name          *string        `json:"name,omitempty"`
	TeamIDs       *[]string      `json:"teamIds,omitempty"`
	Filters       map[string]any `json:"filters,omitempty"`
	Action        *string        `json:"action,omitempty"`
	TargetMinutes *int           `json:"targetMinutes,omitempty"`
	PauseStatuses *[]string      `json:"pauseStatuses,omitempty"`
	BusinessHours *bool          `json:"businessHours,omitempty"`
	Enabled       *bool          `json:"enabled,omitempty"`
}

type draftInput struct {
	Type        *string        `json:"type,omitempty"`
	ResourceID  *string        `json:"resourceId,omitempty"`
	Title       *string        `json:"title,omitempty"`
	Body        *string        `json:"body,omitempty"`
	ContentData map[string]any `json:"contentData,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	// ClientKey makes a create idempotent for one composer's draft: see draftWithClientKey.
	ClientKey *string `json:"clientKey,omitempty"`
}

type deletedIssuePayload struct {
	Issue      domain.Issue           `json:"issue"`
	Comments   []domain.Comment       `json:"comments"`
	Activities []domain.ActivityEvent `json:"activities"`
}
type deletedProjectPayload struct {
	Project domain.Project         `json:"project"`
	Updates []domain.ProjectUpdate `json:"updates"`
}
type deletedInitiativePayload struct {
	Initiative domain.Initiative         `json:"initiative"`
	Updates    []domain.InitiativeUpdate `json:"updates"`
}

// appendAudit records that the mutation's viewer did action to a resource.
func appendAudit(data *domain.Bootstrap, action, resourceType, resourceID string, metadata map[string]any) {
	appendAuditEntries(data, domain.AuditLogEntry{ID: idgen.New("audit_"), Actor: data.Viewer, BotActor: viewerBotActor(data, data.Viewer), Action: action, ResourceType: resourceType, ResourceID: resourceID, Metadata: metadata, CreatedAt: time.Now().UTC()})
}

// appendAuditEntries is how every workspace mutation writes the audit log:
// it stages entries (oldest first) on data.AuditLog, and the store inserts
// them into the append-only audit_events table in the mutation's own
// transaction (store/audit_events.go). Writes outside a mutation use
// server.recordAudit or server.recordAccountAudit.
func appendAuditEntries(data *domain.Bootstrap, entries ...domain.AuditLogEntry) {
	staged := make([]domain.AuditLogEntry, 0, len(entries)+len(data.AuditLog))
	for index := len(entries) - 1; index >= 0; index-- {
		staged = append(staged, entries[index])
	}
	data.AuditLog = append(staged, data.AuditLog...)
}

func appendTrash(data *domain.Bootstrap, resourceType, resourceID, title string, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	data.Trash = append([]domain.TrashEntry{{ID: idgen.New("trash_"), ResourceType: resourceType, ResourceID: resourceID, Title: title, Payload: payload, TeamIDs: trashTeamIDs(data, value), DeletedBy: data.Viewer, DeletedAt: now, ExpiresAt: now.Add(trashRetention)}}, data.Trash...)
	appendAudit(data, "deleted", resourceType, resourceID, map[string]any{"title": title})
	return nil
}

func trashTeamIDs(data *domain.Bootstrap, value any) []string {
	var ids []string
	switch item := value.(type) {
	case deletedIssuePayload:
		ids = []string{item.Issue.Team.ID}
	case deletedProjectPayload:
		ids = slices.Clone(item.Project.TeamIDs)
	case deletedInitiativePayload:
		ids = append([]string{item.Initiative.LeadTeamID}, item.Initiative.ContributingTeamIDs...)
		for _, projectID := range item.Initiative.ProjectIDs {
			if project, err := fullProjectByID(data, projectID); err == nil {
				ids = append(ids, project.TeamIDs...)
			}
		}
	case domain.Document:
		ids = slices.Clone(item.TeamIDs)
	case domain.Release:
		if pipeline := releasePipelineByID(data, item.PipelineID); pipeline != nil {
			ids = append(ids, pipeline.TeamIDs...)
		}
		for _, projectID := range item.ProjectIDs {
			if project, err := fullProjectByID(data, projectID); err == nil {
				ids = append(ids, project.TeamIDs...)
			}
		}
	case domain.ReleasePipeline:
		ids = slices.Clone(item.TeamIDs)
	}
	return normalizedStrings(ids)
}

func validateResourceIDs(data *domain.Bootstrap, resourceType string, ids []string) bool {
	for _, id := range ids {
		valid := false
		switch resourceType {
		case "project":
			valid = slices.ContainsFunc(data.Projects, func(item domain.Project) bool { return item.ID == id })
		case "issue":
			valid = slices.ContainsFunc(data.Issues, func(item domain.Issue) bool { return item.ID == id })
		case "team":
			valid = slices.ContainsFunc(data.Teams, func(item domain.Team) bool { return item.ID == id })
		case "label":
			valid = labelExistsForResource(data, id, "issue")
		case "project-label":
			valid = labelExistsForResource(data, id, "project")
		case "user":
			valid = userByID(data, id) != nil
		case "document":
			_, err := documentByID(data, id)
			valid = err == nil
		case "initiative":
			_, err := initiativeByID(data, id)
			valid = err == nil
		}
		if !valid {
			return false
		}
	}
	return true
}

func documentByID(data *domain.Bootstrap, id string) (*domain.Document, error) {
	index := slices.IndexFunc(data.Documents, func(item domain.Document) bool { return item.ID == id || item.SlugID == id })
	if index < 0 && id != "" {
		// A renamed document still answers to its earlier slugs.
		index = slices.IndexFunc(data.Documents, func(item domain.Document) bool { return slices.Contains(item.PreviousSlugIDs, id) })
	}
	if index < 0 {
		return nil, errNotFound
	}
	return &data.Documents[index], nil
}

func syncDocumentProjectResources(data *domain.Bootstrap, document domain.Document) {
	for projectIndex := range data.Projects {
		project := &data.Projects[projectIndex]
		linked := slices.Contains(document.ProjectIDs, project.ID)
		resourceIndex := slices.IndexFunc(project.Resources, func(item domain.ProjectResource) bool { return item.ID == document.ID })
		if !linked {
			if resourceIndex >= 0 {
				project.Resources = slices.Delete(project.Resources, resourceIndex, resourceIndex+1)
			}
			continue
		}
		url := "/" + data.Workspace.URLKey + "/document/" + document.SlugID
		if resourceIndex >= 0 {
			project.Resources[resourceIndex].Title = documentDisplayTitle(document.Title)
			project.Resources[resourceIndex].URL = url
			continue
		}
		project.Resources = append(project.Resources, domain.ProjectResource{ID: document.ID, ProjectID: project.ID, Type: "document", Title: documentDisplayTitle(document.Title), URL: url, PinnedTeamIDs: []string{}, CreatedAt: document.CreatedAt})
	}
}

// inheritDocumentTeams records the teams a document inherits from the issue
// and projects it is attached to (domain.Document.InheritedTeamIDs; their
// private teams scope it, see store.DocumentLinkScope). The document's own
// teams and its grants are left as they are, so attaching a document when it
// is created or later gives the same access, and the user's team choice is
// never rewritten. The issue's team is read when the issue is loaded, else
// the recorded IssueTeamID is kept. It reports whether the inherited teams
// changed.
func inheritDocumentTeams(data *domain.Bootstrap, document *domain.Document) bool {
	before := document.InheritedTeamIDs
	if document.IssueID == "" {
		document.IssueTeamID = ""
	} else if issue, err := issueByID(data, document.IssueID); err == nil {
		document.IssueTeamID = issue.Team.ID
	}
	// A deleted team is no longer in the workspace and scopes nothing.
	teams := domain.InheritedDocumentTeams(document.IssueTeamID, document.ProjectIDs, data.Projects, data.Teams)
	document.InheritedTeamIDs = teams
	return !slices.Equal(before, teams)
}

// moveIssueDocuments keeps the documents attached to an issue scoped to the
// team the issue moved to. Only the derived scope changes, so the documents'
// version (and an open editor's expectedVersion) stays valid.
func moveIssueDocuments(data *domain.Bootstrap, issueID, teamID string) {
	for index := range data.Documents {
		if document := &data.Documents[index]; document.IssueID == issueID {
			document.IssueTeamID = teamID
			inheritDocumentTeams(data, document)
		}
	}
}

// refreshProjectDocuments re-derives the inherited teams of the documents
// attached to a project whose teams changed.
func refreshProjectDocuments(data *domain.Bootstrap, projectID string) {
	for index := range data.Documents {
		if document := &data.Documents[index]; slices.Contains(document.ProjectIDs, projectID) {
			inheritDocumentTeams(data, document)
		}
	}
}

func (s *server) documentCreateCallback(input documentInput, viewer templateAccess, result *domain.Document) func(*domain.Bootstrap) (string, error) {
	return func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		title := ""
		var template *domain.DocumentTemplate
		if input.TemplateID != nil && *input.TemplateID != "" {
			index := slices.IndexFunc(data.DocumentTemplates, func(item domain.DocumentTemplate) bool { return item.ID == *input.TemplateID })
			if index < 0 {
				return "", errInvalid
			}
			if err := documentTemplateUsableBy(viewer, data.DocumentTemplates[index]); err != nil {
				return "", err
			}
			template = &data.DocumentTemplates[index]
			if template.Title != "" {
				title = template.Title
			}
		}
		if input.Title != nil && strings.TrimSpace(*input.Title) != "" {
			title = strings.TrimSpace(*input.Title)
		}
		projects, teams := []string{}, []string{}
		if template != nil && template.TeamID != "" {
			teams = []string{template.TeamID}
		}
		if input.ProjectIDs != nil {
			projects = normalizedStrings(*input.ProjectIDs)
		}
		if input.TeamIDs != nil {
			teams = normalizedStrings(*input.TeamIDs)
		}
		if !validateResourceIDs(data, "project", projects) || !validateResourceIDs(data, "team", teams) {
			return "", errInvalid
		}
		issueID := ""
		if input.IssueID != nil {
			issueID = strings.TrimSpace(*input.IssueID)
			if issueID != "" && !validateResourceIDs(data, "issue", []string{issueID}) {
				return "", errInvalid
			}
		}
		created := domain.Document{ID: idgen.New("document_"), SlugID: documentSlugID(title, newDocumentSlugSuffix()), Title: title, Color: "#8b8b90", Creator: data.Viewer, BotActor: viewerBotActor(data, data.Viewer), ProjectIDs: projects, TeamIDs: teams, IssueID: issueID, SubscriberIDs: []string{data.Viewer.ID}, ContentData: map[string]any{"type": "doc", "content": []any{}}, CreatedAt: now, UpdatedAt: now, Revisions: []domain.DocumentRevision{}, Permissions: []domain.DocumentPermission{{ID: idgen.New("document_permission_"), DocumentID: "", SubjectType: "user", SubjectID: data.Viewer.ID, Role: "owner", CreatedAt: now, UpdatedAt: now}}}
		created.Permissions[0].DocumentID = created.ID
		created.MarkUpdated(data.Viewer, now)
		created.Permissions = append(created.Permissions, defaultDocumentGrants(created, now)...)
		inheritDocumentTeams(data, &created)
		if template != nil {
			created.Icon, created.Content, created.ContentState = template.Icon, template.Content, template.ContentState
			if template.Color != "" {
				created.Color = template.Color
			}
			created.ContentData = template.ContentData
		}
		if input.Icon != nil {
			created.Icon = *input.Icon
		}
		if input.Color != nil {
			created.Color = *input.Color
		}
		if input.Content != nil {
			created.Content = *input.Content
		}
		if input.ContentState != nil {
			created.ContentState = *input.ContentState
		} else if input.Content != nil || input.ContentData != nil {
			created.ContentState = ""
		}
		if input.ContentData != nil {
			created.ContentData = input.ContentData
		} else if input.Content != nil {
			// Markdown-only content: the editor parses it (an empty editor
			// document would hide it).
			created.ContentData = nil
		}
		if err := refuseFormerMemberStateMentions(data, nil, "", created.ContentState, ""); err != nil {
			return "", err
		}
		if err := refuseNewFormerMemberMentions(data, nil, created.ContentData); err != nil {
			return "", err
		}
		if input.SubscriberIDs != nil {
			subscribers, err := s.documentSubscriberIDs(data, *input.SubscriberIDs, nil)
			if err != nil {
				return "", err
			}
			created.SubscriberIDs = subscribers
		}
		if input.Favorite != nil {
			created.Favorite = *input.Favorite
		}
		data.Documents = append([]domain.Document{created}, data.Documents...)
		syncDocumentProjectResources(data, created)
		appendAudit(data, "created", "document", created.ID, map[string]any{"title": created.Title})
		*result = created
		return created.ID, nil
	}
}

// Use the installed projection in the same order as the update callback.
// An unresolved reference still needs the writer's lookup.
func (s *server) documentEditError(r *http.Request, ref string) error {
	// An unresolved address also supplies the discussion resource key.
	if !utf8.ValidString(ref) {
		return errNotFound
	}
	if a := writeAdmissionFrom(r.Context()); a != nil && a.documentReadOnly {
		return store.ErrAuthForbidden
	}
	if !s.store.BoundedMetadataEnabled() || s.authDisabled {
		return nil
	}
	data, ok := takeDocumentWriteMetadata(r, workspaceKey(r), authUser(r).ID)
	if !ok {
		return nil
	}
	document, err := documentByID(&data, ref)
	if err != nil {
		return nil
	}
	if !canEditDocument(s.requestDocumentRole(r.Context(), data, *document)) {
		return store.ErrAuthForbidden
	}
	// The writer validates project IDs after checking the role on private
	// teams and returning any version conflict with the current document.
	return nil
}

func (s *server) updateDocument(w http.ResponseWriter, r *http.Request) {
	defer telemetry.Begin(r.Context(), telemetry.DocumentSave).End()
	// A slow save is logged with the time of each stage from the request's
	// arrival: authentication and authorization, the body, the edit check,
	// the workspace write's own stages and what follows it.
	ctx, report := store.StartMutationTrace(r.Context(), requestArrival(r), "request_id", serverRequestIDFrom(r.Context()), "route", "PATCH /api/documents/{id}")
	r = r.WithContext(ctx)
	var err error
	defer func() { report(workspaceKey(r), "document.updated", err) }()
	store.TraceMutationStage(ctx, "authorize")
	var input documentInput
	if !s.decodeDocumentBody(w, r, &input) {
		err = errInvalid
		return
	}
	telemetry.RecordDocumentBody(r.Context())
	store.TraceMutationStage(ctx, "body")
	id := r.PathValue("id")
	if err = s.documentEditError(r, id); err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	store.TraceMutationStage(ctx, "edit_check")
	for round := 1; ; round++ {
		var base domain.Document
		base, err = s.applyDocumentUpdate(w, r, input, nil)
		if errors.Is(err, store.ErrDocumentSaveInline) && !store.MayHaveCommitted(err) {
			requestDocumentBody(r).installedSave = true
			if !s.authorizeInstalledWrite(w, r) {
				return
			}
			base, err = s.applyDocumentUpdate(w, r, input, nil)
		}
		if !retryDocumentCheckpoint(r, input, err) {
			return
		}
		// A checkpoint arrived after the live session check. The writer
		// rolled back. Get a fresh grant and epoch before following it.
		if body := requestDocumentBody(r); body != nil && body.editorIdentity != nil && !body.installedSave {
			restart := writeRestartFrom(r)
			restart.admitted, body.editorIdentity = body.editorIdentity, nil
			restart.count++
			restart.rolledBack, restart.requested = true, true
			return
		}
		// A checkpoint can arrive on a newer base after authorization.
		// Only an unversioned metadata edit can follow that base again.
		if round == 3 || round == 2 && (input.ExpectedVersion != nil || input.ExpectedContentVersion != nil || documentCarriesText(input)) {
			writeVersionConflict(w, nil)
			return
		}
		if installedDocumentTextSave(r) {
			err = s.documentCheckpointBarrier(r, workspaceKey(r))
		} else {
			a := writeAdmissionFrom(ctx)
			var head store.DocumentCheckpoint
			head, err = s.store.DocumentCheckpoint(ctx, a.workspace, a.documentID)
			if err == nil && head.Receipt != "" {
				pinned := checkpointBaseForDocument(head, &base)
				err = s.foldDocumentCheckpointAt(store.WithExpectedAuthzEpoch(ctx, a.epoch), head, &pinned)
			}
			if err != nil && (s.restartWrite(r, err) || writeStoreRefusal(w, err)) {
				return
			}
		}
		// A concurrent fold can also have advanced the base.
		if err != nil && (store.MayHaveCommitted(err) ||
			!errors.Is(err, store.ErrDocumentCheckpointConflict) && !errors.Is(err, errConflict)) {
			writeSyncError(w, err)
			return
		}
	}
}

func documentCarriesText(input documentInput) bool {
	return input.Title != nil || documentBodyFields(input) || input.SnapshotDelta != nil || input.TemplateID != nil || len(input.DocumentUpdateIDs) != 0
}

func retryDocumentCheckpoint(r *http.Request, input documentInput, err error) bool {
	if !errors.Is(err, store.ErrDocumentSavePendingCheckpoint) || store.MayHaveCommitted(err) {
		return false
	}
	// An unversioned editor body needs a fresh base from the editor.
	if input.ExpectedVersion == nil && input.ExpectedContentVersion == nil &&
		documentSaveShape(input) && documentTextSave(input) && documentBodyFields(input) {
		return false
	}
	if body := requestDocumentBody(r); body != nil && body.editorIdentity != nil && !body.installedSave {
		restart := writeRestartFrom(r)
		return restart != nil && restart.count < body.editorIdentity.rule.restarts
	}
	a := writeAdmissionFrom(r.Context())
	return installedDocumentTextSave(r) || a != nil && !a.installed && !a.documentReadOnly && a.documentID != ""
}

type documentCheckpointInstall struct {
	head             store.DocumentCheckpoint
	rich             string
	streams          *store.DocumentCheckpointStreams
	packed           *domain.ContentRef
	inline           *store.DocumentCheckpointStreams
	aliases          []string
	bodyChanged      bool
	installed        domain.ContentRef
	installedAliases []string
}

func (s *server) canUseDocumentPointSave(r *http.Request) bool {
	body := requestDocumentBody(r)
	// In-process tool calls carry a delegated actor instead of a session or
	// bearer token. They retain their existing authorization and writer.
	return body != nil && body.w != nil && !body.installedSave && s.store.DocumentPointSaveEnabled()
}

// applyDocumentUpdate also installs a checkpoint whose actor, base and
// content were validated before its receipt was committed.
func (s *server) applyDocumentUpdate(w http.ResponseWriter, r *http.Request, input documentInput, checkpoint *documentCheckpointInstall) (domain.Document, error) {
	id := r.PathValue("id")
	fold, foldingBody := r.Context().Value(documentBodyFoldKey{}).(documentBodyFold)
	var updated, current domain.Document
	var compactCollaborationID, replacedCollaborationID string
	unchanged := false
	workspace := workspaceKey(r)
	fileCard, _ := r.Context().Value(unjoinedDocumentFileCardKey{}).(*documentBodyFileCard)
	bodyPatch := checkpoint == nil && !foldingBody && (documentBodyFields(input) || fileCard != nil)
	var bodyGeneration store.DocumentBodyGeneration
	var releaseSeed func()
	submitted := input // Body preparation can supply its own expected content version.
	if bodyPatch {
		var err error
		releaseSeed, err = s.store.AdmitRequestBodyWork(r.Context(), store.MaxDocumentBodySeedBytes)
		if err == nil {
			defer releaseSeed()
			if body := requestDocumentBody(r); body != nil && body.editorIdentity != nil && !body.installedSave && fileCard == nil {
				bodyGeneration, err = s.store.DocumentSaveBodyGeneration(r.Context(), workspace, id, body.editorIdentity.sessionCheck)
			} else {
				bodyGeneration, err = s.store.DocumentBodyGenerationForRef(r.Context(), workspace, id)
			}
		}
		if err == nil && bodyGeneration.RecordID != "" {
			if fileCard != nil {
				// An editor joined while the card was prepared. Retry through the socket log.
				return domain.Document{}, store.ErrDocumentBodyGeneration
			}
			var release func()
			input, release, err = s.prepareDocumentBodyPatch(r, bodyGeneration, input)
			if release != nil {
				defer release()
			}
		}
		if err != nil {
			if s.restartWrite(r, err) {
				return domain.Document{}, err
			}
			if w != nil && !errors.Is(err, store.ErrDatabaseWriteBusy) && (errors.Is(err, errConflict) || errors.Is(err, store.ErrDocumentBodyGeneration) || errors.Is(err, store.ErrDocumentCheckpointConflict)) {
				writeVersionConflict(w, nil)
			} else if w != nil {
				respondMutation(w, err, http.StatusOK, nil)
			}
			return domain.Document{}, err
		}
	}
	mergedBody := bodyGeneration.RecordID != ""
	if bodyPatch {
		workspace = bodyGeneration.Workspace
	}
	if mergedBody {
		// Preparation resolved and authorized this alias. Pin the same record
		// for the writer and its reference run.
		id = bodyGeneration.RecordID
	}
	scope := documentMutationScope(r.Context(), id, input.IssueID)
	if input.ProjectIDs != nil && input.IssueID == nil {
		// Re-deriving the inherited scope reads the attached issue's team.
		scope = documentLinkMutationScope(r.Context(), id)
	}
	if s.store.BoundedMetadataEnabled() {
		var closeOutputs func()
		scope, closeOutputs = beginMetadataOutputReads(scope)
		defer closeOutputs()
	}
	request := store.DocumentUpdateWriteRequest{Ref: id, ReadExistingIssue: input.ProjectIDs != nil && input.IssueID == nil}
	var directory memberDirectory
	if checkpoint == nil && !foldingBody && s.documentSQLWrite(r, input) {
		request = s.documentSQLRequest(r, input, id, &directory)
	} else {
		request.ProjectIDs = documentSaveProjects(input)
		if foldingBody && !fold.scoped && s.store.DocumentPointSaveEnabled() {
			request.InlineFallback = true
			request.EditorSave, request.CopyFollowed = true, s.copyFollowsPeers()
			request.PrepareEditorSave = func(ctx context.Context, data domain.Bootstrap, _ string) error {
				directory = s.documentSaveDirectory(data)
				return nil
			}
		} else {
			directory = s.documentMemberDirectory(r)
		}
	}
	if mergedBody {
		request.BodyGeneration = &bodyGeneration
	}
	scope = store.WithDocumentUpdateWrite(scope, request)
	if input.SubscriberIDs != nil && !s.authDisabled {
		scope = store.WithDocumentSubscriberValidation(scope)
	}
	var replace store.DocumentBodyReplacement
	if bodyPatch && !mergedBody {
		scope = store.WithDocumentBodyReplacement(scope, &replace)
	}
	payload := any(input)
	eventType := "document.updated"
	if input.Favorite != nil {
		eventType = favoriteMutationEvent(eventType, input)
	}
	if checkpoint != nil {
		scope = store.WithDocumentCheckpoint(scope, checkpoint.head)
		scope = store.WithDocumentCheckpointWrite(scope, &updated, store.DocumentCheckpointWriteOptions{
			Rich: checkpoint.rich, Streams: checkpoint.streams, PackedBefore: checkpoint.packed, AliasesBefore: checkpoint.aliases,
			InlineBefore: checkpoint.inline,
			PackedAfter:  &checkpoint.installed, AliasesAfter: &checkpoint.installedAliases,
		})
		// The event's entity is the installed snapshot. Its input only
		// needs to identify the acknowledged checkpoint that installed it.
		payload = publicapi.DocumentSnapshotReceipt{Receipt: checkpoint.head.Receipt}
	}
	scope, postCommit := store.WithPostCommitPlan(scope, eventType)
	err := s.store.MutateWorkspace(scope, workspace, eventType, id, payload, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		replace = store.DocumentBodyReplacement{}
		compactCollaborationID, replacedCollaborationID = "", ""
		document, err := documentByID(data, id)
		if target := r.Context().Value(agentReplayKey{}); err != nil || target != nil && target != document.ID {
			return errNotFound
		}
		if checkpoint == nil && !foldingBody && !canEditDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
			return store.ErrAuthForbidden
		}
		if (request.EditorSave || installedDocumentTextSave(r)) && apiKeyDocumentOutsideScope(r, *data, *document) {
			return store.ErrAuthForbidden
		}
		// Keep only the authorized checkpoint base across a rollback.
		current = domain.Document{ID: document.ID, CollaborationID: document.CollaborationID, Version: document.Version, ContentVersion: document.ContentVersion}
		workspace = data.Workspace.URLKey
		staleCheckpointBase := document.ContentVersion >= firstCheckpointContentVersion &&
			input.ExpectedContentVersion != nil && *input.ExpectedContentVersion != document.ContentVersion &&
			(input.Content != nil || input.ContentData != nil || input.ContentState != nil)
		if input.ExpectedVersion != nil && *input.ExpectedVersion != document.Version || checkpoint == nil && staleCheckpointBase {
			current = *document
			return errConflict
		}
		if checkpoint != nil && *input.ExpectedContentVersion != document.ContentVersion {
			return store.ErrDocumentCheckpointConflict
		}
		if foldingBody && (firstNonEmpty(document.CollaborationID, document.ID) != fold.collaboration || *input.ExpectedContentVersion != document.ContentVersion) {
			return errConflict
		}
		if mergedBody && (bodyGeneration.RecordID != document.ID || bodyGeneration.CollaborationID != firstNonEmpty(document.CollaborationID, document.ID) || *input.ExpectedContentVersion != document.ContentVersion) {
			current = *document
			return errConflict
		}
		if bodyPatch && !mergedBody {
			replace = store.DocumentBodyReplacement{RecordID: document.ID, CollaborationID: firstNonEmpty(document.CollaborationID, document.ID)}
		}
		input := input
		if fileCard != nil {
			input = fileCard.unjoinedInput(*document)
		}
		now := time.Now().UTC()
		if checkpoint != nil {
			now = time.UnixMilli(checkpoint.head.UpdatedAt).UTC()
		}
		if foldingBody {
			now = fold.last
		}
		before := *document
		favoritesBefore := len(data.Favorites)
		if input.Title != nil {
			// An explicit empty title clears it (the editor shows its placeholder); the slug follows.
			document.Title = strings.TrimSpace(*input.Title)
			renameDocumentSlug(document)
		}
		if input.Icon != nil {
			document.Icon = *input.Icon
		}
		if input.Color != nil {
			document.Color = *input.Color
		}
		if input.Content != nil {
			document.Content = *input.Content
		}
		if input.ContentState != nil {
			// The collaborative base state may only move forward from the
			// version the caller compacted against: a stale snapshot could
			// lack updates another editor already pruned from the log.
			// Without compaction (legacy callers) it is accepted until the
			// first compaction happened.
			accepted := input.ExpectedContentVersion == nil && document.ContentVersion == 0 || input.ExpectedContentVersion != nil && *input.ExpectedContentVersion == document.ContentVersion
			if accepted && *input.ContentState != document.ContentState {
				if checkpoint == nil && !foldingBody {
					if err := refuseFormerMemberStateMentions(data, before.ContentData, before.ContentState, *input.ContentState, firstNonEmpty(before.CollaborationID, before.ID)); err != nil {
						return err
					}
				}
				document.ContentState = *input.ContentState
				document.ContentVersion++
			}
			if accepted && input.ExpectedContentVersion != nil && len(input.DocumentUpdateIDs) > 0 {
				compactCollaborationID = document.CollaborationID
				if compactCollaborationID == "" {
					compactCollaborationID = document.ID
				}
			}
		}
		if checkpoint != nil {
			// The fence also covers receipts that changed a projection
			// while retaining the same encoded collaboration state.
			document.ContentVersion = max(before.ContentVersion+1, firstCheckpointContentVersion)
			if checkpoint.streams != nil && len(input.DocumentUpdateIDs) > 0 {
				compactCollaborationID = firstNonEmpty(document.CollaborationID, document.ID)
			}
		}
		if input.ContentData != nil {
			if checkpoint == nil && !foldingBody {
				if err := refuseFormerMemberRichMentions(data, before.ContentData, before.ContentState, input.ContentData, firstNonEmpty(before.CollaborationID, before.ID)); err != nil {
					return err
				}
			}
			document.ContentData = input.ContentData
			if fileCard != nil {
				replacedCollaborationID = startCollaborationGeneration(document)
			}
		} else if checkpoint == nil && input.Content != nil && input.ContentState == nil && *input.Content != before.Content {
			// A Markdown-only replacement (API, MCP) cannot merge into the
			// collaborative state: the editor re-reads the Markdown in a new
			// realtime generation and open editors reload.
			document.ContentData = nil
			replacedCollaborationID = startCollaborationGeneration(document)
		}
		if input.ProjectIDs != nil {
			values := normalizedStrings(*input.ProjectIDs)
			if !validateResourceIDs(data, "project", values) {
				return errInvalid
			}
			document.ProjectIDs = values
		}
		if input.TeamIDs != nil {
			values := normalizedStrings(*input.TeamIDs)
			if document.Restricted && len(before.TeamIDs) == 0 && len(values) > 0 && (!store.TeamDocumentRestrictionsAvailable || !s.documentTeamRestrictions) {
				return errDocumentTeamRestrictionUnavailable
			}
			if !validateResourceIDs(data, "team", values) {
				return errInvalid
			}
			document.TeamIDs = values
			moveDocumentTeamGrants(document, before.TeamIDs, now)
		}
		if input.IssueID != nil {
			value := strings.TrimSpace(*input.IssueID)
			if value != "" && !validateResourceIDs(data, "issue", []string{value}) {
				return errInvalid
			}
			document.IssueID = value
		}
		// Only a change of the document's links re-derives the scope it
		// inherits, so an unrelated edit never changes who can open it.
		linksChanged := input.IssueID != nil || input.ProjectIDs != nil
		if linksChanged {
			inheritDocumentTeams(data, document)
		}
		if input.SubscriberIDs != nil {
			subscribers, err := s.documentSubscriberIDs(data, *input.SubscriberIDs, before.SubscriberIDs)
			if err != nil {
				return err
			}
			document.SubscriberIDs = subscribers
		}
		if input.Favorite != nil {
			document.Favorite = *input.Favorite
			setFavoriteRecord(data, "document", document.ID, *input.Favorite)
		}
		if input.Archived != nil && *input.Archived != (document.ArchivedAt != nil) {
			if *input.Archived {
				document.ArchivedAt = &now
			} else {
				document.ArchivedAt = nil
			}
		}
		if unchangedEdit(before, *document) && len(data.Favorites) == favoritesBefore {
			// Only current values: nothing is written and the version stays.
			updated, unchanged = before, true
			return store.ErrNoMutation
		}
		unchanged = false
		// The checkpoint's base version includes any document edit from
		// the same millisecond, the precision of the checkpoint clock.
		updatesLastEditor := checkpoint == nil || now.UnixMilli() >= before.UpdatedAt.UnixMilli()
		if foldingBody {
			updatesLastEditor = !now.Before(before.UpdatedAt)
		}
		if updatesLastEditor {
			document.MarkUpdated(data.Viewer, now)
		}
		document.Version++
		var bodyRef *domain.ContentRef
		var contentChanged bool
		if checkpoint != nil && checkpoint.packed != nil {
			bodyRef, contentChanged = checkpoint.packed, checkpoint.bodyChanged
		} else if checkpoint != nil && checkpoint.inline != nil {
			bodyRef, contentChanged = &domain.ContentRef{}, checkpoint.bodyChanged
		} else {
			contentChanged = document.Title != before.Title || document.Content != before.Content || input.ContentData != nil && !jsonEqual(before.ContentData, document.ContentData)
		}
		if contentChanged {
			keepDocumentBaselineWithBody(document, before, bodyRef)
		}
		newCheckpointWindow := checkpoint != nil && len(document.Revisions) > 0 &&
			time.UnixMilli(checkpoint.head.FirstAt).Sub(document.Revisions[0].CreatedAt) >= store.DocumentCheckpointHistoryWindow
		if contentChanged && recordDocumentRevision(document, data.Viewer, now, newCheckpointWindow) {
			if checkpoint != nil {
				started := time.UnixMilli(checkpoint.head.FirstAt).UTC()
				document.Revisions[0].StartedAt = &started
			}
			if foldingBody {
				started := fold.first
				document.Revisions[0].StartedAt = &started
			}
			// One "edited" notice per editing burst (debounced per editor).
			appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentChanges, recipients: documentSubscribers(data, *document)}, now)
		}
		if foldingBody && contentChanged && len(document.Revisions) > 0 {
			for _, author := range fold.authors {
				document.Revisions[0].AuthorIDs = appendUnique(document.Revisions[0].AuthorIDs, author)
			}
		}
		if contentChanged && bodyRef == nil {
			if mentioned := newDocumentMentions(data, before.Content, before.ContentData, document.Content, document.ContentData); len(mentioned) > 0 {
				appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentMention, recipients: mentioned}, now)
			}
		}
		if input.ProjectIDs != nil && !slices.Equal(before.ProjectIDs, document.ProjectIDs) || input.TeamIDs != nil && !slices.Equal(before.TeamIDs, document.TeamIDs) || input.IssueID != nil && before.IssueID != document.IssueID {
			appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentMoved, recipients: documentSubscribers(data, *document), detail: documentDestinationName(data, *document)}, now)
		}
		if input.SubscriberIDs != nil {
			added := slices.DeleteFunc(slices.Clone(document.SubscriberIDs), func(userID string) bool { return slices.Contains(before.SubscriberIDs, userID) })
			removed := slices.DeleteFunc(slices.Clone(before.SubscriberIDs), func(userID string) bool { return slices.Contains(document.SubscriberIDs, userID) })
			appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentSubscribed, recipients: added}, now)
			appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentUnsubscribed, recipients: removed}, now)
		}
		syncDocumentProjectResources(data, *document)
		appendAudit(data, "updated", "document", document.ID, nil)
		updated = *document
		stageCollaborationWork(postCommit, workspace, document.ID, replacedCollaborationID, compactCollaborationID, input.DocumentUpdateIDs)
		return nil
	})
	store.TraceMutationStage(r.Context(), "write")
	if retryDocumentCheckpoint(r, submitted, err) {
		return current, err
	}
	if request.EditorSave && !store.MayHaveCommitted(err) &&
		(errors.Is(err, store.ErrDocumentSaveInline) || s.restartWrite(r, err)) {
		return domain.Document{}, err
	}
	if err == nil && checkpoint != nil && unchanged {
		return updated, s.store.ClearDocumentCheckpoint(r.Context(), checkpoint.head)
	}
	if err == nil {
		if mergedBody && !unchanged {
			s.broadcastDocumentBodyPatch(workspace, updated)
		}
		if replacedCollaborationID != "" {
			s.realtime.broadcastDocumentConflict(workspace, replacedCollaborationID)
		}
		if !unchanged && (input.TeamIDs != nil || input.ProjectIDs != nil || input.IssueID != nil) {
			s.realtime.invalidateDocumentAccess(workspace, updated.ID)
			store.TraceMutationStage(r.Context(), "invalidate_access")
		}
		s.queueNotificationEmails(workspace)
		store.TraceMutationStage(r.Context(), "notification_emails")
	}
	if w != nil {
		if store.MayHaveCommitted(err) || errors.Is(err, store.ErrDatabaseWriteBusy) && !errors.Is(err, store.ErrDocumentSavePendingCheckpoint) {
			writeStoreBusy(w, err)
		} else if errors.Is(err, errConflict) {
			writeVersionConflict(w, s.withDocumentVersions(r, current))
		} else if errors.Is(err, store.ErrDocumentCheckpointConflict) || errors.Is(err, store.ErrDocumentBodyGeneration) || request.EditorSave && errors.Is(err, store.ErrConcurrentWrite) {
			writeVersionConflict(w, nil)
		} else if request.EditorSave && (errors.Is(err, store.ErrAuthExpired) || errors.Is(err, store.ErrAuthInvalid)) {
			clearSessionCookie(w, r)
			writeError(w, http.StatusUnauthorized, "Your workspace session has expired")
		} else if err != nil {
			respondMutation(w, err, http.StatusOK, nil)
		} else {
			respondMutation(w, nil, http.StatusOK, s.scaleDocumentResult(r, updated))
		}
		store.TraceMutationStage(r.Context(), "respond")
	}
	return updated, err
}

// jsonEqual compares two decoded JSON values.
func jsonEqual(left, right any) bool {
	a, errA := json.Marshal(left)
	b, errB := json.Marshal(right)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

// restoreDocumentRevision makes a version the document's current state. The
// collaborative editor state starts a new generation (collaborationId):
// open editors holding the replaced Yjs history are told to reload, and the
// replaced generation's update log is dropped.
func (s *server) restoreDocumentRevision(w http.ResponseWriter, r *http.Request) {
	id, revisionID := r.PathValue("id"), r.PathValue("revisionId")
	var updated domain.Document
	var replacedCollaborationID string
	workspace := workspaceKey(r)
	directory := s.documentMemberDirectory(r)
	// Older versions' bodies are offloaded: load the one to restore before
	// taking the write lock.
	var loaded *domain.DocumentRevision
	snapshot := s.documentWorkspaceData(r)
	if document, err := documentByID(&snapshot, id); err == nil {
		if index := slices.IndexFunc(document.Revisions, func(item domain.DocumentRevision) bool { return item.ID == revisionID }); index >= 0 && len(document.Revisions[index].Offloaded) > 0 {
			revision := []domain.DocumentRevision{document.Revisions[index]}
			if err := s.store.LoadDocumentRevisionBodies(r.Context(), snapshot.Workspace.URLKey, revision); err != nil {
				writeError(w, http.StatusServiceUnavailable, "this version is temporarily unavailable")
				return
			}
			loaded = &revision[0]
		}
	}
	ctx, postCommit := store.WithPostCommitPlan(documentMutationScope(r.Context(), id), "document.revision_restored")
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "document.revision_restored", id, map[string]string{"revisionId": revisionID}, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		document, err := documentByID(data, id)
		if err != nil {
			return err
		}
		if !canEditDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
			return store.ErrAuthForbidden
		}
		index := slices.IndexFunc(document.Revisions, func(item domain.DocumentRevision) bool { return item.ID == revisionID })
		if index < 0 {
			return errNotFound
		}
		now := time.Now().UTC()
		workspace = data.Workspace.URLKey
		revision := document.Revisions[index]
		if len(revision.Offloaded) > 0 {
			if loaded == nil || loaded.ID != revision.ID || len(loaded.Offloaded) > 0 {
				return errors.New("this version's content is unavailable")
			}
			revision = *loaded
		}
		document.Title, document.Content, document.ContentData = revision.Title, revision.Content, revision.ContentData
		renameDocumentSlug(document)
		replacedCollaborationID = startCollaborationGeneration(document)
		document.Version++
		document.MarkUpdated(data.Viewer, now)
		recordDocumentRevision(document, data.Viewer, now, true)
		appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentChanges, recipients: documentSubscribers(data, *document)}, now)
		syncDocumentProjectResources(data, *document)
		appendAudit(data, "revision_restored", "document", document.ID, map[string]any{"revisionId": revisionID})
		updated = *document
		stageCollaborationWork(postCommit, workspace, document.ID, replacedCollaborationID, "", nil)
		return nil
	})
	if err == nil {
		s.realtime.broadcastDocumentConflict(workspace, replacedCollaborationID)
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteLegacyDocument(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	workspace, removedID := workspaceKey(r), id
	directory := s.documentMemberDirectory(r)
	err := s.store.MutateWorkspace(documentMutationScope(r.Context(), id), workspaceKey(r), "document.deleted", id, nil, s.documentDeleteCallback(r.Context(), id, directory, &workspace, &removedID))
	s.finishDocumentDelete(w, r, err, workspace, removedID)
}

func (s *server) documentDeleteCallback(ctx context.Context, id string, directory memberDirectory, workspace, removedID *string) func(*domain.Bootstrap) error {
	return func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Documents, func(item domain.Document) bool { return item.ID == id || item.SlugID == id })
		if index < 0 {
			if document, err := documentByID(data, id); err == nil {
				index = slices.IndexFunc(data.Documents, func(item domain.Document) bool { return item.ID == document.ID })
			}
		}
		if target := ctx.Value(agentReplayKey{}); index < 0 || target != nil && target != data.Documents[index].ID {
			return errNotFound
		}
		policy := telemetry.Begin(ctx, telemetry.DocumentWritePolicy)
		isOwner := s.requestDocumentRole(ctx, *data, data.Documents[index]) == "owner"
		policy.End()
		if !isOwner {
			return store.ErrAuthForbidden
		}
		defer telemetry.Begin(ctx, telemetry.DocumentTrashCleanup).End()
		removed := data.Documents[index]
		*workspace, *removedID = data.Workspace.URLKey, removed.ID
		if err := appendTrashWithLinks(data, "document", removed.ID, documentDisplayTitle(removed.Title), removed, captureDocumentLinks(data, removed.ID)); err != nil {
			return err
		}
		captureTrashExpiry(ctx, data.Trash[0])
		data.Documents = slices.Delete(data.Documents, index, index+1)
		removeResourcePreferences(data, "document", removed.ID)
		data.Drafts = slices.DeleteFunc(data.Drafts, func(item domain.Draft) bool { return draftBelongsToResource(item, "document", removed.ID) })
		for projectIndex := range data.Projects {
			data.Projects[projectIndex].Resources = slices.DeleteFunc(data.Projects[projectIndex].Resources, func(item domain.ProjectResource) bool { return item.ID == removed.ID })
		}
		appendDocumentNotifications(s, data, removed, documentNotice{directory: directory, kind: notificationDocumentDeleted, recipients: documentSubscribers(data, removed)}, time.Now().UTC())
		return nil
	}
}

func (s *server) finishDocumentDelete(w http.ResponseWriter, r *http.Request, err error, workspace, removedID string) {
	if err == nil {
		cleanup := telemetry.Begin(r.Context(), telemetry.DocumentTrashCleanup)
		s.realtime.revokeDeletedDocument(workspace, removedID)
		s.queueNotificationEmails(workspace)
		cleanup.End()
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

// The scoped callback checks the role in its transaction. Bind its actor
// and recipients to the same epoch and refresh both after a rollback.
func (s *server) withDocumentCommentAccess(r *http.Request, id string, write func(context.Context, memberDirectory) error) error {
	for range 2 {
		directory := s.documentMemberDirectory(r)
		ctx := documentContentScope(r.Context(), id)
		if !s.authDisabled && s.store.RecordJournalReady() {
			if directory.epoch == "" {
				return store.ErrDatabaseWriteBusy
			}
			ctx = store.WithExpectedAuthzEpoch(ctx, directory.epoch)
		}
		if err := write(ctx, directory); store.MayHaveCommitted(err) || !errors.Is(err, store.ErrResourceAccessChanged) {
			return err
		}
	}
	return store.ErrDatabaseWriteBusy
}

// Documents keep their comment threads in the same workspace comment index as
// issues. This gives standalone docs the same threaded comment semantics
// (replies, edits, reactions and deletion) without introducing a second model.
func (s *server) createDocumentComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentCreateInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Body) == "" {
		writeError(w, http.StatusBadRequest, "body is required")
		return
	}
	input.AnchorID, input.QuotedText = strings.TrimSpace(input.AnchorID), strings.TrimSpace(input.QuotedText)
	if len(input.AnchorID) > 128 || len(input.QuotedText) > 4000 || input.ParentID != nil && (input.AnchorID != "" || input.QuotedText != "") {
		writeError(w, http.StatusBadRequest, "anchorId and quotedText belong on a thread's first comment")
		return
	}
	id := r.PathValue("id")
	var created domain.Comment
	err := s.withDocumentCommentAccess(r, id, func(ctx context.Context, directory memberDirectory) error {
		return s.store.MutateWorkspace(ctx, workspaceKey(r), "document.comment_created", id, input, func(data *domain.Bootstrap) error {
			input := input
			document, err := documentByID(data, id)
			if err != nil {
				return err
			}
			if !canCommentDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
				return store.ErrAuthForbidden
			}
			comments := data.Comments[document.ID]
			rootID := ""
			if input.ParentID != nil {
				parent := slices.IndexFunc(comments, func(item domain.Comment) bool { return item.ID == *input.ParentID })
				if parent < 0 {
					return errNotFound
				}
				// Threads are one level deep: a reply to a reply joins its root.
				rootID = comments[parent].ID
				if comments[parent].ParentID != nil {
					rootID = *comments[parent].ParentID
				}
				input.ParentID = &rootID
			}
			if input.AnchorID != "" && slices.ContainsFunc(comments, func(item domain.Comment) bool { return item.AnchorID == input.AnchorID }) {
				return errConflict
			}
			if err := refuseNewFormerMemberMentions(data, nil, input.BodyData); err != nil {
				return err
			}
			now := time.Now().UTC()
			created = domain.Comment{ID: idgen.New("document_comment_"), Version: 1, Body: strings.TrimSpace(input.Body), BodyData: input.BodyData, ParentID: input.ParentID, Reactions: map[string][]string{}, CreatedAt: now, User: data.Viewer, BotActor: viewerBotActor(data, data.Viewer), AnchorID: input.AnchorID, QuotedText: input.QuotedText}
			data.Comments[document.ID] = append(comments, created)
			mentioned := commentMentionIDs(data, created)
			excerpt := notificationExcerpt(created.Body)
			quote := created.QuotedText
			audience := documentSubscribers(data, *document)
			if rootID != "" {
				watchers, muted := documentThreadAudience(data, document.ID, data.Comments[document.ID], rootID)
				audience = append(slices.DeleteFunc(audience, func(userID string) bool { return muted[userID] }), watchers...)
				if root := slices.IndexFunc(comments, func(item domain.Comment) bool { return item.ID == rootID }); root >= 0 {
					quote = comments[root].QuotedText
				}
			}
			audience = slices.DeleteFunc(audience, func(userID string) bool { return slices.Contains(mentioned, userID) })
			appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentCommentMention, recipients: mentioned, comment: &created, excerpt: excerpt, quotedText: quote}, now)
			appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentNewComment, recipients: audience, comment: &created, excerpt: excerpt, quotedText: quote}, now)
			return nil
		})
	})
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, "a thread already uses this anchor")
		return
	}
	if err == nil {
		s.queueNotificationEmails(workspaceKey(r))
	}
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateDocumentComment(w http.ResponseWriter, r *http.Request) {
	var input domain.CommentUpdateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if !commentUpdateHasBody(input) && input.Resolved == nil && input.ThreadSummary == nil {
		writeError(w, http.StatusBadRequest, "body or resolved is required")
		return
	}
	id, commentID := r.PathValue("id"), r.PathValue("commentId")
	var updated, current domain.Comment
	eventType := "document.comment_updated"
	if input.Resolved != nil && !commentUpdateHasBody(input) {
		if *input.Resolved {
			eventType = "document.comment_resolved"
		} else {
			eventType = "document.comment_unresolved"
		}
	}
	err := s.withDocumentCommentAccess(r, id, func(ctx context.Context, directory memberDirectory) error {
		return s.store.MutateWorkspace(ctx, workspaceKey(r), eventType, id, input, func(data *domain.Bootstrap) error {
			document, err := documentByID(data, id)
			if err != nil {
				return err
			}
			if !canCommentDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
				return store.ErrAuthForbidden
			}
			comments := data.Comments[document.ID]
			index := slices.IndexFunc(comments, func(item domain.Comment) bool { return item.ID == commentID })
			if index < 0 {
				return errNotFound
			}
			if commentUpdateHasBody(input) && !canModerateComment(data, comments[index]) {
				return store.ErrAuthForbidden
			}
			if input.ExpectedVersion != nil && comments[index].Version != *input.ExpectedVersion {
				current = comments[index]
				return errConflict
			}
			wasResolved := comments[index].Resolved
			summaries := false
			if len(document.TeamIDs) > 0 {
				summaries = teamResolvedThreadSummaries(data, document.TeamIDs[0])
			} else if len(document.ProjectIDs) > 0 {
				if project, projectErr := fullProjectByID(data, document.ProjectIDs[0]); projectErr == nil && len(project.TeamIDs) > 0 {
					summaries = teamResolvedThreadSummaries(data, project.TeamIDs[0])
				}
			}
			if err := refuseNewFormerMemberMentions(data, comments[index].BodyData, input.BodyData); err != nil {
				return err
			}
			changed := applyCommentPatch(&comments[index], input, comments, summaries)
			updated = comments[index]
			if !changed {
				return store.ErrNoMutation
			}
			if updated.Resolved && !wasResolved && updated.ParentID == nil {
				watchers, _ := documentThreadAudience(data, document.ID, comments, updated.ID)
				appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentThreadResolved, recipients: watchers, comment: &updated, excerpt: notificationExcerpt(updated.Body), quotedText: updated.QuotedText}, time.Now().UTC())
			}
			return nil
		})
	})
	if errors.Is(err, errConflict) {
		writeVersionConflict(w, current)
		return
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteDocumentComment(w http.ResponseWriter, r *http.Request) {
	id, commentID := r.PathValue("id"), r.PathValue("commentId")
	err := s.withDocumentCommentAccess(r, id, func(ctx context.Context, directory memberDirectory) error {
		return s.store.MutateWorkspace(ctx, workspaceKey(r), "document.comment_deleted", id, map[string]string{"commentId": commentID}, func(data *domain.Bootstrap) error {
			document, err := documentByID(data, id)
			if err != nil {
				return err
			}
			if !canCommentDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
				return store.ErrAuthForbidden
			}
			comments := data.Comments[document.ID]
			index := slices.IndexFunc(comments, func(item domain.Comment) bool { return item.ID == commentID })
			if index < 0 {
				return errNotFound
			}
			if !canModerateComment(data, comments[index]) {
				return store.ErrAuthForbidden
			}
			data.Comments[document.ID] = slices.DeleteFunc(comments, func(item domain.Comment) bool {
				return item.ID == commentID || item.ParentID != nil && *item.ParentID == commentID
			})
			return nil
		})
	})
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) toggleDocumentCommentReaction(w http.ResponseWriter, r *http.Request) {
	var input domain.ReactionInput
	if !decodeJSON(w, r, &input) || strings.TrimSpace(input.Emoji) == "" {
		writeError(w, http.StatusBadRequest, "emoji is required")
		return
	}
	id, commentID := r.PathValue("id"), r.PathValue("commentId")
	var updated domain.Comment
	err := s.withDocumentCommentAccess(r, id, func(ctx context.Context, directory memberDirectory) error {
		return s.store.MutateWorkspace(ctx, workspaceKey(r), "document.comment_reaction_toggled", id, input, func(data *domain.Bootstrap) error {
			document, err := documentByID(data, id)
			if err != nil {
				return err
			}
			if !canCommentDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
				return store.ErrAuthForbidden
			}
			index := slices.IndexFunc(data.Comments[document.ID], func(item domain.Comment) bool { return item.ID == commentID })
			if index < 0 {
				return errNotFound
			}
			comment := &data.Comments[document.ID][index]
			if comment.Reactions == nil {
				comment.Reactions = map[string][]string{}
			}
			users := comment.Reactions[input.Emoji]
			added := !slices.Contains(users, data.Viewer.ID)
			if added {
				users = append(users, data.Viewer.ID)
			} else {
				users = removeString(users, data.Viewer.ID)
			}
			if len(users) == 0 {
				delete(comment.Reactions, input.Emoji)
			} else {
				comment.Reactions[input.Emoji] = users
			}
			updated = *comment
			if added {
				appendDocumentNotifications(s, data, *document, documentNotice{directory: directory, kind: notificationDocumentCommentReaction, recipients: []string{comment.User.ID}, comment: &updated, detail: input.Emoji, excerpt: notificationExcerpt(comment.Body)}, time.Now().UTC())
			}
			return nil
		})
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) createCustomerRequest(w http.ResponseWriter, r *http.Request) {
	var input customerRequestInput
	if !decodeJSON(w, r, &input) {
		return
	}
	customerID, customerName := trimmedValue(input.CustomerID), trimmedValue(input.CustomerName)
	if customerID != "" {
		customerName = ""
	}
	body, sourceURL := trimmedValue(input.Body), trimmedValue(input.SourceURL)
	externalID, attachmentURL, ok := s.customerRequestAPIInputs(w, input)
	if !ok {
		return
	}
	if sourceURL == "" {
		sourceURL = attachmentURL
	}
	// The reference composer accepts a request with any one of a customer, a
	// body or a source: "Please select a customer, provide a request, or
	// specify a source."
	if customerID == "" && customerName == "" && externalID == "" && body == "" && sourceURL == "" {
		writeError(w, http.StatusBadRequest, "select a customer, provide a request, or specify a source")
		return
	}
	if customerName != "" && !s.allowManualCustomerEdit(w, r) {
		return
	}
	var created domain.CustomerRequest
	err := s.store.MutateWorkspaceWithAggregate(withIssueScope(r.Context(), input.IssueID), workspaceKey(r), "customer_request.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		if customerName != "" {
			customer := domain.Customer{ID: idgen.New("customer_"), Name: customerName, Status: "active", Domains: []string{}, CreatedAt: now, UpdatedAt: now}
			data.Customers = append(data.Customers, customer)
			appendAudit(data, "created", "customer", customer.ID, map[string]any{"name": customer.Name})
			customerID = customer.ID
		}
		if customerID == "" && externalID != "" {
			index := customerByExternalID(data, externalID)
			if index < 0 {
				return "", fmt.Errorf("%w: no customer has external id %q", errNotFound, externalID)
			}
			customerID = data.Customers[index].ID
		}
		if customerID != "" && !slices.ContainsFunc(data.Customers, func(item domain.Customer) bool { return item.ID == customerID }) {
			return "", errNotFound
		}
		if input.IssueID != nil && *input.IssueID != "" && !validateResourceIDs(data, "issue", []string{*input.IssueID}) {
			return "", errInvalid
		}
		if input.ProjectID != nil && *input.ProjectID != "" && !validateResourceIDs(data, "project", []string{*input.ProjectID}) {
			return "", errInvalid
		}
		source := "manual"
		if input.Source != nil && *input.Source != "" {
			source = *input.Source
		}
		created = domain.CustomerRequest{ID: idgen.New("customer_request_"), CustomerID: customerID, Body: body, Source: source, SourceURL: sourceURL, Creator: data.Viewer, Attachments: []domain.Attachment{}, CreatedAt: now, UpdatedAt: now}
		if input.IssueID != nil {
			created.IssueID = strings.TrimSpace(*input.IssueID)
		}
		if input.ProjectID != nil && created.IssueID == "" {
			created.ProjectID = strings.TrimSpace(*input.ProjectID)
		}
		if input.Priority != nil {
			created.Priority = *input.Priority
		}
		if customerExcludedFromRequests(data, created.CustomerID) {
			return "", fmt.Errorf("%w: customer domain is excluded from requests", errInvalid)
		}
		data.CustomerRequests = append([]domain.CustomerRequest{created}, data.CustomerRequests...)
		appendAudit(data, "created", "customer_request", created.ID, map[string]any{"customerId": created.CustomerID})
		return created.ID, nil
	})
	if err == nil && attachmentURL != "" && created.IssueID != "" {
		s.attachCustomerRequestLink(r, created, attachmentURL)
	}
	respondMutation(w, err, http.StatusCreated, created)
}

// customerExcludedFromRequests reports whether one of the customer's domains
// is on the workspace's excluded domains list.
func customerExcludedFromRequests(data *domain.Bootstrap, customerID string) bool {
	if customerID == "" {
		return false
	}
	for _, customer := range data.Customers {
		if customer.ID != customerID {
			continue
		}
		for _, value := range customer.Domains {
			if customerDomainMatches(value, data.WorkspaceSettings.FeatureSettings.CustomerExcludedDomains) {
				return true
			}
		}
	}
	return false
}

func trimmedValue(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func (s *server) updateCustomerRequest(w http.ResponseWriter, r *http.Request) {
	var input customerRequestInput
	if !decodeJSON(w, r, &input) {
		return
	}
	customerName := trimmedValue(input.CustomerName)
	if customerName != "" && trimmedValue(input.CustomerID) == "" && !s.allowManualCustomerEdit(w, r) {
		return
	}
	id := r.PathValue("id")
	var updated domain.CustomerRequest
	err := s.store.MutateWorkspace(withIssueScope(r.Context(), input.IssueID), workspaceKey(r), "customer_request.updated", id, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		item := &data.CustomerRequests[index]
		before, customersBefore := *item, len(data.Customers)
		now := time.Now().UTC()
		if input.CustomerID != nil || customerName != "" {
			customerID := trimmedValue(input.CustomerID)
			if customerID == "" && customerName != "" {
				customer := domain.Customer{ID: idgen.New("customer_"), Name: customerName, Status: "active", Domains: []string{}, CreatedAt: now, UpdatedAt: now}
				data.Customers = append(data.Customers, customer)
				appendAudit(data, "created", "customer", customer.ID, map[string]any{"name": customer.Name})
				customerID = customer.ID
			}
			if customerID != "" && !slices.ContainsFunc(data.Customers, func(customer domain.Customer) bool { return customer.ID == customerID }) {
				return errNotFound
			}
			if customerExcludedFromRequests(data, customerID) {
				return fmt.Errorf("%w: customer domain is excluded from requests", errInvalid)
			}
			item.CustomerID = customerID
		}
		if input.Body != nil {
			item.Body = strings.TrimSpace(*input.Body)
		}
		if input.Source != nil {
			item.Source = *input.Source
		}
		if input.SourceURL != nil {
			item.SourceURL = strings.TrimSpace(*input.SourceURL)
		}
		issueID, projectID := trimmedValue(input.IssueID), trimmedValue(input.ProjectID)
		if issueID != "" && !validateResourceIDs(data, "issue", []string{issueID}) {
			return errInvalid
		}
		if projectID != "" && !validateResourceIDs(data, "project", []string{projectID}) {
			return errInvalid
		}
		// A request belongs to an issue or, project-only, to a project: moving
		// it to one clears the other unless both are given.
		switch {
		case input.IssueID != nil && input.ProjectID != nil:
			item.IssueID, item.ProjectID = issueID, projectID
			if issueID != "" {
				item.ProjectID = ""
			}
		case input.IssueID != nil:
			item.IssueID = issueID
			if issueID != "" {
				item.ProjectID = ""
			}
		case input.ProjectID != nil:
			item.ProjectID = projectID
			if projectID != "" {
				item.IssueID = ""
			}
		}
		if input.Priority != nil {
			item.Priority = *input.Priority
		}
		if item.CustomerID == "" && item.Body == "" && item.SourceURL == "" && len(item.Attachments) == 0 {
			return fmt.Errorf("%w: select a customer, provide a request, or specify a source", errInvalid)
		}
		if unchangedEdit(before, *item) && len(data.Customers) == customersBefore {
			updated = before
			return store.ErrNoMutation
		}
		item.UpdatedAt = now
		updated = *item
		appendAudit(data, "updated", "customer_request", id, nil)
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteCustomerRequest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "customer_request.deleted", id, nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		item := data.CustomerRequests[index]
		if err := appendTrash(data, "customer_request", item.ID, item.Body, item); err != nil {
			return err
		}
		captureTrashExpiry(r.Context(), data.Trash[0])
		data.CustomerRequests = slices.Delete(data.CustomerRequests, index, index+1)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) createCustomerRequestAttachment(w http.ResponseWriter, r *http.Request) {
	limit := uploadLimit()
	form, err := openUploadForm(w, r, limit)
	if err != nil {
		writeAttachmentUploadError(w, err, limit)
		return
	}
	file, err := form.File()
	if err != nil {
		writeAttachmentUploadError(w, err, limit)
		return
	}
	defer file.Close()
	filename, contentType := file.FileName(), file.Header.Get("Content-Type")
	requestID := r.PathValue("id")
	attachmentID := idgen.New("customer_request_attachment_")
	safeName := attachmentID + "_" + filepath.Base(filename)
	storage, err := s.storage()
	if err != nil {
		markCreateReceiptRefused(w)
		writeError(w, http.StatusInternalServerError, "could not store attachment")
		return
	}
	upload, policyErr := s.checkUploadPolicy(workspaceKey(r), filename, file)
	if policyErr != nil {
		writeError(w, http.StatusForbidden, policyErr.Error())
		return
	}
	size, err := form.Store(r.Context(), storage, safeName, upload, contentType, limit)
	if err != nil {
		writeAttachmentUploadError(w, err, limit)
		return
	}
	var attachment domain.Attachment
	err = s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "customer_request.attachment_created", requestID, map[string]string{"name": filename}, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "customerRequests", ID: requestID}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool { return item.ID == requestID })
		if index < 0 {
			return errNotFound
		}
		attachment = domain.Attachment{ID: attachmentID, Title: filename, URL: "/uploads/" + safeName, ContentType: contentType, Size: size, CreatedAt: time.Now().UTC(), Creator: data.Viewer}
		data.CustomerRequests[index].Attachments = append(data.CustomerRequests[index].Attachments, attachment)
		data.CustomerRequests[index].UpdatedAt = attachment.CreatedAt
		appendAudit(data, "attachment_created", "customer_request", requestID, map[string]any{"attachmentId": attachment.ID})
		return nil
	})
	if err != nil {
		discardFailedUpload(r.Context(), storage, workspaceKey(r), safeName, err)
	}
	respondMutation(w, err, http.StatusCreated, attachment)
}

func (s *server) deleteCustomerRequestAttachment(w http.ResponseWriter, r *http.Request) {
	requestID, attachmentID := r.PathValue("id"), r.PathValue("attachmentId")
	ctx, postCommit := store.WithPostCommitPlan(r.Context(), "customer_request.attachment_deleted")
	err := s.store.MutateWorkspaceScoped(ctx, workspaceKey(r), "customer_request.attachment_deleted", requestID, map[string]string{"attachmentId": attachmentID}, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "customerRequests", ID: requestID}}}, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		index := slices.IndexFunc(data.CustomerRequests, func(item domain.CustomerRequest) bool { return item.ID == requestID })
		if index < 0 {
			return errNotFound
		}
		request := &data.CustomerRequests[index]
		attachmentIndex := slices.IndexFunc(request.Attachments, func(item domain.Attachment) bool { return item.ID == attachmentID })
		if attachmentIndex < 0 {
			return errNotFound
		}
		if key := uploadNameFromURL(request.Attachments[attachmentIndex].URL); key != "" {
			stageFileCleanup(postCommit, data.Workspace.URLKey, []string{key})
		}
		request.Attachments = slices.Delete(request.Attachments, attachmentIndex, attachmentIndex+1)
		request.UpdatedAt = time.Now().UTC()
		appendAudit(data, "attachment_deleted", "customer_request", requestID, map[string]any{"attachmentId": attachmentID})
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func applyReleaseInput(data *domain.Bootstrap, release *domain.Release, input releaseInput) error {
	return applyReleaseEdit(data, release, input, nil)
}

func applyReleaseEdit(data *domain.Bootstrap, release *domain.Release, input releaseInput, visible func(string) bool) error {
	previousStatus := release.Status
	if input.Name != nil {
		if strings.TrimSpace(*input.Name) == "" {
			return errInvalid
		}
		release.Name = strings.TrimSpace(*input.Name)
	}
	if input.Version != nil {
		release.Version = strings.TrimSpace(*input.Version)
	}
	if input.Description != nil {
		release.Description = *input.Description
	}
	if input.PipelineID != nil {
		pipelineID := strings.TrimSpace(*input.PipelineID)
		if pipelineID == "" {
			release.PipelineID, release.Stage = "", ""
		} else {
			pipeline := releasePipelineByID(data, pipelineID)
			if pipeline == nil {
				return errInvalid
			}
			release.PipelineID = pipelineID
		}
	}
	if input.Stage != nil {
		release.Stage = strings.TrimSpace(*input.Stage)
		if pipeline := releasePipelineByID(data, release.PipelineID); pipeline != nil && input.Status == nil {
			if status := pipeline.StageStatuses[release.Stage]; status != "" {
				input.Status = &status
			}
		}
	}
	if release.Stage != "" {
		pipeline := releasePipelineByID(data, release.PipelineID)
		if pipeline == nil || !slices.Contains(pipeline.Stages, release.Stage) {
			return errInvalid
		}
	}
	if input.CommitSHA != nil {
		release.CommitSHA = strings.TrimSpace(*input.CommitSHA)
	}
	if input.ReleaseNotes != nil {
		release.ReleaseNotes = *input.ReleaseNotes
	}
	if input.Status != nil {
		if !slices.Contains([]string{"planned", "inProgress", "released", "canceled"}, *input.Status) {
			return errInvalid
		}
		release.Status = *input.Status
		now := time.Now().UTC()
		if *input.Status == "inProgress" && release.StartedAt == nil {
			release.StartedAt = &now
		}
		if *input.Status == "released" {
			if release.StartedAt == nil {
				release.StartedAt = &now
			}
			if release.ReleasedAt == nil {
				release.ReleasedAt = &now
			}
		}
	}
	if input.TargetDate != nil {
		if *input.TargetDate == "" {
			release.TargetDate = nil
		} else {
			value := strings.TrimSpace(*input.TargetDate)
			if _, err := time.Parse("2006-01-02", value); err != nil {
				return errInvalid
			}
			release.TargetDate = &value
		}
	}
	if input.ProjectIDs != nil {
		values := normalizedStrings(*input.ProjectIDs)
		if !validateResourceIDs(data, "project", values) {
			return errInvalid
		}
		release.ProjectIDs = values
	}
	if input.IssueIDs != nil {
		values := normalizedStrings(*input.IssueIDs)
		if !validateResourceIDs(data, "issue", values) {
			return errInvalid
		}
		willRemainFrozen := release.StageFrozenAt != nil && (input.StageFrozen == nil || *input.StageFrozen)
		if willRemainFrozen && slices.ContainsFunc(values, func(id string) bool { return !slices.Contains(release.IssueIDs, id) }) {
			return errConflict
		}
		if visible != nil {
			if undecidedLink(release.IssueIDs, values, visible) {
				return store.ErrAuthForbidden
			}
			values = keepUnseenLinks(release.IssueIDs, values, visible, nil)
		}
		release.IssueIDs = values
	}
	if input.SubscriberIDs != nil {
		values := normalizedStrings(*input.SubscriberIDs)
		if !validateResourceIDs(data, "user", values) {
			return errInvalid
		}
		if err := refuseNewFormerMembers(data, release.SubscriberIDs, values...); err != nil {
			return err
		}
		release.SubscriberIDs = values
	}
	if input.Resources != nil {
		resources := make([]domain.ReleaseResource, 0, len(*input.Resources))
		seen := map[string]bool{}
		for index, resource := range *input.Resources {
			resource.Title, resource.URL, resource.DocumentID = strings.TrimSpace(resource.Title), strings.TrimSpace(resource.URL), strings.TrimSpace(resource.DocumentID)
			if resource.Type == "document" && resource.Title == "" {
				if document, err := documentByID(data, resource.DocumentID); err == nil {
					resource.Title = documentDisplayTitle(document.Title)
				}
			}
			// Documents attached by CI carry their markdown inline instead of a workspace document.
			ciDocument := resource.Type == "document" && resource.DocumentID == "" && strings.TrimSpace(resource.Content) != ""
			if resource.Type != "link" && resource.Type != "document" || resource.Title == "" || resource.Type == "link" && resource.URL == "" || resource.Type == "document" && !ciDocument && !validateResourceIDs(data, "document", []string{resource.DocumentID}) {
				return errInvalid
			}
			if resource.ID == "" {
				resource.ID = fmt.Sprintf("release_resource_%s_%d", idgen.Stamp(), index)
			}
			if seen[resource.ID] {
				return errInvalid
			}
			seen[resource.ID] = true
			if resource.CreatedAt.IsZero() {
				resource.CreatedAt = time.Now().UTC()
			}
			resources = append(resources, resource)
		}
		release.Resources = resources
	}
	if input.StageFrozen != nil {
		if *input.StageFrozen {
			if release.PipelineID == "" || release.Stage == "" {
				return errInvalid
			}
			if release.StageFrozenAt == nil {
				now := time.Now().UTC()
				release.StageFrozenAt = &now
			}
		} else {
			release.StageFrozenAt = nil
		}
	}
	if release.StageFrozenAt != nil && (release.PipelineID == "" || release.Stage == "") {
		return errInvalid
	}
	// Archiving an archived release keeps its original date.
	if input.Archived != nil && *input.Archived != (release.ArchivedAt != nil) {
		now := time.Now().UTC()
		if *input.Archived {
			release.ArchivedAt = &now
		} else {
			release.ArchivedAt = nil
		}
	}
	return applyReleaseSettingAutomations(data, previousStatus, release, time.Now().UTC())
}

func (s *server) createRelease(w http.ResponseWriter, r *http.Request) {
	var input releaseInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	var created domain.Release
	ctx := releaseMutationScope(r.Context(), input, func(domain.Release) bool { return false })
	err := s.store.MutateWorkspaceWithAggregate(ctx, workspaceKey(r), "release.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		if input.PipelineID != nil {
			pipeline := releasePipelineByID(data, stringValue(input.PipelineID))
			if pipeline != nil && pipeline.Type == "continuous" {
				return "", errConflict
			}
		}
		created = domain.Release{ID: idgen.New("release_"), SlugID: uniqueReleaseSlug(data, strings.TrimSpace(*input.Name), now), Name: strings.TrimSpace(*input.Name), Status: "planned", Position: nextReleasePosition(data, stringValue(input.PipelineID)), ProjectIDs: []string{}, IssueIDs: []string{}, SubscriberIDs: []string{data.Viewer.ID}, Resources: []domain.ReleaseResource{}, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now}
		if err := applyReleaseInput(data, &created, input); err != nil {
			return "", err
		}
		data.Releases = append([]domain.Release{created}, data.Releases...)
		data.ReleaseHistory = append(data.ReleaseHistory, domain.ReleaseHistory{ID: idgen.New("release_history_"), ReleaseID: created.ID, Actor: data.Viewer, Action: "created", Metadata: map[string]any{"name": created.Name}, CreatedAt: now})
		appendAudit(data, "created", "release", created.ID, map[string]any{"name": created.Name})
		// The scope already loaded every linked issue. Build the response
		// before commit so a retry never depends on a second progress read.
		if len(created.IssueIDs) > 0 {
			projection := domain.Bootstrap{Workspace: data.Workspace, Issues: data.Issues, Releases: []domain.Release{created}}
			if err := s.store.PopulateReleaseProgress(ctx, &projection); err != nil {
				return "", err
			}
			created = projection.Releases[0]
		}
		return created.ID, nil
	})
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, "continuous pipelines create releases through CI/CD integrations")
		return
	}
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateRelease(w http.ResponseWriter, r *http.Request) {
	var input releaseInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.Release
	ctx := releaseMutationScope(r.Context(), input, func(release domain.Release) bool { return release.ID == id })
	ctx, read := store.WithReleaseLinkRead(ctx)
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "release.updated", id, input, func(data *domain.Bootstrap) error {
		updated = domain.Release{}
		index := slices.IndexFunc(data.Releases, func(item domain.Release) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		before := data.Releases[index]
		previousPipelineID := data.Releases[index].PipelineID
		targetPosition := data.Releases[index].Position
		if input.PipelineID != nil && stringValue(input.PipelineID) != previousPipelineID {
			targetPosition = nextReleasePosition(data, stringValue(input.PipelineID))
		}
		var ids []string
		if input.IssueIDs != nil {
			ids = normalizedStrings(*input.IssueIDs)
		}
		view, err := s.releaseLinks(r, read, data, before.IssueIDs, ids)
		if err != nil {
			return err
		}
		if err := applyReleaseEdit(data, &data.Releases[index], input, view.issueVisible); err != nil {
			return err
		}
		if input.ProjectIDs != nil {
			// Replace only the links a read would show on this attempt.
			sent := data.Releases[index].ProjectIDs
			if undecidedLink(before.ProjectIDs, sent, view.projectVisible) {
				return store.ErrAuthForbidden
			}
			data.Releases[index].ProjectIDs = keepUnseenLinks(before.ProjectIDs, sent, view.projectVisible, nil)
		}
		if data.Releases[index].PipelineID != previousPipelineID {
			data.Releases[index].Position = targetPosition
		}
		if unchangedEdit(before, data.Releases[index]) {
			updated = view.reply(before)
			return store.ErrNoMutation
		}
		now := time.Now().UTC()
		data.Releases[index].UpdatedAt = now
		updated = view.reply(data.Releases[index])
		appendAudit(data, "updated", "release", id, nil)
		data.ReleaseHistory = append(data.ReleaseHistory, domain.ReleaseHistory{ID: idgen.New("release_history_"), ReleaseID: id, Actor: data.Viewer, Action: "updated", Metadata: map[string]any{}, CreatedAt: now})
		return nil
	})
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, "frozen release stages do not accept new issues")
		return
	}
	if err == nil {
		projection := domain.Bootstrap{Workspace: domain.Workspace{URLKey: workspaceKey(r)}, Releases: []domain.Release{updated}}
		if progressErr := s.store.PopulateReleaseProgress(r.Context(), &projection); progressErr != nil {
			err = progressErr
		} else {
			updated = projection.Releases[0]
		}
	}
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteRelease(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "release.deleted", id, nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Releases, func(item domain.Release) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		item := data.Releases[index]
		links := domain.TrashLinks{}
		captureResourcePreferences(data, "release", item.ID, &links)
		if err := appendTrashWithLinks(data, "release", item.ID, item.Name, item, links); err != nil {
			return err
		}
		data.Releases = slices.Delete(data.Releases, index, index+1)
		removeResourcePreferences(data, "release", item.ID)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func applyAskInput(data *domain.Bootstrap, ask *domain.Ask, input askInput) error {
	if input.Title != nil {
		if strings.TrimSpace(*input.Title) == "" {
			return errInvalid
		}
		ask.Title = strings.TrimSpace(*input.Title)
	}
	if input.Body != nil {
		ask.Body = *input.Body
	}
	if input.Source != nil {
		ask.Source = *input.Source
	}
	if input.TeamID != nil {
		if *input.TeamID != "" && !validateResourceIDs(data, "team", []string{*input.TeamID}) {
			return errInvalid
		}
		ask.TeamID = *input.TeamID
	}
	if input.TemplateID != nil {
		if *input.TemplateID != "" && !slices.ContainsFunc(data.IssueTemplates, func(item domain.IssueTemplate) bool { return item.ID == *input.TemplateID }) {
			return errInvalid
		}
		ask.TemplateID = *input.TemplateID
	}
	if input.IssueID != nil {
		if *input.IssueID != "" && !validateResourceIDs(data, "issue", []string{*input.IssueID}) {
			return errInvalid
		}
		ask.IssueID = *input.IssueID
	}
	return nil
}

func (s *server) createAsk(w http.ResponseWriter, r *http.Request) {
	var input askInput
	if !decodeJSON(w, r, &input) || input.Title == nil || strings.TrimSpace(*input.Title) == "" {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}
	viewer, ok := s.askTemplateAccess(w, r, input.TemplateID != nil && *input.TemplateID != "")
	if !ok {
		return
	}
	var created domain.Ask
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "ask.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		created = domain.Ask{ID: idgen.New("ask_"), Title: strings.TrimSpace(*input.Title), Source: "web", Requester: data.Viewer, Status: "pending", Approvals: []domain.AskApproval{}, CreatedAt: now, UpdatedAt: now}
		if err := applyAskInput(data, &created, input); err != nil {
			return "", err
		}
		if err := askTemplateUsable(data, viewer, created); err != nil {
			return "", err
		}
		data.Asks = append([]domain.Ask{created}, data.Asks...)
		appendAudit(data, "created", "ask", created.ID, map[string]any{"source": created.Source})
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateAsk(w http.ResponseWriter, r *http.Request) {
	var input askInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	// The template is checked again when it or the team it fills changes.
	retemplated := input.TemplateID != nil || input.TeamID != nil
	viewer, ok := s.askTemplateAccess(w, r, retemplated)
	if !ok {
		return
	}
	var updated domain.Ask
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "ask.updated", id, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Asks, func(item domain.Ask) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		before := data.Asks[index]
		if err := applyAskInput(data, &data.Asks[index], input); err != nil {
			return err
		}
		if retemplated {
			if err := askTemplateUsable(data, viewer, data.Asks[index]); err != nil {
				return err
			}
		}
		if unchangedEdit(before, data.Asks[index]) {
			updated = before
			return store.ErrNoMutation
		}
		data.Asks[index].UpdatedAt = time.Now().UTC()
		updated = data.Asks[index]
		appendAudit(data, "updated", "ask", id, nil)
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) decideAsk(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Decision string `json:"decision"`
		Note     string `json:"note"`
	}
	if !decodeJSON(w, r, &input) || !slices.Contains([]string{"approved", "rejected"}, input.Decision) {
		writeError(w, http.StatusBadRequest, "decision must be approved or rejected")
		return
	}
	id := r.PathValue("id")
	// Read now, refused only when an approval creates the issue from a
	// template (the callback below decides that).
	var viewer templateAccess
	var viewerErr error
	if input.Decision == "approved" {
		viewer, viewerErr = s.requestTemplateAccess(r)
	}
	var updated domain.Ask
	ctx, postCommit := store.WithPostCommitPlan(issueCreationScope(r.Context(), nil), "ask.decided")
	err := s.store.MutateWorkspace(ctx, workspaceKey(r), "ask.decided", id, input, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		index := slices.IndexFunc(data.Asks, func(item domain.Ask) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		ask := &data.Asks[index]
		// Approving creates the issue from the ask's template as the approver.
		if input.Decision == "approved" && ask.IssueID == "" && ask.TemplateID != "" {
			if viewerErr != nil {
				return viewerErr
			}
			if err := askTemplateUsable(data, viewer, *ask); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		approval := domain.AskApproval{ID: idgen.New("ask_approval_"), AskID: id, Approver: data.Viewer, Decision: input.Decision, Note: strings.TrimSpace(input.Note), DecidedAt: &now}
		ask.Approvals = append(ask.Approvals, approval)
		ask.Status, ask.UpdatedAt = input.Decision, now
		if input.Decision == "approved" && ask.IssueID == "" {
			issue, err := createIssueFromAsk(data, *ask, now)
			if err != nil {
				return err
			}
			ask.IssueID = issue.ID
			s.stageTriageWork(postCommit, r, data, []domain.Issue{issue})
		}
		updated = *ask
		appendAudit(data, input.Decision, "ask", id, map[string]any{"note": approval.Note})
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func createIssueFromAsk(data *domain.Bootstrap, ask domain.Ask, now time.Time) (domain.Issue, error) {
	teamID, description := ask.TeamID, ask.Body
	priority, templatePriority := 0, false
	var stateID, assigneeID, projectID string
	labelIDs := []string{}
	if ask.TemplateID != "" {
		index := slices.IndexFunc(data.IssueTemplates, func(item domain.IssueTemplate) bool { return item.ID == ask.TemplateID })
		if index < 0 {
			return domain.Issue{}, errNotFound
		}
		template := data.IssueTemplates[index]
		if teamID == "" {
			teamID = template.TeamID
		}
		if description == "" {
			description = template.Body
		}
		priority, templatePriority, stateID, assigneeID, projectID = template.Priority, true, template.StateID, template.AssigneeID, template.ProjectID
		labelIDs = slices.Clone(template.LabelIDs)
	}
	if teamID == "" && len(data.Teams) > 0 {
		teamID = data.Teams[0].ID
	}
	teamIndex := slices.IndexFunc(data.Teams, func(item domain.Team) bool { return item.ID == teamID })
	if teamIndex < 0 {
		return domain.Issue{}, errInvalid
	}
	team := data.Teams[teamIndex]
	settings := teamSettings(data, team.ID)
	if !templatePriority {
		priority = settings.DefaultPriority
	}
	state := stateForTeam(data, team.ID, stateID)
	if state == nil {
		state = stateForTeam(data, team.ID, settings.DefaultStateID)
	}
	if state == nil {
		states := statesForTeam(data, team.ID)
		if len(states) == 0 {
			return domain.Issue{}, errInvalid
		}
		state = &states[0]
	}
	number := max(data.NextIssueNumber, nextIssueNumber(data.Issues))
	issue := domain.Issue{ID: fmt.Sprintf("issue_%d", number), Version: 1, Identifier: fmt.Sprintf("%s-%d", team.Key, number), Number: number, Title: ask.Title, Description: description, Priority: priority, PriorityLabel: priorityLabel(priority), SortOrder: float64(number), CreatedAt: now, UpdatedAt: now, Team: team, State: *state, Assignee: &data.Viewer, Creator: ask.Requester, Labels: []domain.IssueLabel{}, SubscriberIDs: []string{ask.Requester.ID}, Reactions: map[string][]string{}, SubIssueIDs: []string{}, Relations: []domain.IssueRelation{}, Attachments: []domain.Attachment{}}
	update := domain.IssueUpdateInput{}
	if assigneeID != "" {
		update.AssigneeID = &assigneeID
	}
	if projectID != "" {
		update.ProjectID = &projectID
	}
	if len(labelIDs) > 0 {
		update.LabelIDs = &labelIDs
	}
	if _, err := applyUpdate(data, &issue, update); err != nil {
		return domain.Issue{}, err
	}
	applySLARules(data, &issue, now)
	data.Issues = append([]domain.Issue{issue}, data.Issues...)
	appendActivity(data, issue.ID, "issue.created_from_ask", data.Viewer, map[string]string{"askId": ask.ID})
	return issue, nil
}

func (s *server) deleteAsk(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "ask.deleted", id, nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Asks, func(item domain.Ask) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		item := data.Asks[index]
		if err := appendTrash(data, "ask", item.ID, item.Title, item); err != nil {
			return err
		}
		data.Asks = slices.Delete(data.Asks, index, index+1)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) listProjectTemplates(w http.ResponseWriter, r *http.Request) {
	if s.store.BoundedMetadataEnabled() {
		s.listBoundedProjectTemplates(w, r)
		return
	}
	data, ok := s.store.BootstrapFor(workspaceKey(r))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	writeJSON(w, http.StatusOK, data.ProjectTemplates)
}

func applyProjectTemplateInput(data *domain.Bootstrap, template *domain.ProjectTemplate, input projectTemplateInput) error {
	if input.Name != nil {
		if strings.TrimSpace(*input.Name) == "" {
			return errInvalid
		}
		template.Name = strings.TrimSpace(*input.Name)
	}
	if input.ProjectName != nil {
		template.ProjectName = strings.TrimSpace(*input.ProjectName)
	}
	if input.TemplateDescription != nil {
		template.TemplateDescription = strings.TrimSpace(*input.TemplateDescription)
	}
	if input.Description != nil {
		template.Description = *input.Description
	}
	if input.Summary != nil {
		template.Summary = *input.Summary
	}
	if input.Icon != nil {
		template.Icon = *input.Icon
	}
	if input.Color != nil {
		template.Color = *input.Color
	}
	if input.StatusID != nil {
		if *input.StatusID != "" && !slices.ContainsFunc(data.ProjectStatuses, func(item domain.ProjectStatus) bool { return item.ID == *input.StatusID }) {
			return errInvalid
		}
		template.StatusID = *input.StatusID
	}
	if input.Priority != nil {
		if *input.Priority < 0 || *input.Priority > 4 {
			return errInvalid
		}
		template.Priority = *input.Priority
	}
	if input.TeamIDs != nil {
		values := normalizedStrings(*input.TeamIDs)
		if !validateResourceIDs(data, "team", values) {
			return errInvalid
		}
		template.TeamIDs = values
	}
	if input.LabelIDs != nil {
		values := normalizedStrings(*input.LabelIDs)
		labels := labelsByIDForResource(data, values, "project")
		if len(labels) != len(values) || !validLabelGroupSelection(data, labels) {
			return errInvalid
		}
		template.LabelIDs = values
	}
	if input.LeadID != nil {
		if *input.LeadID != "" && userByID(data, *input.LeadID) == nil {
			return errInvalid
		}
		template.LeadID = *input.LeadID
	}
	if input.MemberIDs != nil {
		values := normalizedStrings(*input.MemberIDs)
		if !validateResourceIDs(data, "user", values) {
			return errInvalid
		}
		template.MemberIDs = values
	}
	if input.DependencyIDs != nil {
		values := normalizedStrings(*input.DependencyIDs)
		if !validateResourceIDs(data, "project", values) {
			return errInvalid
		}
		template.DependencyIDs = values
	}
	if input.InitiativeIDs != nil {
		values := normalizedStrings(*input.InitiativeIDs)
		if !validateResourceIDs(data, "initiative", values) {
			return errInvalid
		}
		template.InitiativeIDs = values
	}
	if input.IssueIDs != nil {
		values := normalizedStrings(*input.IssueIDs)
		if !validateResourceIDs(data, "issue", values) {
			return errInvalid
		}
		template.IssueIDs = values
	}
	if input.Milestones != nil {
		milestones := make([]domain.TemplateMilestone, 0, len(*input.Milestones))
		for index, milestone := range *input.Milestones {
			milestone.Name = strings.TrimSpace(milestone.Name)
			milestone.Description = strings.TrimSpace(milestone.Description)
			if milestone.Name == "" {
				return errInvalid
			}
			if strings.TrimSpace(milestone.ID) == "" {
				milestone.ID = fmt.Sprintf("template_milestone_%s_%d", idgen.Stamp(), index)
			}
			milestones = append(milestones, milestone)
		}
		template.Milestones = milestones
	}
	if input.DependencyRelations != nil {
		relations, err := normalizeProjectTemplateDependencyRelations(data, *input.DependencyRelations)
		if err != nil {
			return err
		}
		template.DependencyRelations = relations
		template.DependencyIDs = projectTemplateBlockedByIDs(relations)
	} else if input.DependencyIDs != nil && len(template.DependencyRelations) > 0 {
		// Legacy writers send only the blocked-by list: keep the template's
		// blocking relations next to it.
		template.DependencyRelations = mergeProjectTemplateBlockedBy(template.DependencyRelations, template.DependencyIDs)
	}
	if input.Issues != nil {
		issues, err := normalizeProjectTemplateIssues(data, template, *input.Issues)
		if err != nil {
			return err
		}
		template.Issues = issues
	} else if input.Milestones != nil {
		// Template issues keep only milestones the template still has.
		pruneProjectTemplateIssueMilestones(template)
	}
	if input.Visibility != nil {
		if !slices.Contains([]string{"workspace", "teams"}, *input.Visibility) {
			return errInvalid
		}
		template.Visibility = *input.Visibility
	}
	if input.VisibilityTeamID != nil {
		if *input.VisibilityTeamID != "" && !validateResourceIDs(data, "team", []string{*input.VisibilityTeamID}) {
			return errInvalid
		}
		template.VisibilityTeamID = *input.VisibilityTeamID
		template.Visibility = "workspace"
		if *input.VisibilityTeamID != "" {
			template.Visibility = "teams"
		}
	}
	return nil
}

func (s *server) createProjectTemplate(w http.ResponseWriter, r *http.Request) {
	var input projectTemplateInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	var created domain.ProjectTemplate
	err := s.store.MutateWorkspaceWithAggregate(projectTemplateScope(r.Context(), input.IssueIDs, ""), workspaceKey(r), "project_template.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		created = domain.ProjectTemplate{ID: idgen.New("project_template_"), Name: strings.TrimSpace(*input.Name), Color: "#5e6ad2", TeamIDs: []string{}, LabelIDs: []string{}, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now}
		if err := applyProjectTemplateInput(data, &created, input); err != nil {
			return "", err
		}
		data.ProjectTemplates = append([]domain.ProjectTemplate{created}, data.ProjectTemplates...)
		appendAudit(data, "created", "project_template", created.ID, nil)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateProjectTemplate(w http.ResponseWriter, r *http.Request) {
	var input projectTemplateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.ProjectTemplate
	err := s.store.MutateWorkspace(projectTemplateScope(r.Context(), input.IssueIDs, ""), workspaceKey(r), "project_template.updated", id, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.ProjectTemplates, func(item domain.ProjectTemplate) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		before := data.ProjectTemplates[index]
		if err := applyProjectTemplateInput(data, &data.ProjectTemplates[index], input); err != nil {
			return err
		}
		if unchangedEdit(before, data.ProjectTemplates[index]) {
			updated = before
			return store.ErrNoMutation
		}
		data.ProjectTemplates[index].UpdatedAt = time.Now().UTC()
		updated = data.ProjectTemplates[index]
		appendAudit(data, "updated", "project_template", id, nil)
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteProjectTemplate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "project_template.deleted", id, nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "projectTemplates", ID: id}}}, func(data *domain.Bootstrap) error {
		before := len(data.ProjectTemplates)
		data.ProjectTemplates = slices.DeleteFunc(data.ProjectTemplates, func(item domain.ProjectTemplate) bool { return item.ID == id })
		if before == len(data.ProjectTemplates) {
			return errNotFound
		}
		appendAudit(data, "deleted", "project_template", id, nil)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func applySLARuleInput(data *domain.Bootstrap, rule *domain.SLARule, input slaRuleInput) error {
	if input.Name != nil {
		if strings.TrimSpace(*input.Name) == "" {
			return errInvalid
		}
		rule.Name = strings.TrimSpace(*input.Name)
	}
	if input.TeamIDs != nil {
		values := normalizedStrings(*input.TeamIDs)
		if !validateResourceIDs(data, "team", values) {
			return errInvalid
		}
		rule.TeamIDs = values
	}
	if input.Filters != nil {
		rule.Filters = input.Filters
	}
	if input.Action != nil {
		if *input.Action != domain.SLAActionAdd && *input.Action != domain.SLAActionRemove {
			return errInvalid
		}
		rule.Action = *input.Action
	}
	if input.TargetMinutes != nil {
		if *input.TargetMinutes < 1 {
			return errInvalid
		}
		rule.TargetMinutes = *input.TargetMinutes
	}
	if input.PauseStatuses != nil {
		rule.PauseStatuses = normalizedStrings(*input.PauseStatuses)
	}
	if input.BusinessHours != nil {
		rule.BusinessHours = *input.BusinessHours
	}
	if input.Enabled != nil {
		rule.Enabled = *input.Enabled
	}
	return nil
}

func (s *server) createSLARule(w http.ResponseWriter, r *http.Request) {
	var input slaRuleInput
	if !decodeJSON(w, r, &input) || input.Name == nil || strings.TrimSpace(*input.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	var created domain.SLARule
	err := s.store.MutateWorkspaceWithAggregate(slaRuleScope(r.Context(), "", input), workspaceKey(r), "sla_rule.created", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		created = domain.SLARule{ID: idgen.New("sla_rule_"), Name: strings.TrimSpace(*input.Name), TeamIDs: []string{}, Filters: map[string]any{}, Action: domain.SLAActionAdd, TargetMinutes: 1440, PauseStatuses: []string{}, Enabled: true, CreatedAt: now, UpdatedAt: now}
		if err := applySLARuleInput(data, &created, input); err != nil {
			return "", err
		}
		// A new rule goes last: rules are evaluated top to bottom, so it never takes
		// an issue from a rule the workspace already relies on.
		data.SLARules = append(data.SLARules, created)
		for index := range data.Issues {
			applySLARules(data, &data.Issues[index], now)
		}
		appendAudit(data, "created", "sla_rule", created.ID, nil)
		return created.ID, nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateSLARule(w http.ResponseWriter, r *http.Request) {
	var input slaRuleInput
	if !decodeJSON(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	var updated domain.SLARule
	err := s.store.MutateWorkspace(slaRuleScope(r.Context(), id, input), workspaceKey(r), "sla_rule.updated", id, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.SLARules, func(item domain.SLARule) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		before := data.SLARules[index]
		if err := applySLARuleInput(data, &data.SLARules[index], input); err != nil {
			return err
		}
		if unchangedEdit(before, data.SLARules[index]) {
			updated = before
			return store.ErrNoMutation
		}
		data.SLARules[index].UpdatedAt = time.Now().UTC()
		updated = data.SLARules[index]
		for issueIndex := range data.Issues {
			applySLARules(data, &data.Issues[issueIndex], time.Now().UTC())
		}
		appendAudit(data, "updated", "sla_rule", id, nil)
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

// reorderSLARules saves the order of the rules. Rules are evaluated top to bottom, so
// the order decides which rule an issue that matches several of them follows.
func (s *server) reorderSLARules(w http.ResponseWriter, r *http.Request) {
	var input struct {
		IDs []string `json:"ids"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	scope := store.WithMutationScope(r.Context(), store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		if !slaEnabled(&data) {
			return store.MutationScope{}
		}
		return slaIssueScope(data, data.SLARules)
	}})
	var ordered []domain.SLARule
	err := s.store.MutateWorkspace(scope, workspaceKey(r), "sla_rule.reordered", "workspace", input, func(data *domain.Bootstrap) error {
		if len(input.IDs) != len(data.SLARules) || !allUniqueStrings(input.IDs) {
			return errInvalid
		}
		next := make([]domain.SLARule, 0, len(input.IDs))
		for _, id := range input.IDs {
			index := slices.IndexFunc(data.SLARules, func(rule domain.SLARule) bool { return rule.ID == id })
			if index < 0 {
				return errInvalid
			}
			next = append(next, data.SLARules[index])
		}
		if slices.EqualFunc(next, data.SLARules, func(a, b domain.SLARule) bool { return a.ID == b.ID }) {
			ordered = data.SLARules
			return store.ErrNoMutation
		}
		data.SLARules, ordered = next, next
		now := time.Now().UTC()
		for issueIndex := range data.Issues {
			applySLARules(data, &data.Issues[issueIndex], now)
		}
		appendAudit(data, "reordered", "sla_rule", "workspace", nil)
		return nil
	})
	respondMutation(w, err, http.StatusOK, ordered)
}

func (s *server) deleteSLARule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "sla_rule.deleted", id, nil, func(data *domain.Bootstrap) error {
		before := len(data.SLARules)
		data.SLARules = slices.DeleteFunc(data.SLARules, func(item domain.SLARule) bool { return item.ID == id })
		if before == len(data.SLARules) {
			return errNotFound
		}
		data.IssueSLAs = slices.DeleteFunc(data.IssueSLAs, func(item domain.IssueSLA) bool { return item.RuleID == id })
		appendAudit(data, "deleted", "sla_rule", id, nil)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func slaMatches(rule domain.SLARule, issue domain.Issue) bool {
	return rule.Matches(issue)
}

// slaWinner is the rule that decides the issue's SLA: the first enabled rule, in list
// order, that the issue matches. It is nil when no rule matches.
func slaWinner(rules []domain.SLARule, issue domain.Issue) *domain.SLARule {
	for index := range rules {
		if slaMatches(rules[index], issue) {
			return &rules[index]
		}
	}
	return nil
}

func newIssueSLA(data *domain.Bootstrap, issue domain.Issue, rule domain.SLARule, now time.Time) domain.IssueSLA {
	value := domain.IssueSLA{ID: idgen.New("issue_sla_"), IssueID: issue.ID, RuleID: rule.ID, StartedAt: now, DueAt: slaDeadline(data, issue, rule, now, rule.TargetMinutes), RemainingMinutes: rule.TargetMinutes, Status: "active"}
	if slices.Contains(rule.PauseStatuses, issue.State.ID) || slices.Contains(rule.PauseStatuses, issue.State.Type) {
		value.PausedAt, value.Status = &now, "paused"
	}
	return value
}

func applySLARules(data *domain.Bootstrap, issue *domain.Issue, now time.Time) {
	if !slaEnabled(data) {
		return
	}
	winner := slaWinner(data.SLARules, *issue)
	for _, rule := range data.SLARules {
		index := -1
		for i, item := range data.IssueSLAs {
			if item.IssueID != issue.ID || item.RuleID != rule.ID {
				continue
			}
			if index < 0 {
				index = i
			} else if item.Status == "active" && now.After(item.DueAt) {
				// Only the first clock for this rule owns lifecycle events.
				data.IssueSLAs[i].Status = "removed"
			}
		}
		// Only the winning rule keeps an SLA on the issue, and only when it adds one.
		matches := winner != nil && winner.ID == rule.ID && !rule.Removes()
		if !matches {
			if index >= 0 && data.IssueSLAs[index].Status != "completed" {
				data.IssueSLAs[index].Status = "removed"
			}
			continue
		}
		if index >= 0 && data.IssueSLAs[index].Status == "removed" {
			// The issue matches again after its SLA was taken away (for example it was
			// escalated back), so the clock starts over.
			restarted := newIssueSLA(data, *issue, rule, now)
			restarted.ID = data.IssueSLAs[index].ID
			data.IssueSLAs[index] = restarted
			recordSLAEvent(data, issue.ID, data.IssueSLAs[index].ID, "started", now)
			if data.IssueSLAs[index].Status == "paused" {
				recordSLAEvent(data, issue.ID, data.IssueSLAs[index].ID, "paused", now)
			}
			continue
		}
		if index < 0 {
			value := newIssueSLA(data, *issue, rule, now)
			data.IssueSLAs = append(data.IssueSLAs, value)
			recordSLAEvent(data, issue.ID, value.ID, "started", now)
			if value.Status == "paused" {
				recordSLAEvent(data, issue.ID, value.ID, "paused", now)
			}
			continue
		}
		sla := &data.IssueSLAs[index]
		paused := slices.Contains(rule.PauseStatuses, issue.State.ID) || slices.Contains(rule.PauseStatuses, issue.State.Type)
		if paused && sla.PausedAt == nil {
			if rule.BusinessHours {
				sla.RemainingMinutes = businessMinutes(now, sla.DueAt, slaTimezone(data, *issue), slaWorkWeek(data))
			}
			sla.PausedAt, sla.Status = &now, "paused"
			recordSLAEvent(data, issue.ID, sla.ID, "paused", now)
		}
		if !paused && sla.PausedAt != nil {
			minutes := int(now.Sub(*sla.PausedAt).Minutes())
			sla.PausedMinutes += max(0, minutes)
			if rule.BusinessHours {
				sla.DueAt = slaDeadline(data, *issue, rule, now, sla.RemainingMinutes)
			} else {
				sla.DueAt = sla.DueAt.Add(time.Duration(max(0, minutes)) * time.Minute)
			}
			sla.PausedAt, sla.Status = nil, "active"
			recordSLAEvent(data, issue.ID, sla.ID, "resumed", now)
		}
		if issue.State.Type == "completed" || issue.State.Type == "canceled" {
			if sla.CompletedAt == nil {
				sla.CompletedAt, sla.Status = &now, "completed"
				recordSLAEvent(data, issue.ID, sla.ID, "completed", now)
			}
			continue
		}
		if sla.PausedAt == nil {
			sla.RemainingMinutes = int(sla.DueAt.Sub(now).Minutes())
			if rule.BusinessHours {
				sla.RemainingMinutes = businessMinutes(now, sla.DueAt, slaTimezone(data, *issue), slaWorkWeek(data))
			}
			if now.After(sla.DueAt) {
				sla.Status = "breached"
				if sla.BreachedAt != nil {
					continue
				}
				sla.BreachedAt = &now
				recordSLAEvent(data, issue.ID, sla.ID, "breached", now)
				activity := appendActivity(data, issue.ID, "issue.sla_breached", data.Viewer, map[string]string{"slaId": sla.ID, "ruleId": rule.ID})
				appendIssueNotifications(data, *issue, activity, nil)
			}
		}
	}
}

func recordSLAEvent(data *domain.Bootstrap, issueID, slaID, eventType string, now time.Time) {
	data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: fmt.Sprintf("sla_event_%s_%d", idgen.Stamp(), len(data.SLAEvents)), IssueID: issueID, SLAID: slaID, Type: eventType, CreatedAt: now})
}

func (s *server) updateProjectUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var input map[string]any
	if !decodeJSON(w, r, &input) {
		return
	}
	var result map[string]any
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "project_update_settings.updated", "project_update_settings", input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "settings", ID: "projectUpdates"}}}, func(data *domain.Bootstrap) error {
		current, _ := data.Settings["projectUpdates"].(map[string]any)
		if current == nil {
			current = map[string]any{}
		}
		before := jsonSnapshot(current)
		for key, value := range input {
			current[key] = value
		}
		result = current
		if _, stored := data.Settings["projectUpdates"]; stored && unchangedJSON(before, current) {
			return store.ErrNoMutation
		}
		data.Settings["projectUpdates"] = current
		appendAudit(data, "updated", "project_update_settings", "workspace", input)
		return nil
	})
	respondMutation(w, err, http.StatusOK, result)
}

func (s *server) updateSLASettings(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Enabled  *bool   `json:"enabled"`
		WorkWeek *string `json:"workWeek"`
	}
	if !decodeJSON(w, r, &input) || (input.Enabled == nil && input.WorkWeek == nil) {
		writeError(w, http.StatusBadRequest, "enabled or workWeek is required")
		return
	}
	if input.WorkWeek != nil && *input.WorkWeek != slaWorkWeekMonFri && *input.WorkWeek != slaWorkWeekSunThu {
		writeError(w, http.StatusBadRequest, "workWeek must be monFri or sunThu")
		return
	}
	var result map[string]any
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "sla_settings.updated", "workspace", input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "settings", ID: "sla"}}}, func(data *domain.Bootstrap) error {
		if data.Settings == nil {
			data.Settings = map[string]any{}
		}
		result = map[string]any{"enabled": slaEnabled(data), "workWeek": slaWorkWeek(data)}
		if input.Enabled != nil {
			result["enabled"] = *input.Enabled
		}
		if input.WorkWeek != nil {
			result["workWeek"] = *input.WorkWeek
		}
		if stored, ok := data.Settings["sla"]; ok && unchangedJSON(jsonSnapshot(stored), result) {
			return store.ErrNoMutation
		}
		data.Settings["sla"] = result
		appendAudit(data, "updated", "sla_settings", "workspace", result)
		return nil
	})
	respondMutation(w, err, http.StatusOK, result)
}

func (s *server) createDraft(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var input draftInput
	if !decodeJSON(w, r, &input) {
		return
	}
	s.withColdMetadataRequest(w, r, "server/advanced_features.go:createDraft", "draft.created", func(repo *store.SQLiteStore, request *http.Request) {
		s.createDraftWithStore(w, request, repo, input)
	})
}

// draftWithClientKey finds the draft a create with a client key repeats: the
// same user's draft with the same key, type and resource (and, for a comment,
// the same parent kind). The key is generated by one composer for one draft,
// so drafts of other users, workspaces (each has its own data), resources,
// draft types or composers never match, and a create without a key never does.
func draftWithClientKey(drafts []domain.Draft, item domain.Draft) int {
	if item.ClientKey == "" {
		return -1
	}
	return slices.IndexFunc(drafts, func(existing domain.Draft) bool {
		return existing.ClientKey == item.ClientKey && existing.UserID == item.UserID && existing.Type == item.Type && existing.ResourceID == item.ResourceID && draftParentType(existing) == draftParentType(item)
	})
}

// draftParentType is the kind of resource a comment draft comments on ("" for other drafts).
func draftParentType(item domain.Draft) string {
	if item.Type != "comment" {
		return ""
	}
	if value, ok := item.Metadata["resourceType"].(string); ok && strings.TrimSpace(value) != "" {
		return normalizeDraftType(value)
	}
	return "issue"
}

func (s *server) updateDraft(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var input draftInput
	if !decodeJSON(w, r, &input) {
		return
	}
	s.withColdMetadataRequest(w, r, "server/advanced_features.go:updateDraft", "draft.updated", func(repo *store.SQLiteStore, request *http.Request) {
		s.updateDraftWithStore(w, request, repo, input)
	})
}

func applyDraftInput(item *domain.Draft, input draftInput) {
	if input.Type != nil {
		item.Type = normalizeDraftType(*input.Type)
	}
	if input.ResourceID != nil {
		item.ResourceID = strings.TrimSpace(*input.ResourceID)
	}
	if input.Title != nil {
		item.Title = *input.Title
	}
	if input.Body != nil {
		item.Body = *input.Body
	}
	if input.ContentData != nil {
		item.ContentData = input.ContentData
	}
	if input.Metadata != nil {
		// Older issue editors omit answers even when saving the same form.
		template, _ := item.Metadata["templateId"].(string)
		answers := item.Metadata["formValues"]
		item.Metadata = input.Metadata
		if _, sent := input.Metadata["formValues"]; !sent && item.Type == "issue" && answers != nil &&
			template != "" && input.Metadata["templateId"] == template {
			item.Metadata = maps.Clone(input.Metadata)
			item.Metadata["formValues"] = answers
		}
	}
	if input.ClientKey != nil && strings.TrimSpace(*input.ClientKey) != "" {
		item.ClientKey = strings.TrimSpace(*input.ClientKey)
	}
}

// normalizeDraftType keeps the public API tolerant of the entity-style names
// emitted by clients while storing one canonical value for filtering and UI.
func normalizeDraftType(value string) string {
	switch strings.TrimSpace(value) {
	case "projectUpdate":
		return "project_update"
	case "initiativeUpdate":
		return "initiative_update"
	case "customerNeed":
		return "customer_need"
	case "pullRequestComment":
		return "pull_request_comment"
	default:
		return strings.TrimSpace(value)
	}
}

func draftBelongsToResource(item domain.Draft, resourceType, resourceID string) bool {
	if item.ResourceID != resourceID {
		return false
	}
	if item.Type == resourceType {
		return true
	}
	if item.Type != "comment" {
		return false
	}
	parentType := "issue"
	if value, ok := item.Metadata["resourceType"].(string); ok && strings.TrimSpace(value) != "" {
		parentType = normalizeDraftType(value)
	}
	switch parentType {
	case "project_update":
		parentType = "project"
	case "initiative_update":
		parentType = "initiative"
	case "customer_need":
		parentType = "customer"
	case "pull_request_comment":
		parentType = "review"
	}
	return parentType == resourceType
}

func validateDraftResource(data *domain.Bootstrap, item domain.Draft, exists func(*domain.Bootstrap, string, string) bool) error {
	if !slices.Contains([]string{"issue", "comment", "document", "loop", "project_update", "initiative_update", "customer_need", "pull_request_comment"}, item.Type) {
		return fmt.Errorf("%w: unsupported draft type", errInvalid)
	}
	if len(item.Title) > 512 || len(item.Body) > 1<<20 {
		return fmt.Errorf("%w: draft content is too large", errInvalid)
	}
	if item.Type == "comment" {
		parentType := "issue"
		if value, ok := item.Metadata["resourceType"].(string); ok && strings.TrimSpace(value) != "" {
			parentType = normalizeDraftType(value)
		}
		if parentType == "project_update" {
			parentType = "project"
		} else if parentType == "initiative_update" {
			parentType = "initiative"
		} else if parentType == "customer_need" {
			parentType = "customer"
		} else if parentType == "pull_request_comment" {
			parentType = "review"
		}
		if item.ResourceID == "" || !exists(data, parentType, item.ResourceID) {
			return fmt.Errorf("%w: comment draft requires a valid parent resource", errInvalid)
		}
	}
	if item.Type == "project_update" && (item.ResourceID == "" || !exists(data, "project", item.ResourceID)) {
		return fmt.Errorf("%w: project update draft requires a project", errInvalid)
	}
	if item.Type == "initiative_update" && (item.ResourceID == "" || !exists(data, "initiative", item.ResourceID)) {
		return fmt.Errorf("%w: initiative update draft requires an initiative", errInvalid)
	}
	if item.Type == "customer_need" && (item.ResourceID == "" || !exists(data, "customer", item.ResourceID)) {
		return fmt.Errorf("%w: customer request draft requires a customer", errInvalid)
	}
	if item.Type == "pull_request_comment" && (item.ResourceID == "" || !exists(data, "review", item.ResourceID)) {
		return fmt.Errorf("%w: pull request comment draft requires a review", errInvalid)
	}
	resourceType := item.Type
	if item.Type == "project_update" {
		resourceType = "project"
	} else if item.Type == "initiative_update" {
		resourceType = "initiative"
	} else if item.Type == "customer_need" {
		resourceType = "customer"
	} else if item.Type == "pull_request_comment" {
		resourceType = "review"
	}
	if item.ResourceID != "" && item.Type != "comment" && item.Type != "project_update" && item.Type != "initiative_update" && item.Type != "customer_need" && item.Type != "pull_request_comment" && !exists(data, resourceType, item.ResourceID) {
		return fmt.Errorf("%w: draft resource does not exist", errInvalid)
	}
	return nil
}

func (s *server) deleteDraft(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if query := r.URL.Query(); query.Has("updatedAt") {
		r = r.WithContext(store.WithDraftRevisions(r.Context(), map[string]string{id: query.Get("updatedAt")}))
	}
	ctx := store.WithScopedSelectionWrite(r.Context())
	err := s.store.MutateWorkspaceScoped(ctx, workspaceKey(r), "draft.deleted", id, nil, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "drafts", ID: id}}}, func(data *domain.Bootstrap) error {
		before := len(data.Drafts)
		data.Drafts = slices.DeleteFunc(data.Drafts, func(item domain.Draft) bool { return item.ID == id && item.UserID == data.Viewer.ID })
		if before == len(data.Drafts) {
			return errNotFound
		}
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) deleteAllDrafts(w http.ResponseWriter, r *http.Request) {
	var input struct{ Revisions map[string]string }
	if r.ContentLength != 0 && !decodeJSON(w, r, &input) {
		return
	}
	payload := map[string][]string{}
	err := s.store.MutateWorkspace(store.WithDraftRevisions(r.Context(), input.Revisions), workspaceKey(r), "drafts.deleted", "all", payload, func(data *domain.Bootstrap) error {
		viewerID := data.Viewer.ID
		for _, item := range data.Drafts {
			if revision, shown := input.Revisions[item.ID]; shown && item.UserID == viewerID && revision != item.UpdatedAt.Format(time.RFC3339Nano) {
				return errConflict
			}
		}
		deleted := []string{}
		data.Drafts = slices.DeleteFunc(data.Drafts, func(item domain.Draft) bool {
			_, shown := input.Revisions[item.ID]
			if item.UserID != viewerID || input.Revisions != nil && !shown {
				return false
			}
			deleted = append(deleted, item.ID)
			return true
		})
		payload["draftIds"] = deleted
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func resourceExists(data *domain.Bootstrap, kind, id string) bool {
	switch kind {
	case "issue":
		return validateResourceIDs(data, "issue", []string{id})
	case "project":
		return validateResourceIDs(data, "project", []string{id})
	case "team":
		return slices.ContainsFunc(data.Teams, func(item domain.Team) bool { return item.ID == id && item.RetiredAt == nil })
	case "triage":
		// A team's Triage page (the reference app's "Favorite page"); the id is the team id.
		return slices.ContainsFunc(data.Teams, func(item domain.Team) bool { return item.ID == id && item.RetiredAt == nil })
	case "document":
		return slices.ContainsFunc(data.Documents, func(item domain.Document) bool { return item.ID == id })
	case "label":
		return slices.ContainsFunc(data.Labels, func(item domain.IssueLabel) bool { return item.ID == id && item.ArchivedAt == nil })
	case "cycle":
		return slices.ContainsFunc(data.Cycles, func(item domain.Cycle) bool { return item.ID == id })
	case "release":
		return slices.ContainsFunc(data.Releases, func(item domain.Release) bool { return item.ID == id })
	case "release_pipeline":
		return slices.ContainsFunc(data.ReleasePipelines, func(item domain.ReleasePipeline) bool { return item.ID == id })
	case "customer":
		return slices.ContainsFunc(data.Customers, func(item domain.Customer) bool { return item.ID == id })
	case "initiative":
		return slices.ContainsFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == id })
	case "review":
		return slices.ContainsFunc(data.Reviews, func(item domain.CodeReview) bool { return item.ID == id || item.SlugID == id })
	case "view":
		return slices.ContainsFunc(data.SavedViews, func(item domain.SavedView) bool { return item.ID == id })
	case "dashboard":
		return slices.ContainsFunc(settingCollection[domain.Dashboard](*data, dashboardsSettingsKey), func(item domain.Dashboard) bool { return item.ID == id })
	}
	return false
}

// resourceFavoriteFlag reads the flag setResourceFavoriteFlag writes; a kind
// without one always reads as set.
func resourceFavoriteFlag(data *domain.Bootstrap, kind, id string) bool {
	switch kind {
	case "review":
		if index := reviewIndex(*data, id); index >= 0 {
			return data.Reviews[index].Favorite
		}
	case "document":
		if index := slices.IndexFunc(data.Documents, func(item domain.Document) bool { return item.ID == id }); index >= 0 {
			return data.Documents[index].Favorite
		}
	case "cycle":
		if index := slices.IndexFunc(data.Cycles, func(item domain.Cycle) bool { return item.ID == id }); index >= 0 {
			return data.Cycles[index].Favorite
		}
	case "initiative":
		if index := slices.IndexFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == id }); index >= 0 {
			return data.Initiatives[index].Favorite
		}
	case "view":
		if index := slices.IndexFunc(data.SavedViews, func(item domain.SavedView) bool { return item.ID == id }); index >= 0 {
			return data.SavedViews[index].Favorite
		}
	}
	return true
}

func setResourceFavoriteFlag(data *domain.Bootstrap, kind, id string, favorite bool) {
	switch kind {
	case "review":
		if index := reviewIndex(*data, id); index >= 0 {
			data.Reviews[index].Favorite = favorite
		}
	case "document":
		if index := slices.IndexFunc(data.Documents, func(item domain.Document) bool { return item.ID == id }); index >= 0 {
			data.Documents[index].Favorite = favorite
		}
	case "cycle":
		if index := slices.IndexFunc(data.Cycles, func(item domain.Cycle) bool { return item.ID == id }); index >= 0 {
			data.Cycles[index].Favorite = favorite
		}
	case "initiative":
		if index := slices.IndexFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == id }); index >= 0 {
			data.Initiatives[index].Favorite = favorite
		}
	case "view":
		if index := slices.IndexFunc(data.SavedViews, func(item domain.SavedView) bool { return item.ID == id }); index >= 0 {
			data.SavedViews[index].Favorite = favorite
		}
	}
}

func removeResourcePreferences(data *domain.Bootstrap, kind, id string) {
	data.Favorites = slices.DeleteFunc(data.Favorites, func(item domain.Favorite) bool {
		return item.ResourceType == kind && item.ResourceID == id
	})
	data.Subscriptions = slices.DeleteFunc(data.Subscriptions, func(item domain.Subscription) bool {
		return item.ResourceType == kind && item.ResourceID == id
	})
}

// favoriteTabs lists the page tabs that can be favorited on their own, by
// resource type (the reference app's Favorite.pipelineTab: "releases" | "releaseNotes",
// which Flow routes as "changelog").
var favoriteTabs = map[string][]string{
	"release_pipeline": {"releases", "changelog"},
}

// favoriteTab reads the optional ?tab= of a favorite request. Empty is the
// resource's root favorite; a tab must be one the resource type offers.
func favoriteTab(r *http.Request, kind string) (string, error) {
	tab := strings.TrimSpace(r.URL.Query().Get("tab"))
	if tab == "" {
		return "", nil
	}
	if !slices.Contains(favoriteTabs[kind], tab) {
		return "", fmt.Errorf("%w: unsupported favorite tab %q for %s", errInvalid, tab, kind)
	}
	return tab, nil
}

func isViewerFavorite(data *domain.Bootstrap, kind, id, tab string) func(domain.Favorite) bool {
	return func(item domain.Favorite) bool {
		return item.UserID == data.Viewer.ID && item.ResourceType == kind && item.ResourceID == id && item.Tab == tab
	}
}

// setFavoriteRecord toggles the viewer's root favorite of a resource; tab
// favorites of the same resource are left alone.
func setFavoriteRecord(data *domain.Bootstrap, kind, id string, favorite bool) {
	setFavoriteTabRecord(data, kind, id, "", favorite)
}

func setFavoriteTabRecord(data *domain.Bootstrap, kind, id, tab string, favorite bool) {
	index := slices.IndexFunc(data.Favorites, isViewerFavorite(data, kind, id, tab))
	if !favorite {
		if index >= 0 {
			data.Favorites = append(data.Favorites[:index], data.Favorites[index+1:]...)
		}
		return
	}
	if index >= 0 {
		return
	}
	now := time.Now().UTC()
	position := 0.0
	for _, item := range data.Favorites {
		if item.UserID == data.Viewer.ID && item.FolderID == "" && item.Position <= position {
			position = item.Position - 1
		}
	}
	data.Favorites = append(data.Favorites, domain.Favorite{ID: idgen.New("favorite_"), UserID: data.Viewer.ID, ResourceType: kind, ResourceID: id, Tab: tab, Position: position, CreatedAt: now})
}

func favoriteMutationPayload(kind, tab string) map[string]string {
	if tab == "" {
		return map[string]string{"type": kind}
	}
	return map[string]string{"type": kind, "tab": tab}
}

func (s *server) addFavorite(w http.ResponseWriter, r *http.Request) {
	kind, id := r.PathValue("type"), r.PathValue("id")
	tab, err := favoriteTab(r, kind)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.checkPreferenceIssue(r); err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	var created domain.Favorite
	err = s.store.MutateWorkspace(r.Context(), workspaceKey(r), "favorite.added", id, favoriteMutationPayload(kind, tab), func(data *domain.Bootstrap) error {
		if kind != "issue" && !resourceExists(data, kind, id) {
			return errNotFound
		}
		if kind == "document" {
			document, _ := documentByID(data, id)
			if document == nil || s.requestDocumentRole(r.Context(), *data, *document) == "none" {
				return store.ErrAuthForbidden
			}
		}
		flagged := tab != "" || resourceFavoriteFlag(data, kind, id)
		if tab == "" {
			setResourceFavoriteFlag(data, kind, id, true)
		}
		matches := isViewerFavorite(data, kind, id, tab)
		if index := slices.IndexFunc(data.Favorites, matches); index >= 0 {
			created = data.Favorites[index]
			if flagged {
				// Favoriting a favorite writes nothing.
				return store.ErrNoMutation
			}
			return nil
		}
		setFavoriteTabRecord(data, kind, id, tab, true)
		if index := slices.IndexFunc(data.Favorites, matches); index >= 0 {
			created = data.Favorites[index]
		}
		return nil
	})
	if err == nil && tab == "" {
		if exists, checkErr := s.store.TeamDefaultFavoriteExists(r.Context(), workspaceKey(r), kind, id); checkErr == nil && exists {
			_ = s.store.SetTeamDefaultFavoriteOverride(r.Context(), workspaceKey(r), requestActor(s, r).ID, kind, id, false)
		}
	}
	respondMutation(w, err, http.StatusOK, created)
}

func (s *server) removeFavorite(w http.ResponseWriter, r *http.Request) {
	kind, id := r.PathValue("type"), r.PathValue("id")
	tab, err := favoriteTab(r, kind)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	err = s.store.MutateWorkspace(r.Context(), workspaceKey(r), "favorite.removed", id, favoriteMutationPayload(kind, tab), func(data *domain.Bootstrap) error {
		if kind == "document" {
			document, _ := documentByID(data, id)
			if document == nil || s.requestDocumentRole(r.Context(), *data, *document) == "none" {
				return store.ErrAuthForbidden
			}
		}
		// Without a tab only the root favorite goes; tab favorites stay.
		if tab == "" {
			setResourceFavoriteFlag(data, kind, id, false)
		}
		data.Favorites = slices.DeleteFunc(data.Favorites, isViewerFavorite(data, kind, id, tab))
		return nil
	})
	if err == nil && tab == "" {
		if exists, checkErr := s.store.TeamDefaultFavoriteExists(r.Context(), workspaceKey(r), kind, id); checkErr == nil && exists {
			_ = s.store.SetTeamDefaultFavoriteOverride(r.Context(), workspaceKey(r), requestActor(s, r).ID, kind, id, true)
		}
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

type favoriteUpdateInput struct {
	FolderID *string  `json:"folderId,omitempty"`
	Position *float64 `json:"position,omitempty"`
}

func (s *server) updateFavorite(w http.ResponseWriter, r *http.Request) {
	kind, id := r.PathValue("type"), r.PathValue("id")
	tab, err := favoriteTab(r, kind)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var input favoriteUpdateInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Position != nil && (math.IsNaN(*input.Position) || math.IsInf(*input.Position, 0)) {
		writeError(w, http.StatusBadRequest, "position must be finite")
		return
	}
	var updated domain.Favorite
	err = s.store.MutateWorkspace(r.Context(), workspaceKey(r), "favorite.updated", id, input, func(data *domain.Bootstrap) error {
		if kind == "document" {
			document, _ := documentByID(data, id)
			if document == nil || s.requestDocumentRole(r.Context(), *data, *document) == "none" {
				return store.ErrAuthForbidden
			}
		}
		index := slices.IndexFunc(data.Favorites, isViewerFavorite(data, kind, id, tab))
		if index < 0 {
			return errNotFound
		}
		before := data.Favorites[index]
		if input.FolderID != nil {
			folderID := strings.TrimSpace(*input.FolderID)
			if folderID != "" && !slices.ContainsFunc(data.FavoriteFolders, func(folder domain.FavoriteFolder) bool {
				return folder.ID == folderID && folder.UserID == data.Viewer.ID
			}) {
				return errNotFound
			}
			data.Favorites[index].FolderID = folderID
		}
		if input.Position != nil {
			data.Favorites[index].Position = *input.Position
		}
		updated = data.Favorites[index]
		if unchangedEdit(before, updated) {
			return store.ErrNoMutation
		}
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

type favoriteFolderInput struct {
	Name     *string  `json:"name,omitempty"`
	Position *float64 `json:"position,omitempty"`
}

func (s *server) createFavoriteFolder(w http.ResponseWriter, r *http.Request) {
	var input favoriteFolderInput
	if !decodeJSON(w, r, &input) || input.Name == nil {
		return
	}
	name := strings.TrimSpace(*input.Name)
	if name == "" || len([]rune(name)) > 80 {
		writeError(w, http.StatusBadRequest, "folder name is required and must not exceed 80 characters")
		return
	}
	var created domain.FavoriteFolder
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "favorite_folder.created", "", input, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		position := 0.0
		for _, folder := range data.FavoriteFolders {
			if folder.UserID == data.Viewer.ID && folder.Position >= position {
				position = folder.Position + 1
			}
		}
		created = domain.FavoriteFolder{ID: idgen.New("favorite_folder_"), UserID: data.Viewer.ID, Name: name, Position: position, CreatedAt: now, UpdatedAt: now}
		data.FavoriteFolders = append(data.FavoriteFolders, created)
		return nil
	})
	respondMutation(w, err, http.StatusCreated, created)
}

func (s *server) updateFavoriteFolder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var input favoriteFolderInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Position != nil && (math.IsNaN(*input.Position) || math.IsInf(*input.Position, 0)) {
		writeError(w, http.StatusBadRequest, "position must be finite")
		return
	}
	var updated domain.FavoriteFolder
	err := s.store.MutateWorkspaceScoped(r.Context(), workspaceKey(r), "favorite_folder.updated", id, input, store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "favoriteFolders", ID: id}}}, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.FavoriteFolders, func(folder domain.FavoriteFolder) bool { return folder.ID == id && folder.UserID == data.Viewer.ID })
		if index < 0 {
			return errNotFound
		}
		before := data.FavoriteFolders[index]
		if input.Name != nil {
			name := strings.TrimSpace(*input.Name)
			if name == "" || len([]rune(name)) > 80 {
				return fmt.Errorf("%w: folder name is required and must not exceed 80 characters", errInvalid)
			}
			data.FavoriteFolders[index].Name = name
		}
		if input.Position != nil {
			data.FavoriteFolders[index].Position = *input.Position
		}
		if unchangedEdit(before, data.FavoriteFolders[index]) {
			updated = before
			return store.ErrNoMutation
		}
		data.FavoriteFolders[index].UpdatedAt = time.Now().UTC()
		updated = data.FavoriteFolders[index]
		return nil
	})
	respondMutation(w, err, http.StatusOK, updated)
}

func (s *server) deleteFavoriteFolder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "favorite_folder.deleted", id, nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.FavoriteFolders, func(folder domain.FavoriteFolder) bool { return folder.ID == id && folder.UserID == data.Viewer.ID })
		if index < 0 {
			return errNotFound
		}
		position := 0.0
		for _, favorite := range data.Favorites {
			if favorite.UserID == data.Viewer.ID && favorite.FolderID == "" && favorite.Position >= position {
				position = favorite.Position + 1
			}
		}
		for favoriteIndex := range data.Favorites {
			if data.Favorites[favoriteIndex].UserID == data.Viewer.ID && data.Favorites[favoriteIndex].FolderID == id {
				data.Favorites[favoriteIndex].FolderID = ""
				data.Favorites[favoriteIndex].Position = position
				position++
			}
		}
		data.FavoriteFolders = append(data.FavoriteFolders[:index], data.FavoriteFolders[index+1:]...)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func (s *server) addSubscription(w http.ResponseWriter, r *http.Request) {
	kind, id := r.PathValue("type"), r.PathValue("id")
	if err := s.checkPreferenceIssue(r); err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	var input domain.SubscriptionMutationInput
	if r.ContentLength > 0 && !decodeJSON(w, r, &input) {
		return
	}
	var created domain.Subscription
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "subscription.added", id, map[string]string{"type": kind}, func(data *domain.Bootstrap) error {
		if kind != "issue" && !resourceExists(data, kind, id) {
			return errNotFound
		}
		if kind == "document" {
			document, _ := documentByID(data, id)
			if document == nil || !canCommentDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
				return store.ErrAuthForbidden
			}
		}
		documentSubscribers := func() int {
			if document, err := documentByID(data, id); kind == "document" && err == nil {
				return len(document.SubscriberIDs)
			}
			return 0
		}
		subscribersBefore := documentSubscribers()
		setDocumentSubscription(data, kind, id, data.Viewer.ID, true)
		index := slices.IndexFunc(data.Subscriptions, func(item domain.Subscription) bool {
			return item.UserID == data.Viewer.ID && item.ResourceType == kind && item.ResourceID == id
		})
		if index >= 0 {
			before := data.Subscriptions[index]
			if input.Events == nil && len(data.Subscriptions[index].Events) == 0 {
				// A subscribe without events on a record that only held opt-outs
				// (a Pulse unsubscribe) subscribes to everything again; left as
				// is it would still read as "not subscribed".
				data.Subscriptions[index].OptOutEvents = nil
			}
			if input.Events != nil {
				data.Subscriptions[index].Events = slices.Clone(*input.Events)
				// Choosing Pulse updates again lifts an earlier explicit opt-out.
				if slices.Contains(*input.Events, pulseSubscriptionEvent) {
					data.Subscriptions[index].OptOutEvents = slices.DeleteFunc(slices.Clone(data.Subscriptions[index].OptOutEvents), func(event string) bool { return event == pulseSubscriptionEvent })
					if len(data.Subscriptions[index].OptOutEvents) == 0 {
						data.Subscriptions[index].OptOutEvents = nil
					}
				}
			}
			created = data.Subscriptions[index]
			if unchangedEdit(before, created) && documentSubscribers() == subscribersBefore {
				// Subscribing a subscriber with the same events writes nothing.
				return store.ErrNoMutation
			}
			return nil
		}
		now := time.Now().UTC()
		created = domain.Subscription{ID: idgen.New("subscription_"), UserID: data.Viewer.ID, ResourceType: kind, ResourceID: id, CreatedAt: now}
		if input.Events != nil {
			created.Events = slices.Clone(*input.Events)
		}
		data.Subscriptions = append(data.Subscriptions, created)
		return nil
	})
	respondMutation(w, err, http.StatusOK, created)
}

// removeSubscription is the generic unsubscribe. The Pulse choices on the
// record are separate (PUT/DELETE /api/pulse/subscriptions): an explicit Pulse
// subscribe survives as events ["pulse"], and a Pulse opt-out survives as a
// record with no events. A kept record is returned (200); 204 means the
// record is gone.
func (s *server) removeSubscription(w http.ResponseWriter, r *http.Request) {
	kind, id := r.PathValue("type"), r.PathValue("id")
	var kept *domain.Subscription
	err := s.store.MutateWorkspace(r.Context(), workspaceKey(r), "subscription.removed", id, map[string]string{"type": kind}, func(data *domain.Bootstrap) error {
		if kind == "document" {
			document, _ := documentByID(data, id)
			if document == nil || !canCommentDocument(s.requestDocumentRole(r.Context(), *data, *document)) {
				return store.ErrAuthForbidden
			}
		}
		setDocumentSubscription(data, kind, id, data.Viewer.ID, false)
		kept = nil
		for index := range data.Subscriptions {
			item := &data.Subscriptions[index]
			if item.UserID != data.Viewer.ID || item.ResourceType != kind || item.ResourceID != id {
				continue
			}
			pulse := slices.Contains(item.Events, pulseSubscriptionEvent)
			item.Events = nil
			if pulse {
				item.Events = []string{pulseSubscriptionEvent}
			}
			if pulse || len(item.OptOutEvents) > 0 {
				copied := *item
				kept = &copied
			}
		}
		data.Subscriptions = slices.DeleteFunc(data.Subscriptions, func(item domain.Subscription) bool {
			return item.UserID == data.Viewer.ID && item.ResourceType == kind && item.ResourceID == id && len(item.Events) == 0 && len(item.OptOutEvents) == 0
		})
		return nil
	})
	if err == nil && kept != nil {
		writeJSON(w, http.StatusOK, kept)
		return
	}
	respondMutation(w, err, http.StatusNoContent, nil)
}

func setDocumentSubscription(data *domain.Bootstrap, kind, id, userID string, subscribed bool) {
	if kind != "document" {
		return
	}
	index := slices.IndexFunc(data.Documents, func(item domain.Document) bool { return item.ID == id })
	if index < 0 {
		return
	}
	if subscribed {
		if !slices.Contains(data.Documents[index].SubscriberIDs, userID) {
			data.Documents[index].SubscriberIDs = append(data.Documents[index].SubscriberIDs, userID)
		}
		return
	}
	data.Documents[index].SubscriberIDs = slices.DeleteFunc(data.Documents[index].SubscriberIDs, func(id string) bool { return id == userID })
}

func (s *server) restoreTrashEntry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.restoreBoundedTrashDocument(w, r, id) {
		return
	}
	editors, accessErr := s.issueEditors(r)
	ctx := r.Context()
	if accessErr == nil {
		ctx, accessErr = editors.bind(r)
	}
	var restored any
	projectExists := errors.New("This project has already been restored")
	ctx, read := store.WithReleaseLinkRead(ctx)
	err := s.store.MutateWorkspace(trashRestoreScope(ctx, id), workspaceKey(r), "trash.restored", id, nil, func(data *domain.Bootstrap) error {
		restored = nil
		index := slices.IndexFunc(data.Trash, func(item domain.TrashEntry) bool { return item.ID == id })
		if index < 0 {
			return errNotFound
		}
		entry := data.Trash[index]
		hidden := store.TrashHidden(*data)
		if hidden(entry) || apiKeyTrashOutsideScope(r, *data, entry) {
			return store.ErrAuthForbidden
		}
		incompatibleLabel := func(id string) bool {
			label := labelByID(data, id)
			return label == nil || labelResourceType(*label) != entry.ResourceType
		}
		switch entry.ResourceType {
		case "document":
			var value domain.Document
			if json.Unmarshal(entry.Payload, &value) != nil {
				return errInvalid
			}
			if !adminMayRestoreDocument(s, r, *data, value) && (value.Creator.ID != data.Viewer.ID || s.requestDocumentRole(r.Context(), *data, value) != "owner") {
				return store.ErrAuthForbidden
			}
			restored = restoreTrashedDocument(data, entry, value)
		case "release":
			var value domain.Release
			if json.Unmarshal(entry.Payload, &value) != nil {
				return errInvalid
			}
			if slices.ContainsFunc(data.Releases, func(item domain.Release) bool { return item.ID == value.ID }) || value.PipelineID != "" && releasePipelineByID(data, value.PipelineID) == nil {
				return errConflict
			}
			data.Releases = append([]domain.Release{value}, data.Releases...)
			if entry.Links != nil {
				restoreResourcePreferences(data, entry.Links)
			}
			view, err := s.releaseLinks(r, read, data, value.IssueIDs)
			if err != nil {
				return err
			}
			restored = view.reply(value)
		case "release_pipeline":
			var value domain.ReleasePipeline
			if json.Unmarshal(entry.Payload, &value) != nil {
				return errInvalid
			}
			if releasePipelineByID(data, value.ID) != nil {
				return errConflict
			}
			data.ReleasePipelines = append([]domain.ReleasePipeline{value}, data.ReleasePipelines...)
			if entry.Links != nil {
				// The releases deleted with the pipeline come back with it.
				restoredReleases := []string{}
				for _, trashed := range data.Trash {
					if trashed.ResourceType != "release" || !slices.Contains(entry.Links.PipelineReleaseIDs, trashed.ResourceID) {
						continue
					}
					var release domain.Release
					if json.Unmarshal(trashed.Payload, &release) != nil || release.PipelineID != value.ID || slices.ContainsFunc(data.Releases, func(item domain.Release) bool { return item.ID == release.ID }) {
						continue
					}
					data.Releases = append(data.Releases, release)
					if trashed.Links != nil {
						restoreResourcePreferences(data, trashed.Links)
					}
					restoredReleases = append(restoredReleases, trashed.ID)
				}
				data.Trash = slices.DeleteFunc(data.Trash, func(item domain.TrashEntry) bool { return slices.Contains(restoredReleases, item.ID) })
				restoreResourcePreferences(data, entry.Links)
			}
			restored = publicReleasePipeline(value)
		case "ask":
			var value domain.Ask
			if json.Unmarshal(entry.Payload, &value) != nil {
				return errInvalid
			}
			data.Asks = append([]domain.Ask{value}, data.Asks...)
			restored = value
		case "customer_request":
			var value domain.CustomerRequest
			if json.Unmarshal(entry.Payload, &value) != nil {
				return errInvalid
			}
			if value.CustomerID != "" && !slices.ContainsFunc(data.Customers, func(item domain.Customer) bool { return item.ID == value.CustomerID }) {
				return errConflict
			}
			data.CustomerRequests = append([]domain.CustomerRequest{value}, data.CustomerRequests...)
			restored = value
		case "customer":
			if err := manualCustomerEditAllowed(r.Context(), data); err != nil {
				return err
			}
			var value domain.Customer
			if json.Unmarshal(entry.Payload, &value) != nil {
				return errInvalid
			}
			data.Customers = append([]domain.Customer{value}, data.Customers...)
			restoreCustomerLinks(data, value.ID, entry.Links)
			restored = value
		case "issue":
			if accessErr != nil {
				return accessErr
			}
			issue, err := s.restoreTrashedIssue(data, entry, editors)
			if err != nil {
				return err
			}
			// Sub-issues deleted with the issue come back with it, parents
			// before their children (the trash lists newer entries first).
			cascaded := []string{}
			for _, child := range slices.Clone(data.Trash) {
				if child.ResourceType != "issue" || child.Links == nil || child.Links.DeletedWithIssueID != issue.ID || hidden(child) || apiKeyTrashOutsideScope(r, *data, child) {
					continue
				}
				if _, err := s.restoreTrashedIssue(data, child, editors); errors.Is(err, store.ErrAuthForbidden) {
					continue
				} else if err != nil {
					return err
				}
				cascaded = append(cascaded, child.ID)
			}
			data.Trash = slices.DeleteFunc(data.Trash, func(item domain.TrashEntry) bool { return slices.Contains(cascaded, item.ID) })
			if index := issueIndexByID(data, issue.ID); index >= 0 {
				issue = data.Issues[index]
			}
			// Return only visible links, without changing the links saved for other readers.
			hiddenIssue := func(id string) bool {
				if id == "" || id == issue.ID {
					return false
				}
				target, err := issueByID(data, id)
				return err != nil || !editors.allow(s, *target, data.Issues, "viewer")
			}
			if issue.ParentID != nil && hiddenIssue(*issue.ParentID) {
				issue.ParentID = nil
			}
			issue.SubIssueIDs = slices.DeleteFunc(slices.Clone(issue.SubIssueIDs), hiddenIssue)
			issue.SuggestedRelatedIDs = slices.DeleteFunc(slices.Clone(issue.SuggestedRelatedIDs), hiddenIssue)
			issue.Relations = slices.DeleteFunc(slices.Clone(issue.Relations), func(link domain.IssueRelation) bool {
				return hiddenIssue(link.IssueID) || hiddenIssue(link.RelatedIssueID)
			})
			restored = issue
		case "project":
			var value deletedProjectPayload
			if json.Unmarshal(entry.Payload, &value) != nil {
				return errInvalid
			}
			if _, err := fullProjectByID(data, value.Project.ID); err == nil {
				return projectExists
			}
			value.Project.LabelIDs = slices.DeleteFunc(value.Project.LabelIDs, incompatibleLabel)
			store.OmitProjectProgress(&value.Project)
			// A project deleted before slugs carried a stable suffix gets one.
			value.Project.SlugID, value.Project.PreviousSlugIDs, _ = domain.StableSlug(value.Project.ID, value.Project.Name, value.Project.SlugID, value.Project.PreviousSlugIDs)
			data.Projects = append([]domain.Project{value.Project}, data.Projects...)
			data.ProjectUpdates[value.Project.ID] = value.Updates
			restoreProjectLinks(data, value.Project, entry.Links)
			// The restored project's list decides: an initiative can have lost
			// its half since the delete. The initiatives' lists give nothing
			// back to the project.
			store.CompleteInitiativeLinks(data, 0, func(projectID, _ string) bool { return projectID == value.Project.ID })
			restored = value.Project
		case "initiative":
			var value deletedInitiativePayload
			if json.Unmarshal(entry.Payload, &value) != nil {
				return errInvalid
			}
			value.Initiative.LabelIDs = slices.DeleteFunc(value.Initiative.LabelIDs, incompatibleLabel)
			value.Initiative.SlugID, value.Initiative.PreviousSlugIDs, _ = domain.StableSlug(value.Initiative.ID, value.Initiative.Name, value.Initiative.SlugID, value.Initiative.PreviousSlugIDs)
			data.Initiatives = append([]domain.Initiative{value.Initiative}, data.Initiatives...)
			data.InitiativeUpdates[value.Initiative.ID] = value.Updates
			restoreInitiativeLinks(data, value.Initiative.ID, entry.Links)
			if initiative, err := initiativeByID(data, value.Initiative.ID); err == nil {
				value.Initiative = *initiative
			}
			restored = value.Initiative
		case "loop":
			var value domain.Loop
			if json.Unmarshal(entry.Payload, &value) != nil {
				return errInvalid
			}
			if slices.ContainsFunc(data.Loops, func(item domain.Loop) bool { return item.ID == value.ID }) {
				return errConflict
			}
			// The schedule restarts from now rather than catching up on runs missed while deleted.
			value.NextRunAt = nil
			data.Loops = append(data.Loops, value)
			if entry.Links != nil {
				for _, version := range entry.Links.LoopVersions {
					if !slices.ContainsFunc(data.LoopVersions, func(item domain.LoopVersion) bool { return item.ID == version.ID }) {
						data.LoopVersions = append(data.LoopVersions, version)
					}
				}
			}
			restored = value
		default:
			return errInvalid
		}
		data.Trash = slices.DeleteFunc(data.Trash, func(item domain.TrashEntry) bool { return item.ID == id })
		appendAudit(data, "restored", entry.ResourceType, entry.ResourceID, nil)
		return nil
	})
	if errors.Is(err, projectExists) {
		writeError(w, http.StatusConflict, projectExists.Error())
		return
	}
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, "resource cannot be restored until its dependencies are available")
		return
	}
	s.respondRestore(w, r, err, restored)
}

// trashedDocumentOwners lists the documents (and their collaboration
// generations) among trash entries, so purging also drops their comment
// threads and collaboration update logs.
func trashedDocumentOwners(entries []domain.TrashEntry, keep func(domain.TrashEntry) bool) (ids, collaborationIDs []string) {
	for _, entry := range entries {
		if entry.ResourceType != "document" || !keep(entry) {
			continue
		}
		var document domain.Document
		if json.Unmarshal(entry.Payload, &document) != nil || document.ID == "" {
			continue
		}
		ids = append(ids, document.ID)
		collaborationIDs = appendUnique(collaborationIDs, document.ID)
		if document.CollaborationID != "" {
			collaborationIDs = appendUnique(collaborationIDs, document.CollaborationID)
		}
	}
	return ids, collaborationIDs
}

func (s *server) purgeTrashEntry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	inScope := func(entry domain.TrashEntry) bool { return entry.ID == id }
	scope := store.WithMutationScope(r.Context(), store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		documentIDs, _ := trashedDocumentOwners(data.Trash, inScope)
		return store.MutationScope{Resources: documentIDs}
	}})
	scope, postCommit := store.WithPostCommitPlan(scope, "trash.purged")
	err := s.store.MutateWorkspace(scope, workspaceKey(r), "trash.purged", id, nil, func(data *domain.Bootstrap) error {
		postCommit.Reset()
		index := slices.IndexFunc(data.Trash, inScope)
		if index < 0 {
			return errNotFound
		}
		entry := data.Trash[index]
		if store.TrashHidden(*data)(entry) || apiKeyTrashOutsideScope(r, *data, entry) {
			return store.ErrAuthForbidden
		}
		if entry.ResourceType == "document" {
			var document domain.Document
			if json.Unmarshal(entry.Payload, &document) != nil || document.ID == "" {
				return errInvalid
			}
			if s.requestDocumentRole(r.Context(), *data, deletedDocumentPolicy(*data, document)) != "owner" {
				return store.ErrAuthForbidden
			}
		}
		documentIDs, collaborationIDs := trashedDocumentOwners(data.Trash, inScope)
		for _, documentID := range documentIDs {
			delete(data.Comments, documentID)
		}
		purgedLoopIDs, purgedUploads := trashedLoopIDs(data.Trash, inScope), trashedUploads(data.Trash, inScope)
		data.Trash = slices.DeleteFunc(data.Trash, inScope)
		appendAudit(data, "purged", "trash", id, nil)
		stageTrashCleanup(postCommit, data.Workspace.URLKey, collaborationIDs, purgedLoopIDs, purgedUploads, documentIDs...)
		return nil
	})
	respondMutation(w, err, http.StatusNoContent, nil)
}

func parseImportFile(filename string, reader io.Reader) (string, []string, []map[string]string, error) {
	if strings.HasSuffix(strings.ToLower(filename), ".json") {
		decoder := json.NewDecoder(io.LimitReader(reader, 20<<20))
		token, err := decoder.Token()
		if err != nil || token != json.Delim('[') {
			return "", nil, nil, errInvalid
		}
		headers := []string{}
		rows := []map[string]string{}
		for decoder.More() {
			if len(rows) >= 5000 {
				return "", nil, nil, fmt.Errorf("imports are limited to 5000 rows")
			}
			var item map[string]any
			if err := decoder.Decode(&item); err != nil {
				return "", nil, nil, err
			}
			row := map[string]string{}
			for key, value := range item {
				if !slices.Contains(headers, key) {
					headers = append(headers, key)
				}
				row[key] = store.StripNUL(fmt.Sprint(value))
			}
			rows = append(rows, row)
		}
		if _, err := decoder.Token(); err != nil {
			return "", nil, nil, err
		}
		sort.Strings(headers)
		return "json", headers, rows, nil
	}
	csvReader := csv.NewReader(io.LimitReader(reader, 20<<20))
	headers, err := csvReader.Read()
	if err != nil {
		return "", nil, nil, errInvalid
	}
	rows := []map[string]string{}
	for {
		record, err := csvReader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, nil, err
		}
		if len(rows) >= 5000 {
			return "", nil, nil, fmt.Errorf("imports are limited to 5000 rows")
		}
		row := map[string]string{}
		for index, header := range headers {
			if index < len(record) {
				row[header] = store.StripNUL(record[index])
			}
		}
		rows = append(rows, row)
	}
	return "csv", headers, rows, nil
}

func (s *server) previewImport(w http.ResponseWriter, r *http.Request) {
	const sizeHint = "Upload a file of 20 MiB or less."
	r.Body = http.MaxBytesReader(w, r.Body, 21<<20)
	if err := r.ParseMultipartForm(21 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, apiErrorInvalidInput, sizeHint)
			return
		}
		writeError(w, http.StatusBadRequest, "invalid import file")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "file is required")
		return
	}
	defer file.Close()
	if header.Size > 20<<20 {
		writeAPIError(w, http.StatusRequestEntityTooLarge, apiErrorInvalidInput, sizeHint)
		return
	}
	format, headers, rows, err := parseImportFile(header.Filename, file)
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not parse import file")
		return
	}
	if len(rows) > 5000 {
		writeError(w, http.StatusBadRequest, "imports are limited to 5000 rows")
		return
	}
	var created domain.ImportJob
	err = s.store.MutateWorkspaceWithAggregate(r.Context(), workspaceKey(r), "import.previewed", map[string]any{"filename": header.Filename, "rows": len(rows)}, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		created = domain.ImportJob{ID: idgen.New("import_"), UserID: data.Viewer.ID, Filename: header.Filename, Format: format, Status: "mapping", Headers: headers, Rows: rows, RowsTotal: len(rows), Checkpoint: 0, Mapping: map[string]string{}, Errors: []string{}, RowErrors: []domain.ImportRowError{}, CreatedAt: now, UpdatedAt: now}
		data.ImportJobs = append([]domain.ImportJob{created}, data.ImportJobs...)
		appendAudit(data, "previewed", "import", created.ID, map[string]any{"filename": created.Filename, "rows": len(rows)})
		return created.ID, nil
	})
	if err == nil {
		_, searchChars := s.store.ImportWriteLimits()
		s.importSizes.remember(created, searchChars)
	}
	respondBudgetedMutation(w, err, http.StatusCreated, created, importSizeAdvice(len(rows)))
}

func importSizeAdvice(rows int) string {
	if rows == 1 {
		return "Shorten the row and upload it again."
	}
	return "Upload a smaller file."
}

const importTimeout = 30 * time.Minute

type importCommitInput struct {
	Mapping map[string]string `json:"mapping"`
	TeamID  string            `json:"teamId"`
}

// commitImport acknowledges quickly and processes rows in a background worker.
// The worker uses a detached context so a browser closing the mapping dialog
// cannot abort a job that was already accepted.
func (s *server) commitImport(w http.ResponseWriter, r *http.Request) {
	select {
	case s.importSlots <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusTooManyRequests, "Import workers are busy; retry shortly")
		return
	}
	release := true
	defer func() {
		if release {
			<-s.importSlots
		}
	}()
	body, err := readAuthorizationBody(r)
	if err != nil {
		requestDecodeError(w, err)
		return
	}
	var input importCommitInput
	if err := json.Unmarshal(body, &input); err != nil {
		requestDecodeError(w, err)
		return
	}
	if input.Mapping["title"] == "" || strings.TrimSpace(input.TeamID) == "" {
		writeError(w, http.StatusBadRequest, "title mapping and teamId are required")
		return
	}
	id := r.PathValue("id")
	workspace := workspaceKey(r)
	var job domain.ImportJob
	advice := "Simplify the column mapping and try again."
	err = s.store.MutateWorkspace(r.Context(), workspace, "import.queued", id, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.ImportJobs, func(item domain.ImportJob) bool { return item.ID == id && item.UserID == data.Viewer.ID })
		if index < 0 {
			return errNotFound
		}
		if !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == input.TeamID }) {
			return errInvalid
		}
		if data.ImportJobs[index].Status == "completed" || data.ImportJobs[index].Status == "running" {
			return errInvalid
		}
		job = data.ImportJobs[index]
		limit, _ := s.store.ImportWriteLimits()
		if s.importSizes.exceeds(job, input, limit) {
			advice = importSizeAdvice(job.RowsTotal)
			return store.ErrTransactionWriteBudget
		}
		data.ImportJobs[index].Status = "running"
		data.ImportJobs[index].Mapping = input.Mapping
		data.ImportJobs[index].TeamID = input.TeamID
		data.ImportJobs[index].Progress = 0
		data.ImportJobs[index].Error = ""
		data.ImportJobs[index].SuggestedRows = 0
		data.ImportJobs[index].UpdatedAt = time.Now().UTC()
		job = data.ImportJobs[index]
		return nil
	})
	if err != nil {
		respondBudgetedMutation(w, err, http.StatusBadRequest, nil, advice)
		return
	}
	release = !s.goBackground(func(context.Context) {
		defer func() { <-s.importSlots }()
		parent, stop := s.detachedContext(r.Context())
		defer stop()
		ctx, cancel := context.WithDeadline(parent, job.UpdatedAt.Add(importTimeout))
		defer cancel()
		s.commitImportSync(ctx, workspace, id, input, job.UpdatedAt)
	})
	writeJSON(w, http.StatusAccepted, job)
}

func (s *server) commitImportSync(ctx context.Context, workspace, id string, input importCommitInput, started time.Time) {
	ctx, timing := s.telemetry.BeginJob(ctx, "import")
	defer timing.End()
	var single, skipped, linked bool
	err := s.store.MutateWorkspace(ctx, workspace, "import.committed", id, input, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.ImportJobs, func(item domain.ImportJob) bool { return item.ID == id && item.UserID == data.Viewer.ID })
		if index < 0 {
			return errNotFound
		}
		job := &data.ImportJobs[index]
		teamIndex := slices.IndexFunc(data.Teams, func(item domain.Team) bool { return item.ID == input.TeamID })
		if teamIndex < 0 {
			return errInvalid
		}
		team := data.Teams[teamIndex]
		settings := teamSettings(data, team.ID)
		state := stateForTeam(data, team.ID, settings.DefaultStateID)
		if state == nil {
			values := statesForTeam(data, team.ID)
			if len(values) == 0 {
				return errInvalid
			}
			state = &values[0]
		}
		if job.Status != "running" || !job.UpdatedAt.Equal(started) {
			return store.ErrNoMutation
		}
		job.Status, job.Mapping, job.Errors, job.RowErrors, job.TeamID = "running", input.Mapping, []string{}, []domain.ImportRowError{}, input.TeamID
		job.Imported, job.Progress, job.Error = 0, 0, ""
		job.Checkpoint = 0
		sourceToIssueID, pendingParents := map[string]string{}, map[string]string{}
		nextNumber := nextIssueNumber(data.Issues)
		newIssues := make([]domain.Issue, 0, len(job.Rows))
		for _, existing := range data.Issues {
			if existing.ExternalSource != "" {
				sourceToIssueID[strings.TrimPrefix(existing.ExternalSource, "csv:")] = existing.ID
			}
		}
		for rowIndex, row := range job.Rows {
			title := strings.TrimSpace(row[input.Mapping["title"]])
			if title == "" {
				job.Errors = append(job.Errors, fmt.Sprintf("Row %d: title is empty", rowIndex+2))
				continue
			}
			if utf8.RuneCountInString(stripSpreadsheetQuote(title)) > domain.IssueTitleMaxLength {
				job.Errors = append(job.Errors, fmt.Sprintf("Row %d: title is longer than %d characters", rowIndex+2, domain.IssueTitleMaxLength))
				continue
			}
			sourceID := strings.TrimSpace(row[input.Mapping["sourceId"]])
			// "csv:"+sourceID is indexed in a VARCHAR(191) column.
			if len(sourceID) > csvSourceIDMaxBytes {
				job.Errors = append(job.Errors, fmt.Sprintf("Row %d: source id is longer than %d bytes", rowIndex+2, csvSourceIDMaxBytes))
				continue
			}
			if sourceID != "" {
				if _, exists := sourceToIssueID[sourceID]; exists {
					job.Errors = append(job.Errors, fmt.Sprintf("Row %d: source issue %q was already imported", rowIndex+2, sourceID))
					continue
				}
			}
			number := nextNumber
			nextNumber++
			now := time.Now().UTC()
			createdAt := importedTime(row[input.Mapping["createdAt"]], now)
			updatedAt := importedTime(row[input.Mapping["updatedAt"]], createdAt)
			startedAt, triagedAt := importedOptionalTime(row[input.Mapping["startedAt"]]), importedOptionalTime(row[input.Mapping["triagedAt"]])
			completedAt, canceledAt := importedOptionalTime(row[input.Mapping["completedAt"]]), importedOptionalTime(row[input.Mapping["canceledAt"]])
			issueState := *state
			if value := strings.TrimSpace(row[input.Mapping["status"]]); value != "" {
				if matched := slices.IndexFunc(statesForTeam(data, team.ID), func(item domain.WorkflowState) bool { return item.ID == value || strings.EqualFold(item.Name, value) }); matched >= 0 {
					issueState = statesForTeam(data, team.ID)[matched]
				} else {
					stateType := "unstarted"
					if completedAt != nil {
						stateType = "completed"
					} else if canceledAt != nil {
						stateType = "canceled"
					} else if startedAt != nil {
						stateType = "started"
					}
					issueState = domain.WorkflowState{ID: idgen.New("state_import_"), TeamID: team.ID, Name: value, Color: map[string]string{"completed": "#5e6ad2", "canceled": "#95a2b3", "started": "lch(80% 90 85)", "unstarted": "#e2e2e2"}[stateType], Type: stateType, Position: float64(len(statesForTeam(data, team.ID)) + 1)}
					data.States = append(data.States, issueState)
				}
			}
			assignee := &data.Viewer
			if value := strings.TrimSpace(row[input.Mapping["assignee"]]); value != "" {
				if matched := slices.IndexFunc(data.Users, func(item domain.User) bool {
					return item.ID == value || strings.EqualFold(item.Email, value) || strings.EqualFold(item.Name, value) || strings.EqualFold(item.DisplayName, value)
				}); matched >= 0 {
					assignee = &data.Users[matched]
				} else {
					job.Errors = append(job.Errors, fmt.Sprintf("Row %d: assignee %q was not found; used %s", rowIndex+2, value, data.Viewer.DisplayName))
				}
			}
			issue := domain.Issue{ID: fmt.Sprintf("issue_%d", number), Version: 1, Identifier: fmt.Sprintf("%s-%d", team.Key, number), Number: number, Title: stripSpreadsheetQuote(title), Description: stripSpreadsheetQuote(row[input.Mapping["description"]]), Priority: settings.DefaultPriority, PriorityLabel: priorityLabel(settings.DefaultPriority), SortOrder: float64(number), CreatedAt: createdAt, UpdatedAt: updatedAt, StartedAt: startedAt, TriagedAt: triagedAt, CompletedAt: completedAt, CanceledAt: canceledAt, Team: team, State: issueState, Assignee: assignee, Creator: data.Viewer, Labels: []domain.IssueLabel{}, SubscriberIDs: []string{data.Viewer.ID}, Reactions: map[string][]string{}, SubIssueIDs: []string{}, Relations: []domain.IssueRelation{}, Attachments: []domain.Attachment{}}
			if sourceID != "" {
				issue.ExternalSource = "csv:" + sourceID
			}
			if value := strings.TrimSpace(row[input.Mapping["estimate"]]); value != "" {
				if parsed, parseErr := strconv.ParseFloat(value, 64); parseErr == nil {
					issue.Estimate = &parsed
				} else {
					job.Errors = append(job.Errors, fmt.Sprintf("Row %d: estimate %q was not recognized", rowIndex+2, value))
				}
			}
			if value := strings.TrimSpace(row[input.Mapping["archivedAt"]]); value != "" {
				if parsed := importedOptionalTime(value); parsed != nil {
					issue.ArchivedAt = parsed
				} else {
					archivedAt := now
					issue.ArchivedAt = &archivedAt
				}
			}
			if value := row[input.Mapping["priority"]]; value != "" {
				if parsed, ok := importedPriority(value); ok {
					issue.Priority, issue.PriorityLabel = parsed, priorityLabel(parsed)
				} else {
					job.Errors = append(job.Errors, fmt.Sprintf("Row %d: priority %q was not recognized; used %s", rowIndex+2, value, issue.PriorityLabel))
				}
			}
			if value := strings.TrimSpace(row[input.Mapping["project"]]); value != "" {
				if matched := slices.IndexFunc(data.Projects, func(item domain.Project) bool {
					return item.ID == value || item.SlugID == value || strings.EqualFold(item.Name, value)
				}); matched >= 0 {
					project := data.Projects[matched]
					issue.Project = &domain.ProjectSummary{ID: project.ID, Name: project.Name, Icon: project.Icon, Color: project.Color}
				} else {
					job.Errors = append(job.Errors, fmt.Sprintf("Row %d: project %q was not found", rowIndex+2, value))
				}
			}
			if value := strings.TrimSpace(row[input.Mapping["labels"]]); value != "" {
				for _, labelValue := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' }) {
					labelValue = strings.TrimSpace(labelValue)
					if matched := slices.IndexFunc(data.Labels, func(item domain.IssueLabel) bool {
						return item.ID == labelValue || strings.EqualFold(item.Name, labelValue)
					}); matched >= 0 && !slices.ContainsFunc(issue.Labels, func(item domain.IssueLabel) bool { return item.ID == data.Labels[matched].ID }) {
						issue.Labels = append(issue.Labels, data.Labels[matched])
					} else if matched < 0 {
						groupID, labelName := "", labelValue
						if separator := strings.LastIndex(labelValue, "/"); separator > 0 && separator < len(labelValue)-1 {
							groupName := strings.TrimSpace(labelValue[:separator])
							labelName = strings.TrimSpace(labelValue[separator+1:])
							if groupIndex := slices.IndexFunc(data.LabelGroups, func(item domain.LabelGroup) bool {
								return item.ResourceType == "issue" && strings.EqualFold(item.Name, groupName)
							}); groupIndex >= 0 {
								groupID = data.LabelGroups[groupIndex].ID
							} else {
								groupID = idgen.New("label_group_import_")
								data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: groupID, Name: groupName, Color: "#5e6ad2", Scope: team.ID, ResourceType: "issue", CreatedAt: now})
							}
						}
						createdLabel := domain.IssueLabel{ID: idgen.New("label_import_"), Name: labelName, Color: "#5e6ad2", Scope: team.ID, ResourceType: "issue", GroupID: groupID, CreatorID: data.Viewer.ID, CreatedAt: now}
						data.Labels = append(data.Labels, createdLabel)
						issue.Labels = append(issue.Labels, createdLabel)
					}
				}
			}
			if value := strings.TrimSpace(row[input.Mapping["dueDate"]]); value != "" {
				if _, err := time.Parse("2006-01-02", value); err == nil {
					issue.DueDate = &value
				} else {
					job.Errors = append(job.Errors, fmt.Sprintf("Row %d: due date %q must use YYYY-MM-DD", rowIndex+2, value))
				}
			}
			if sourceID != "" {
				sourceToIssueID[sourceID] = issue.ID
			}
			if parentSource := strings.TrimSpace(row[input.Mapping["parentId"]]); parentSource != "" {
				pendingParents[issue.ID] = parentSource
			}
			appendActivity(data, issue.ID, "issue.imported", data.Viewer, map[string]string{"importId": id})
			applySLARules(data, &issue, now)
			newIssues = append(newIssues, issue)
			job.Imported++
			job.Progress = int(float64(rowIndex+1) / float64(max(1, len(job.Rows))) * 100)
		}
		// Preserve the previous newest-first import ordering, but grow the issue
		// slice once instead of copying the complete workspace for every row.
		slices.Reverse(newIssues)
		data.Issues = append(newIssues, data.Issues...)
		issueIndexByID := make(map[string]int, len(data.Issues))
		for issueIndex := range data.Issues {
			issueIndexByID[data.Issues[issueIndex].ID] = issueIndex
		}
		for issueID, parentSource := range pendingParents {
			parentID := sourceToIssueID[parentSource]
			if parentID == "" {
				job.Errors = append(job.Errors, fmt.Sprintf("Parent issue %q was not found", parentSource))
				continue
			}
			if issueIndex, ok := issueIndexByID[issueID]; ok {
				data.Issues[issueIndex].ParentID = &parentID
			}
			if parentIndex, ok := issueIndexByID[parentID]; ok && !slices.Contains(data.Issues[parentIndex].SubIssueIDs, issueID) {
				data.Issues[parentIndex].SubIssueIDs = append(data.Issues[parentIndex].SubIssueIDs, issueID)
			}
		}
		single, skipped, linked = len(job.Rows) == 1, job.Imported < len(job.Rows), len(pendingParents) != 0
		job.Status = "completed"
		if job.Imported == 0 && len(job.Errors) > 0 {
			job.Status = "failed"
			job.Error = "no rows could be imported"
		}
		job.Progress = 100
		job.Checkpoint = len(job.Rows)
		job.RowsTotal = len(job.Rows)
		job.RowErrors = make([]domain.ImportRowError, 0, len(job.Errors))
		for _, message := range job.Errors {
			var row int
			if _, scanErr := fmt.Sscanf(message, "Row %d:", &row); scanErr == nil && row > 0 {
				job.RowErrors = append(job.RowErrors, domain.ImportRowError{Row: row, Message: message})
			}
		}
		job.UpdatedAt = time.Now().UTC()
		if job.Status == "completed" {
			job.Rows = nil
		}
		appendAudit(data, "completed", "import", id, map[string]any{"imported": job.Imported, "errors": len(job.Errors)})
		return nil
	})
	if err != nil {
		failure := "The import could not finish."
		if errors.Is(err, store.ErrTransactionWriteBudget) && !store.MayHaveCommitted(err) {
			switch {
			case linked:
				failure = "This import exceeds the transaction limit. Upload a smaller file and keep related issues together."
			case skipped:
				failure = "This import exceeds the transaction limit. Remove duplicates or correct skipped rows. Shorten long fields or split the file."
			case single:
				failure = "This one-row import exceeds the transaction limit. Shorten the row or simplify the mapping and try again."
			default:
				failure = "This import exceeds the transaction limit. No issues were imported. Upload a smaller file."
			}
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
		}
		_ = s.store.MutateWorkspace(ctx, workspace, "import.failed", id, nil, func(data *domain.Bootstrap) error {
			index := slices.IndexFunc(data.ImportJobs, func(job domain.ImportJob) bool {
				return job.ID == id && job.UserID == data.Viewer.ID && job.Status == "running" && job.UpdatedAt.Equal(started)
			})
			if index < 0 {
				return errNotFound
			}
			data.ImportJobs[index].Status = "failed"
			data.ImportJobs[index].Error = failure
			data.ImportJobs[index].SuggestedRows = 0
			data.ImportJobs[index].UpdatedAt = time.Now().UTC()
			return nil
		})
	}
}

func importedPriority(value string) (int, bool) {
	value = strings.TrimSpace(strings.ToLower(value))
	if parsed, err := strconv.Atoi(value); err == nil && parsed >= 0 && parsed <= 4 {
		return parsed, true
	}
	priorities := map[string]int{"no priority": 0, "none": 0, "urgent": 1, "high": 2, "medium": 3, "low": 4}
	priority, ok := priorities[value]
	return priority, ok
}

func importedOptionalTime(value string) *time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			parsed = parsed.UTC()
			return &parsed
		}
	}
	return nil
}

func importedTime(value string, fallback time.Time) time.Time {
	if parsed := importedOptionalTime(value); parsed != nil {
		return *parsed
	}
	return fallback
}

func stripSpreadsheetQuote(value string) string {
	runes := []rune(value)
	if len(runes) > 1 && runes[0] == '\'' && strings.ContainsRune("+-=@∑√∏<>＜＞≤≥＝≠±÷×", runes[1]) {
		return string(runes[1:])
	}
	return value
}

func (s *server) createExport(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Format         string `json:"format"`
		IncludePrivate bool   `json:"includePrivate"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if input.Format == "" {
		input.Format = "json"
	}
	if !slices.Contains([]string{"json", "csv"}, input.Format) {
		writeError(w, http.StatusBadRequest, "format must be json or csv")
		return
	}
	if input.IncludePrivate && !s.authDisabled {
		data, err := s.workspaceDataWithError(r)
		if writeAuthCheckFailure(w, err) {
			markCreateReceiptRefused(w)
			return
		}
		if err != nil || !workspaceAdminRole(data.ViewerRole) {
			writeError(w, http.StatusForbidden, "Only workspace admins can export private data")
			return
		}
	}
	var created domain.ExportJob
	key := workspaceKey(r)
	err := s.store.MutateWorkspaceWithAggregate(r.Context(), key, "export.queued", input, func(data *domain.Bootstrap) (string, error) {
		now := time.Now().UTC()
		created = domain.ExportJob{ID: idgen.New("export_"), UserID: data.Viewer.ID, Format: input.Format, IncludePrivate: input.IncludePrivate, Status: "queued", CreatedAt: now}
		data.ExportJobs = append([]domain.ExportJob{created}, data.ExportJobs...)
		appendAudit(data, "queued", "export", created.ID, map[string]any{"format": input.Format})
		return created.ID, nil
	})
	if err == nil {
		s.startExport(key, created.ID)
	}
	respondMutation(w, err, http.StatusAccepted, created)
}

func (s *server) startExport(workspace, id string) {
	s.goBackground(func(context.Context) { s.completeExport(workspace, id) })
}

func (s *server) completeExport(workspaceKey, id string) {
	s.runExport(s.workerContext(), store.QueuedExport{Workspace: workspaceKey, ID: id}, false)
}

// Reserve the one recovery attempt before running it. If that worker stops,
// the next pass records failure. Downloads assemble the file on demand.
func (s *server) runExport(ctx context.Context, item store.QueuedExport, recoverJob bool) {
	id := item.ID
	scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "exportJobs", ID: id}}}
	started := time.Now().UTC().Format(time.RFC3339Nano)
	canRefresh := recoverJob
	write := func(action string) error {
		stale := false
		mutate := func(data *domain.Bootstrap) error {
			index := slices.IndexFunc(data.ExportJobs, func(job domain.ExportJob) bool { return job.ID == id })
			stale = index < 0 || data.ExportJobs[index].Status != "queued" || data.ExportJobs[index].RecoveryAt != item.RecoveryAt
			if stale || data.Workspace.DeletionRequestedAt != nil {
				return store.ErrExportInactive
			}
			job := &data.ExportJobs[index]
			if action == "recovering" {
				job.RecoveryAt = started
				return nil
			}
			now := time.Now().UTC()
			job.Status, job.CompletedAt, job.RecoveryAt, job.RetriedAt = action, &now, "", ""
			if action == "completed" {
				job.Filename = data.Workspace.URLKey + "-export-" + now.Format("2006-01-02") + "." + job.Format
			} else {
				job.Error = "Could not prepare the export. Please retry."
			}
			appendAudit(data, action, "export", id, nil)
			return nil
		}
		apply := func() error {
			return s.store.MutateWorkspaceScoped(store.WithExportAttempt(ctx, item.RecoveryAt), item.Workspace, "export."+action, id, nil, scope, mutate)
		}
		err := apply()
		// SQL may have found a job before the peer change reached this server.
		if canRefresh && stale && errors.Is(err, store.ErrExportInactive) {
			canRefresh = false
			if err = s.store.RefreshMetadataRecord(ctx, item.Workspace, "exportJobs", id); err == nil {
				err = apply()
			}
		}
		if err != nil && !errors.Is(err, store.ErrExportInactive) && ctx.Err() == nil {
			log.Printf("Export %s: could not record %s: %s", id, action, requestErrorCode(err))
		}
		return err
	}
	tryCompletion := func() bool {
		err := write("completed")
		// After an unconfirmed commit only the next sweep can decide what remains.
		return err == nil || errors.Is(err, store.ErrExportInactive) || store.MayHaveCommitted(err) || ctx.Err() != nil
	}
	if !recoverJob && tryCompletion() {
		return
	}
	if item.RecoveryAt == "" {
		if write("recovering") != nil {
			return
		}
		item.RecoveryAt = started
		if tryCompletion() {
			return
		}
	}
	write("failed")
}

func (s *server) downloadExport(w http.ResponseWriter, r *http.Request) {
	// The download is audited once the read snapshot is released: the
	// snapshot allows no write transaction and may hold the only database
	// connection.
	auditCtx := r.Context()
	var audit *domain.AuditLogEntry
	var auditWorkspace string
	defer func() {
		if audit != nil {
			s.recordAudit(auditCtx, auditWorkspace, *audit)
		}
	}()
	hidden, err := s.hiddenNotifications(r)
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	ctx, release, err := s.store.BeginWorkspaceRead(r.Context(), workspaceKey(r))
	if err != nil {
		issueRecordsError(w, err)
		return
	}
	defer release()
	r = r.WithContext(ctx)
	userID := ""
	if !s.authDisabled {
		userID = authUser(r).ID
	}
	data, err := s.store.BootstrapOutline(r.Context(), workspaceKey(r), userID)
	if err != nil {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	filterBootstrapForAPIKey(&data, r)
	id := r.PathValue("id")
	index := slices.IndexFunc(data.ExportJobs, func(item domain.ExportJob) bool {
		return item.ID == id && (s.authDisabled || item.UserID == authUser(r).ID)
	})
	if index < 0 {
		writeError(w, http.StatusNotFound, "export not found")
		return
	}
	job := data.ExportJobs[index]
	if job.Status != "completed" {
		writeError(w, http.StatusConflict, "export is still being prepared")
		return
	}
	entry := newAuditEntry(requestActor(s, r), "downloaded", "export", job.ID, map[string]any{"format": job.Format, "filename": job.Filename})
	audit, auditWorkspace = &entry, data.Workspace.URLKey
	filename := job.Filename
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	if job.Format == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		writer := csv.NewWriter(w)
		_ = writer.Write([]string{"ID", "Team", "Title", "Description", "Status", "Estimate", "Priority", "Project ID", "Project", "Creator", "Assignee", "Labels", "Cycle Number", "Cycle Name", "Cycle Start", "Cycle End", "Created", "Updated", "Started", "Triaged", "Completed", "Canceled", "Archived", "Due Date", "Parent issue", "Initiatives", "Project Milestone ID", "Project Milestone", "SLA Status"})
		visible := map[string]bool{}
		outlines := map[string]*domain.Issue{}
		parents := map[string]string{}
		for i, issue := range data.Issues {
			visible[issue.ID] = true
			outlines[issue.ID] = &data.Issues[i]
			parents[issue.ID] = issue.Identifier
		}
		err := s.store.WalkIssueRecords(r.Context(), store.IssueRecordQuery{Workspace: data.Workspace.URLKey, Archived: "all"}, func(issue domain.Issue) error {
			if !visible[issue.ID] {
				return nil
			}
			outline := outlines[issue.ID]
			issue.Project = outline.Project
			issue.Team = outline.Team
			issue.Labels = outline.Labels
			issue.Assignee = outline.Assignee
			issue.Creator = outline.Creator
			assignee, projectID, projectName := "", "", ""
			if issue.Assignee != nil {
				assignee = issue.Assignee.DisplayName
			}
			if issue.Project != nil {
				projectID, projectName = issue.Project.ID, issue.Project.Name
			}
			estimate := ""
			if issue.Estimate != nil {
				estimate = strconv.FormatFloat(*issue.Estimate, 'f', -1, 64)
			}
			labels := make([]string, 0, len(issue.Labels))
			for _, label := range issue.Labels {
				labels = append(labels, label.Name)
			}
			cycleNumber, cycleName, cycleStart, cycleEnd := "", "", "", ""
			if issue.CycleID != nil {
				if cycleIndex := slices.IndexFunc(data.Cycles, func(item domain.Cycle) bool { return item.ID == *issue.CycleID }); cycleIndex >= 0 {
					cycle := data.Cycles[cycleIndex]
					cycleNumber, cycleName = strconv.Itoa(cycle.Number), cycle.Name
					cycleStart, cycleEnd = cycle.StartsAt.Format(time.RFC3339), cycle.EndsAt.Format(time.RFC3339)
				}
			}
			parent := ""
			if issue.ParentID != nil {
				parent = parents[*issue.ParentID]
			}
			milestoneID, milestoneName, initiativeNames := "", "", []string{}
			if issue.ProjectMilestoneID != nil {
				milestoneID = *issue.ProjectMilestoneID
			}
			if projectID != "" {
				if projectIndex := slices.IndexFunc(data.Projects, func(item domain.Project) bool { return item.ID == projectID }); projectIndex >= 0 {
					project := data.Projects[projectIndex]
					if milestoneID != "" {
						if milestone := store.ChildrenOf(&project).Milestone(milestoneID); milestone != nil {
							milestoneName = milestone.Name
						}
					}
					for _, initiativeID := range project.Initiatives {
						if initiativeIndex := slices.IndexFunc(data.Initiatives, func(item domain.Initiative) bool { return item.ID == initiativeID }); initiativeIndex >= 0 {
							initiativeNames = append(initiativeNames, data.Initiatives[initiativeIndex].Name)
						}
					}
				}
			}
			slaStatus := ""
			if slaIndex := slices.IndexFunc(data.IssueSLAs, func(item domain.IssueSLA) bool { return item.IssueID == issue.ID }); slaIndex >= 0 {
				slaStatus = data.IssueSLAs[slaIndex].Status
			}
			_ = writer.Write([]string{issue.Identifier, issue.Team.Name, csvText(issue.Title), csvText(issue.Description), issue.State.Name, estimate, issue.PriorityLabel, projectID, projectName, issue.Creator.DisplayName, assignee, strings.Join(labels, ", "), cycleNumber, cycleName, cycleStart, cycleEnd, formatExportTime(&issue.CreatedAt), formatExportTime(&issue.UpdatedAt), formatExportTime(issue.StartedAt), formatExportTime(issue.TriagedAt), formatExportTime(issue.CompletedAt), formatExportTime(issue.CanceledAt), formatExportTime(issue.ArchivedAt), stringValue(issue.DueDate), parent, strings.Join(initiativeNames, ", "), milestoneID, milestoneName, slaStatus})
			return writer.Error()
		})
		if err != nil {
			return
		}
		writer.Flush()
		return
	}
	// The export carries every version with its body.
	exportedDocuments := make([]domain.Document, len(data.Documents))
	for index, document := range data.Documents {
		exportedDocuments[index] = s.withDocumentVersions(r, document)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	s.filterCycleResources(r, &data)
	packageData := map[string]any{"workspace": data.Workspace, "teams": data.Teams, "users": data.Users, "issues": nil, "projects": data.Projects, "documents": exportedDocuments, "customers": data.Customers, "customerRequests": data.CustomerRequests, "releases": data.Releases, "asks": data.Asks, "comments": nil, "activities": nil, "labels": data.Labels, "workflowStates": data.States, "cycles": data.Cycles, "templates": map[string]any{"issues": data.IssueTemplates, "projects": data.ProjectTemplates}, "exportedAt": time.Now().UTC()}
	raw, err := json.Marshal(packageData)
	if err != nil {
		writeError(w, 500, "could not encode export")
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		writeError(w, 500, "could not encode export")
		return
	}
	s.writeStoredBootstrap(w, r, data, bootstrapStreamScope{hidden: hidden.ids}, fields)
}

func formatExportTime(value *time.Time) string {
	if value == nil || value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}
func csvText(value string) string {
	trimmed := strings.TrimLeft(value, " \t\r\n")
	if trimmed != "" && strings.ContainsRune("+-=@∑√∏<>＜＞≤≥＝≠±÷×", []rune(trimmed)[0]) {
		return "'" + value
	}
	return value
}

const advancedScheduleSLAIssueBatch = 100

// Issue writes and SLA rule changes apply the rules. Clock maintenance only
// needs issues whose existing SLA is due, even for a workspace-wide rule.
func advancedScheduleSLAIssueIDs(data domain.Bootstrap, now time.Time) []string {
	if !slaEnabled(&data) {
		return nil
	}
	rules := make(map[string]bool, len(data.SLARules))
	for _, rule := range data.SLARules {
		rules[rule.ID] = true
	}
	if len(rules) == 0 {
		return nil
	}
	var ids []string
	for _, sla := range data.IssueSLAs {
		if sla.Status != "active" || !now.After(sla.DueAt) || !rules[sla.RuleID] || slices.Contains(ids, sla.IssueID) {
			continue
		}
		ids = append(ids, sla.IssueID)
		if len(ids) == advancedScheduleSLAIssueBatch {
			break
		}
	}
	return ids
}

func (s *server) maintainAdvancedSchedulesAt(ctx context.Context, key string, now time.Time) error {
	err := s.runAdvancedSchedulePass(ctx, key, now, true)
	if !errors.Is(err, store.ErrMetadataWorkBudget) || store.MayHaveCommitted(err) || !s.store.BoundedMetadataEnabled() {
		return err
	}
	// Check due SLAs once without project inputs. The refused reminders stay an error.
	return errors.Join(err, s.runAdvancedSchedulePass(ctx, key, now, false))
}

func (s *server) runAdvancedSchedulePass(ctx context.Context, key string, now time.Time, reminders bool) error {
	var data domain.Bootstrap
	var releasePreflight func()
	var headers *store.AdvancedScheduleRead
	if s.store.BoundedMetadataEnabled() {
		var closeOutputs func()
		ctx, closeOutputs = beginIndependentMetadataOutputReads(ctx)
		defer closeOutputs()
		var projects map[string]bool
		if !reminders {
			projects = map[string]bool{}
		}
		ctx = store.ContextWithAdvancedScheduleMaintenance(ctx, now, 0, projects)
		read, found, err := s.store.BeginAdvancedScheduleRead(ctx, key)
		if err != nil || !found {
			return err
		}
		defer read.Close()
		releasePreflight, headers, data = read.Close, read, read.Data
	} else {
		var found bool
		data, found = s.store.WorkspaceMetadataFields(key, "settings", "issueSlas", "slaRules", "projects", "projectUpdates", "viewer", "users", "notificationPreferences", "members")
		if !found {
			return nil
		}
	}
	needsMutation := len(advancedScheduleSLAIssueIDs(data, now)) > 0
	settings, _ := data.Settings["projectUpdates"].(map[string]any)
	defaultCadence := intFromAny(settings["cadenceDays"])
	leadReminders := boolFromAny(settings["reminders"])
	missingNotifications := settings["missingNotifications"] == nil || boolFromAny(settings["missingNotifications"])
	const reminderBatchSize = 128
	var reminderFlags map[string]store.ProjectUpdateReminderFlags
	pending := map[[3]string]string{} // Project, recipient and date to expected reminder type.
	var uncovered []string
	for index, project := range data.Projects {
		cadence := projectScheduleDays(project, defaultCadence)
		if cadence <= 0 {
			continue
		}
		reminder, cached := reminderFlags[project.ID]
		if !cached {
			ids := make([]string, 0, reminderBatchSize)
			for next := index; next < len(data.Projects) && len(ids) < reminderBatchSize; next++ {
				candidate := data.Projects[next]
				if projectScheduleDays(candidate, defaultCadence) > 0 {
					ids = append(ids, candidate.ID)
				}
			}
			var err error
			reminderFlags, err = s.store.ProjectReminderFlags(ctx, &data, ids, nil, nil)
			if err != nil {
				return err
			}
			reminder = reminderFlags[project.ID]
		}
		updates := data.ProjectUpdates[project.ID]
		reference := project.CreatedAt
		if len(updates) > 0 && updates[0].CreatedAt.After(reference) {
			reference = updates[0].CreatedAt
		}
		dueAt := projectNextUpdateDue(project, reference, cadence)
		missing := now.After(dueAt)
		dueSoon := leadReminders && !missing && now.After(dueAt.Add(-24*time.Hour))
		latestOutdated := len(updates) > 0 && (updates[0].DueAt == nil || !updates[0].DueAt.Equal(dueAt) || updates[0].Missing != missing)
		dateChanged := reminder.DueUnix != "" && reminder.DueUnix != strconv.FormatInt(dueAt.Unix(), 10)
		if dateChanged || latestOutdated || missing && project.Health != "noUpdate" || !missing && reminder.Missing || !dueSoon && reminder.Due {
			needsMutation = true
		}
		if dueSoon || missing && missingNotifications {
			kind := map[bool]string{false: notificationProjectUpdateOverdue, true: notificationProjectUpdateDue}[dueSoon]
			stamp := strconv.FormatInt(dueAt.Unix(), 10)
			for _, id := range projectReminderRecipients(&data, project, dueSoon) {
				if !reminder.Covered[[3]string{id, kind, stamp}] && !reminder.Covered[[3]string{id, kind, "*"}] {
					pending[[3]string{project.ID, id, stamp}] = kind
					uncovered = append(uncovered, project.ID)
				}
			}
		}
	}
	if _, err := s.store.ProjectReminderFlags(ctx, &data, slices.Compact(uncovered), pending, headers); err != nil {
		return err
	}
	for key := range pending {
		id := key[1]
		p, ok := data.NotificationPreferences[id]
		if !formerMember(&data, id) && (!ok || p.Inbox.Enabled && categoryEnabled(p.Inbox, "reminders")) && userByID(&data, id) != nil {
			needsMutation = true
			break
		}
	}
	if releasePreflight != nil {
		releasePreflight()
		data = domain.Bootstrap{}
	}
	if !needsMutation {
		return nil
	}
	// Resolve the scope from the write snapshot so an intervening edit to a
	// project schedule or an SLA takes effect immediately.
	mutationCtx := store.WithMutationScope(ctx, store.MutationScope{Resolve: func(current domain.Bootstrap) store.MutationScope {
		scope := store.MutationScope{IssueIDs: advancedScheduleSLAIssueIDs(current, now)}
		settings, _ := current.Settings["projectUpdates"].(map[string]any)
		for _, project := range current.Projects {
			if projectScheduleDays(project, intFromAny(settings["cadenceDays"])) > 0 {
				scope.Resources = append(scope.Resources, project.ID)
			}
		}
		return scope
	}})
	return s.store.MutateWorkspace(mutationCtx, key, "schedules.maintained", "advanced_schedules", nil, func(next *domain.Bootstrap) error {
		// The trigger above can stay true when a reminder cannot be
		// delivered (for example the recipient's inbox is off). Skip the
		// write and realtime event when nothing changed.
		fingerprint := func() []byte {
			if s.store.BoundedMetadataEnabled() {
				return store.AdvancedScheduleFingerprint(mutationCtx, *next)
			}
			raw, _ := json.Marshal([]any{next.Projects, next.ProjectUpdates, next.Notifications, next.NotificationDeliveries, next.IssueSLAs, next.SLAEvents})
			return raw
		}
		before := fingerprint()
		dueIssueIDs := advancedScheduleSLAIssueIDs(*next, now)
		for index := range next.Issues {
			if i := slices.Index(dueIssueIDs, next.Issues[index].ID); i >= 0 {
				applySLARules(next, &next.Issues[index], now)
				dueIssueIDs = slices.Delete(dueIssueIDs, i, i+1)
			}
		}
		// Old imports can leave SLA rows without a corresponding issue. They
		// cannot generate a breach or keep taking a slot in the next sweep.
		if len(dueIssueIDs) > 0 {
			for i := range next.IssueSLAs {
				if next.IssueSLAs[i].Status == "active" && slices.Contains(dueIssueIDs, next.IssueSLAs[i].IssueID) {
					next.IssueSLAs[i].Status = "removed"
				}
			}
		}
		settings, _ := next.Settings["projectUpdates"].(map[string]any)
		defaultCadence := intFromAny(settings["cadenceDays"])
		leadReminders := boolFromAny(settings["reminders"])
		missingNotifications := settings["missingNotifications"] == nil || boolFromAny(settings["missingNotifications"])
		for projectIndex := range next.Projects {
			project := &next.Projects[projectIndex]
			cadence := projectScheduleDays(*project, defaultCadence)
			if cadence <= 0 {
				continue
			}
			updates := next.ProjectUpdates[project.ID]
			reference := project.CreatedAt
			if len(updates) > 0 && updates[0].CreatedAt.After(reference) {
				reference = updates[0].CreatedAt
			}
			dueAt := projectNextUpdateDue(*project, reference, cadence)
			missing := now.After(dueAt)
			dueSoon := leadReminders && !missing && now.After(dueAt.Add(-24*time.Hour))
			if len(updates) > 0 {
				updates[0].DueAt, updates[0].Missing = &dueAt, missing
				next.ProjectUpdates[project.ID] = updates
			}
			if missing {
				project.Health = "noUpdate"
				archiveProjectUpdateReminders(next, project.ID, fmt.Sprintf(":update-missing:%d", dueAt.Unix()), now)
				if missingNotifications {
					appendProjectUpdateReminders(next, *project, dueAt, now, false, pending)
				}
			} else {
				if dueSoon {
					archiveProjectUpdateReminders(next, project.ID, fmt.Sprintf(":update-due:%d", dueAt.Unix()), now)
					appendProjectUpdateReminders(next, *project, dueAt, now, true, pending)
				} else {
					archiveProjectUpdateReminders(next, project.ID, "", now)
				}
			}
		}
		if bytes.Equal(before, fingerprint()) {
			return store.ErrNoMutation
		}
		return nil
	})
}

func projectCadenceDays(value string, fallback int) int {
	switch value {
	case "none":
		return 0
	case "weekly":
		return 7
	case "biweekly":
		return 14
	case "monthly":
		return 30
	default:
		return fallback
	}
}

func projectReminderRecipients(data *domain.Bootstrap, project domain.Project, leadOnly bool) []string {
	recipients := []string{}
	if !leadOnly {
		recipients = append(recipients, project.MemberIDs...)
	}
	if project.Lead != nil {
		recipients = appendUnique(recipients, project.Lead.ID)
	}
	if len(recipients) == 0 {
		recipients = []string{data.Viewer.ID}
	}
	return recipients
}

func appendProjectUpdateReminders(data *domain.Bootstrap, project domain.Project, dueAt, now time.Time, leadOnly bool, pending map[[3]string]string) {
	// Read the Inbox once per project, not once per recipient.
	dismissed, current := map[string]bool{}, map[string]int{}
	for i, item := range data.Notifications {
		if !strings.Contains(item.GroupKey, ":project:"+project.ID+":update-") {
			continue
		}
		if item.DeletedAt != nil {
			dismissed[item.GroupKey] = true
		}
		if _, ok := current[item.GroupKey]; !ok {
			current[item.GroupKey] = i
		}
	}
	for _, recipientID := range projectReminderRecipients(data, project, leadOnly) {
		if recipientID == "" || userByID(data, recipientID) == nil || formerMember(data, recipientID) {
			continue
		}
		kind, keyPart := "projectUpdateReminder", "update-missing"
		if leadOnly {
			kind, keyPart = "projectUpdateDueReminder", "update-due"
		}
		groupKey := fmt.Sprintf("%s:project:%s:%s:%d", recipientID, project.ID, keyPart, dueAt.Unix())
		// Dismissing either reminder covers this recipient's entire due date.
		otherPart := "update-due"
		if leadOnly {
			otherPart = "update-missing"
		}
		otherKey := fmt.Sprintf("%s:project:%s:%s:%d", recipientID, project.ID, otherPart, dueAt.Unix())
		if dismissed[groupKey] || dismissed[otherKey] {
			continue
		}
		preferences, ok := data.NotificationPreferences[recipientID]
		if !ok {
			preferences = defaultPreferences(recipientID)
		}
		if !preferences.Inbox.Enabled || !categoryEnabled(preferences.Inbox, "reminders") {
			continue
		}
		if i, ok := current[groupKey]; ok {
			item := &data.Notifications[i]
			if item.ArchivedAt != nil && item.ScheduleArchive {
				item.ArchivedAt, item.ReadAt, item.UpdatedAt, item.ScheduleArchive = nil, nil, now, false
			}
			continue
		}
		// Only create reminders checked against legacy dismissals outside the project's resource rows.
		if pending[[3]string{project.ID, recipientID, strconv.FormatInt(dueAt.Unix(), 10)}] != kind {
			continue
		}
		notification := domain.Notification{
			ID: "notification_project_update_" + keyPart + "_" + project.ID + "_" + recipientID + "_" + strconv.FormatInt(dueAt.Unix(), 10), RecipientID: recipientID,
			Type: kind, SourceType: "project", SourceID: project.ID, ProjectID: project.ID, Actor: data.Viewer,
			Category: "reminders", GroupKey: groupKey, OccurrenceCount: 1, LatestActorIDs: []string{data.Viewer.ID}, CreatedAt: now, UpdatedAt: now,
		}
		current[groupKey] = len(data.Notifications)
		data.Notifications = append(data.Notifications, notification)
		enqueueNotificationDeliveries(data, notification, preferences)
	}
}

func archiveProjectUpdateReminders(data *domain.Bootstrap, projectID, keepSuffix string, now time.Time) {
	for index := range data.Notifications {
		item := &data.Notifications[index]
		if item.ProjectID == projectID && item.ArchivedAt == nil && projectUpdateReminder(*item) &&
			(keepSuffix == "" || !strings.HasSuffix(item.GroupKey, keepSuffix)) {
			item.ArchivedAt, item.ReadAt, item.UpdatedAt, item.ScheduleArchive = &now, &now, now, true
		}
	}
}

func intFromAny(value any) int {
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	case json.Number:
		result, _ := typed.Int64()
		return int(result)
	case string:
		result, _ := strconv.Atoi(typed)
		return result
	}
	return 0
}

func boolFromAny(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		result, _ := strconv.ParseBool(typed)
		return result
	case float64:
		return typed != 0
	case int:
		return typed != 0
	}
	return false
}
