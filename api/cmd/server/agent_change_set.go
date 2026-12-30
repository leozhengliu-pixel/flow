package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Agent change sets: every successful Flow write the chat agent makes is recorded on its tool call (domain.AgentChange)
// so the reply can show the reference app's result cards ("Created DEV-50", "Updated project") and revert exactly what the agent
// did with Undo, then re-apply it with Restore.

// agentChangeMaxBytes caps the before/after snapshots of one change; a larger change is shown but cannot be undone.
const agentChangeMaxBytes = 128 << 10

// agentChangeTrashTypes are entity types whose deletes go to the trash (so deleting is undone by restoring the entry).
var agentChangeTrashTypes = map[string]bool{"issue": true, "project": true, "initiative": true, "document": true}

// agentChangePermanentTypes are entity types whose deletes are permanent (like the reference app, customers have no trash):
// undoing the agent's create deletes the record for good, so the card offers no Restore afterwards, and the agent's
// own delete of one cannot be undone.
var agentChangePermanentTypes = map[string]bool{"customer": true}

// agentChangeSaveTools are the write tools that set an entity's fields (used to revert or re-apply an update).
var agentChangeSaveTools = map[string]string{
	"issue": "save_issue", "project": "save_project", "initiative": "save_initiative", "document": "save_document",
	"view": "save_view", "skill": "save_agent_skill", "milestone": "save_milestone",
}

// Writes that are not a resource of their own (comments, reactions, uploads…) get no card and no undo.
var agentChangeIgnoredTools = map[string]bool{
	"save_comment": true, "delete_comment": true, "save_reaction": true, "save_subscription": true, "update_notification": true,
	"create_reminder": true, "save_draft": true, "prepare_attachment_upload": true, "create_attachment": true,
	"create_attachment_from_upload": true, "save_attachment": true, "delete_attachment": true, attachSessionFileTool: true, "merge_diff": true,
	"submit_diff_review": true, "resolve_diff_thread": true, "delete_diff_comment": true, "save_document_permissions": true,
	"restore_document": true,
}

var agentChangeToolAccess = sync.OnceValue(func() map[string]string {
	access := map[string]string{}
	var inventory []flowMCPTool
	if json.Unmarshal(flowMCPToolInventory, &inventory) == nil {
		for _, item := range inventory {
			access[strings.TrimPrefix(item.Name, "mcp__flow.")] = item.Access
		}
	}
	// Session writes also go in the ledger and mark a worker run as having written.
	access[chatGroupRequestTool] = chatGroupRequestToolDefinition.Access
	access[attachSessionFileTool] = agentDocumentAttachmentDefinition.Access
	return access
})

// agentChangeTarget names the entity a write tool touches and whether it creates, updates or deletes it. Tools added
// later follow the save_* / create_* / delete_* naming and are recorded generically (a card without Undo).
func agentChangeTarget(tool string, args map[string]any) (entity, action string, ok bool) {
	name := strings.TrimPrefix(tool, "mcp__flow.")
	if agentChangeIgnoredTools[name] || agentChangeToolAccess()[name] != "write" {
		return "", "", false
	}
	switch name {
	case "triage_issue":
		return "issue", "updated", true
	case "restore_document_version":
		return "document", "updated", true
	case "save_status_update":
		entity = "project_update"
		if stringArg(args, "type") == "initiative" {
			entity = "initiative_update"
		}
		action = "created"
		if stringArg(args, "id") != "" {
			action = "updated"
		}
		return entity, action, true
	}
	switch {
	case strings.HasPrefix(name, "save_"):
		entity, action = strings.TrimPrefix(name, "save_"), "created"
		if stringArg(args, "id") != "" {
			action = "updated"
		}
	case strings.HasPrefix(name, "create_"):
		entity, action = strings.TrimPrefix(name, "create_"), "created"
	case strings.HasPrefix(name, "delete_"):
		entity, action = strings.TrimPrefix(name, "delete_"), "deleted"
	default:
		return "", "", false
	}
	switch entity {
	case "agent_skill":
		entity = "skill"
	case "issue_label", "initiative_label":
		entity = "label"
	}
	return entity, action, entity != ""
}

type agentEntitySnapshot struct {
	teamID   string
	ID       string
	ParentID string
	Label    string
	Fields   map[string]any
}

type agentChangeCapture struct {
	entity, action string
	args           map[string]any
	before         *agentEntitySnapshot
	after          *agentEntitySnapshot
}

type agentChangeCaptureKey struct{}
type agentReplayKey struct{}
type agentIssueReplayKey struct{}
type agentViewReplayKey struct{}

type agentViewReplay struct {
	fields   []string
	expected map[string]any
	conflict string
}

func captureAgentPostimage(ctx context.Context, record any, parentID string) {
	capture, _ := ctx.Value(agentChangeCaptureKey{}).(*agentChangeCapture)
	if capture == nil || capture.before == nil || capture.action != "updated" {
		return
	}
	if after, ok := agentSnapshotOf(record, parentID); ok && after.ID == capture.before.ID {
		capture.after = &after
	}
}

// names reports whether the call sets a field of a project or an initiative. The
// other fields differ only when somebody else changed them, or when the caller
// is shown other teams than before the edit. Records of other kinds can change
// in fields that the call does not name.
func (c *agentChangeCapture) names(field string) bool {
	if c.entity != "project" && c.entity != "initiative" {
		return true
	}
	switch field {
	case "description":
		return hasAnyArg(c.args, field, "patch")
	case "setTeams", "setInitiatives":
		list := strings.TrimPrefix(field, "set")
		return hasAnyArg(c.args, field, "add"+list, "remove"+list)
	}
	return hasAnyArg(c.args, field)
}

// executeAgentToolRecordingChange runs a chat tool call and, when it is a successful Flow write, records what it changed
// on call.Change using the preimage and the tool's written record.
func (s *server) executeAgentToolRecordingChange(r *http.Request, data domain.Bootstrap, call *domain.AgentToolCall) ([]byte, error) {
	r = r.WithContext(store.WithToolWriteOutcome(r.Context()))
	capture := s.captureAgentToolChange(r, data, *call)
	if capture != nil {
		r = r.WithContext(context.WithValue(r.Context(), agentChangeCaptureKey{}, capture))
	}
	result, err := s.executeAgentTool(r, data, *call)
	if err == nil && capture != nil {
		call.Change = finishAgentChange(data.Workspace.URLKey, capture, result)
	}
	return result, err
}

func (s *server) captureAgentToolChange(r *http.Request, data domain.Bootstrap, call domain.AgentToolCall) *agentChangeCapture {
	// Keep the selected preimage, then release the projection before the write.
	ctx, finish := beginIndependentMetadataOutputReads(store.WithColdTool(r.Context()))
	defer finish()
	return s.beginAgentChange(r.WithContext(ctx), data, call)
}

func (s *server) beginAgentChange(r *http.Request, data domain.Bootstrap, call domain.AgentToolCall) *agentChangeCapture {
	if s.store == nil {
		return nil
	}
	var args map[string]any
	if len(call.Arguments) > 0 && json.Unmarshal(call.Arguments, &args) != nil {
		return nil
	}
	if args == nil {
		args = map[string]any{}
	}
	entity, action, ok := agentChangeTarget(call.Name, args)
	if !ok {
		return nil
	}
	capture := &agentChangeCapture{entity: entity, action: action, args: args}
	if action != "created" {
		ctx, actor := s.agentChangeActor(r, data.Viewer)
		if snapshot, found, _ := s.agentEntitySnapshot(ctx, actor, entity, stringArg(args, "id"), stringArg(args, "project"), action == "deleted"); found {
			capture.before = &snapshot
		}
	}
	return capture
}

func agentToolResultParts(part domain.AgentMessagePart) []domain.AgentMessagePart {
	parts := []domain.AgentMessagePart{part}
	var batch struct{ Items []json.RawMessage }
	if call := part.ToolCall; call.Change != nil && agentToolBaseName(call.Name) == "delete_issue" && json.Unmarshal(call.Result, &batch) == nil {
		for i, item := range batch.Items {
			if i > 0 {
				parts = append(parts, domain.AgentMessagePart{ID: fmt.Sprintf("%s_change_%d", part.ID, i), Type: "change", Status: part.Status, ToolCall: &domain.AgentToolCall{ID: call.ID, Name: call.Name, Status: call.Status}})
			}
			parts[i].ToolCall.Change = finishAgentChange("", &agentChangeCapture{entity: "issue", action: "deleted"}, item)
		}
	}
	return parts
}

const agentMoveNote = "An issue team change cannot be replayed in full, so the move was left alone."

func finishAgentChange(workspace string, capture *agentChangeCapture, result []byte) *domain.AgentChange {
	var receipt map[string]any
	_ = json.Unmarshal(result, &receipt)
	change := &domain.AgentChange{Action: capture.action, EntityType: capture.entity}
	change.EntityID = firstNonEmpty(receiptString(receipt, "id"), stringArg(capture.args, "id"))
	change.ParentID = firstNonEmpty(receiptString(receipt, "projectId"), receiptString(receipt, "initiativeId"))
	if capture.before != nil {
		change.EntityID, change.Label = capture.before.ID, capture.before.Label
		if change.ParentID == "" {
			change.ParentID = capture.before.ParentID
		}
	}
	change.Label = firstNonEmpty(receiptString(receipt, "identifier"), receiptString(receipt, "name"), receiptString(receipt, "title"), change.Label, stringArg(capture.args, "name"), stringArg(capture.args, "title"))
	change.URL = agentChangePath(receipt, workspace, capture.entity)
	switch capture.action {
	case "created":
		if strings.HasSuffix(capture.entity, "_update") {
			// The card previews the posted update under the project or initiative it belongs to.
			preview := map[string]any{"body": truncateRunes(strings.TrimSpace(receiptString(receipt, "body")), 280), "health": receiptString(receipt, "health")}
			if parent := receiptString(receipt, "name"); parent != "" {
				preview["parent"] = parent
			}
			change.After, _ = json.Marshal(preview)
		}
		change.Undoable = change.EntityID != "" && agentChangeRemovable(capture.entity, receipt)
	case "deleted":
		change.Undoable = change.EntityID != "" && agentChangeTrashTypes[capture.entity]
	case "updated":
		after := capture.after
		if capture.before == nil || after == nil {
			break
		}
		if capture.entity == "issue" {
			moved := capture.before.teamID != after.teamID
			change.TeamChanged = &moved
			if moved {
				change.Note = agentMoveNote
				break
			}
		}
		change.Label = firstNonEmpty(after.Label, change.Label)
		before, next := map[string]any{}, map[string]any{}
		for _, field := range sortedKeys(after.Fields) {
			if capture.names(field) && !agentValuesEqual(capture.before.Fields[field], after.Fields[field]) {
				change.Fields = append(change.Fields, field)
				before[field], next[field] = capture.before.Fields[field], after.Fields[field]
			}
		}
		if len(change.Fields) == 0 {
			break
		}
		beforeRaw, _ := json.Marshal(before)
		afterRaw, _ := json.Marshal(next)
		if len(beforeRaw)+len(afterRaw) > agentChangeMaxBytes {
			change.Note = "This change is too large to undo from the chat."
			break
		}
		change.Before, change.After, change.Undoable = beforeRaw, afterRaw, true
	}
	return change
}

// agentChangePath is the app path of the written entity: the tool's own link, or the slug route of a project or
// initiative (whose receipts are the records themselves).
func agentChangePath(receipt map[string]any, workspace, entity string) string {
	if link := receiptString(receipt, "url"); link != "" {
		if parsed, err := url.Parse(link); err == nil && strings.HasPrefix(parsed.Path, "/") {
			path := parsed.RequestURI()
			if parsed.Fragment != "" {
				path += "#" + parsed.EscapedFragment()
			}
			return path
		}
	}
	if slug := receiptString(receipt, "slugId"); slug != "" && workspace != "" && (entity == "project" || entity == "initiative") {
		return mcpWorkspaceURL(workspace, nil, entity, slug)
	}
	return ""
}

// agentChangeRemovable reports whether a created entity can be removed again by Undo.
func agentChangeRemovable(entity string, receipt map[string]any) bool {
	switch entity {
	case "issue", "project", "initiative", "document", "view", "milestone", "customer":
		return true
	case "skill":
		return receiptString(receipt, "scope") != "team"
	case "project_update", "initiative_update":
		return receiptString(receipt, "projectId") != "" || receiptString(receipt, "initiativeId") != ""
	}
	return false
}

// agentChangeActor is the viewer acting through Flow's tools (the same identity and checks as the agent's own writes).
func (s *server) agentChangeActor(r *http.Request, viewer domain.User) (context.Context, mcpActor) {
	actor := mcpActor{WorkspaceKey: workspaceKey(r), User: viewer, APIKey: domain.APIKey{Scopes: []string{"read", "write"}}}
	if key, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		actor.APIKey = key
	}
	ctx := context.WithValue(r.Context(), authUserContextKey{}, viewer)
	ctx = context.WithValue(ctx, workspaceKeyContextKey{}, workspaceKey(r))
	ctx = store.ContextWithActor(ctx, viewer)
	return ctx, actor
}

// agentEntitySnapshot reads the fields an agent write can change, in the write tool's argument shape (ids for
// references), so a difference can be written back with the same tool.
func (s *server) agentEntitySnapshot(ctx context.Context, actor mcpActor, entity, query, parent string, deleting bool) (agentEntitySnapshot, bool, error) {
	if query == "" {
		return agentEntitySnapshot{}, false, nil
	}
	data, err := s.mcpWorkspaceData(ctx, actor)
	if err != nil {
		return agentEntitySnapshot{}, false, err
	}
	snapshot, found := s.agentEntitySnapshotFrom(ctx, actor, data, entity, query, parent, deleting)
	return snapshot, found, nil
}

func (s *server) agentEntitySnapshotFrom(ctx context.Context, actor mcpActor, data domain.Bootstrap, entity, query, parent string, deleting bool) (agentEntitySnapshot, bool) {
	switch entity {
	case "issue":
		if s.hydrateMCPIssueArguments(ctx, actor, &data, map[string]any{"id": query}) != nil {
			break
		}
		issue, err := mcpFindIssue(data, query)
		if err == nil {
			return agentSnapshotOf(issue, "")
		}
	case "project":
		if project, err := mcpFindProject(data, query); err == nil {
			return agentSnapshotOf(project, "")
		}
	case "initiative":
		if initiative, err := mcpFindInitiative(data, query); err == nil {
			return agentSnapshotOf(initiative, "")
		}
	case "document":
		if document, err := s.mcpDocumentTarget(ctx, data, query, deleting); err == nil {
			return agentSnapshotOf(document, "")
		}
	case "view":
		if view, err := mcpFindView(data, query); err == nil {
			return agentSnapshotOf(view, "")
		}
	case "skill":
		for _, skill := range data.AgentSkills {
			if skill.UserID == actor.User.ID && equalFoldAny(query, skill.ID, skill.Name) {
				return agentSnapshotOf(skill, "")
			}
		}
	case "milestone":
		if project, err := mcpFindProject(data, parent); err == nil {
			for _, milestone := range store.ChildrenOf(&project).Milestones() {
				if equalFoldAny(query, milestone.ID, milestone.Name) {
					return agentSnapshotOf(milestone, project.ID)
				}
			}
		}
	}
	return agentEntitySnapshot{}, false
}

func agentViewFields(view domain.SavedView) map[string]any {
	return map[string]any{
		"name": view.Name, "description": view.Description, "icon": view.Icon, "color": view.Color,
	}
}

func agentSnapshotOf(record any, parentID string) (agentEntitySnapshot, bool) {
	var snapshot agentEntitySnapshot
	switch item := record.(type) {
	case projectWithoutLinks:
		// A list that the answer leaves out is unknown, not empty.
		project := item.Project
		if item.TeamIDs != nil {
			project.TeamIDs = *item.TeamIDs
		}
		if item.Initiatives != nil {
			project.Initiatives = *item.Initiatives
		}
		known, ok := agentSnapshotOf(project, parentID)
		if item.TeamIDs == nil {
			delete(known.Fields, "setTeams")
		}
		if item.Initiatives == nil {
			delete(known.Fields, "setInitiatives")
		}
		return known, ok
	case domain.Issue:
		issue := item
		var estimate any
		if issue.Estimate != nil {
			estimate = *issue.Estimate
		}
		snapshot = agentEntitySnapshot{ID: issue.ID, teamID: issue.Team.ID, Label: issue.Identifier, Fields: map[string]any{
			"title": issue.Title, "description": issue.Description, "state": issue.State.ID, "priority": issue.Priority,
			"assignee": userIDOf(issue.Assignee), "project": issueProjectID(&issue), "cycle": derefString(issue.CycleID), "labels": sortedStrings(issueLabelIDs(issue.Labels)),
			"parentId": derefString(issue.ParentID), "dueDate": derefString(issue.DueDate), "estimate": estimate,
		}}
	case domain.Project:
		project := item
		snapshot = agentEntitySnapshot{ID: project.ID, Label: project.Name, Fields: map[string]any{
			"name": project.Name, "summary": project.Summary, "description": project.Description, "icon": project.Icon,
			"color": project.Color, "priority": project.Priority, "state": project.Status.ID, "lead": userIDOf(project.Lead),
			"startDate": derefString(project.StartDate), "targetDate": derefString(project.TargetDate),
			"labels": sortedStrings(project.LabelIDs), "setTeams": sortedStrings(project.TeamIDs), "setInitiatives": sortedStrings(project.Initiatives),
		}}
	case domain.Initiative:
		initiative := item
		snapshot = agentEntitySnapshot{ID: initiative.ID, Label: initiative.Name, Fields: map[string]any{
			"name": initiative.Name, "summary": initiative.Summary, "description": initiative.Description, "icon": initiative.Icon,
			"color": initiative.Color, "status": initiative.Status, "priority": initiative.Priority, "owner": userIDOf(initiative.Owner),
			"targetDate": derefString(initiative.TargetDate), "labels": sortedStrings(initiative.LabelIDs), "leadTeam": initiative.LeadTeamID,
		}}
	case domain.Document:
		document := item
		snapshot = agentEntitySnapshot{ID: document.ID, Label: document.Title, Fields: map[string]any{
			"title": document.Title, "content": document.Content, "icon": document.Icon, "color": document.Color,
		}}
	case domain.SavedView:
		snapshot = agentEntitySnapshot{ID: item.ID, Label: item.Name, Fields: agentViewFields(item)}
	case domain.PersonalAgentSkill:
		skill := item
		snapshot = agentEntitySnapshot{ID: skill.ID, Label: skill.Name, Fields: map[string]any{"name": skill.Name, "instructions": skill.Instructions}}
	case domain.ProjectMilestone:
		milestone := item
		snapshot = agentEntitySnapshot{ID: milestone.ID, ParentID: parentID, Label: milestone.Name, Fields: map[string]any{
			"name": milestone.Name, "description": milestone.Description, "targetDate": derefString(milestone.TargetDate),
		}}
	default:
		return snapshot, false
	}
	// Compare and store JSON-shaped values ([]any, float64), as the tools receive them.
	var normalized map[string]any
	if jsonClone(snapshot.Fields, &normalized) != nil {
		return snapshot, false
	}
	snapshot.Fields = normalized
	return snapshot, true
}

// agentValuesEqual compares snapshot values; text compares ignoring whitespace differences (editors re-save
// Markdown with their own spacing).
func agentValuesEqual(left, right any) bool {
	leftText, leftIsText := left.(string)
	rightText, rightIsText := right.(string)
	if leftIsText || rightIsText {
		if left == nil {
			leftText, leftIsText = "", true
		}
		if right == nil {
			rightText, rightIsText = "", true
		}
		return leftIsText && rightIsText && strings.Join(strings.Fields(leftText), " ") == strings.Join(strings.Fields(rightText), " ")
	}
	leftRaw, _ := json.Marshal(left)
	rightRaw, _ := json.Marshal(right)
	return string(leftRaw) == string(rightRaw)
}

// ---------------------------------------------------------------- undo / restore

type agentChangeActionInput struct {
	// PartIDs limits the action to these tool-call parts (one card); empty means every change in the reply.
	PartIDs []string `json:"partIds,omitempty"`
}

type agentChangeConflict struct{ message string }

func (e agentChangeConflict) Error() string { return e.message }

type agentLabelReplayKey struct{}
type agentLabelReplay struct{ add, remove, skipped []string }

// Check the locked choice and ensure both sides of a swap still fit a single-choice group.
func (r *agentLabelReplay) filter(data *domain.Bootstrap, issue *domain.Issue, input *domain.IssueUpdateInput) {
	live := issueLabelIDs(issue.Labels)
	changed := map[string]bool{}
	added, removed := map[string]int{}, map[string]int{}
	for _, label := range data.Labels {
		group := label.GroupID
		remove := slices.Contains(input.RemovedLabelIDs, label.ID)
		if remove {
			removed[group]++
		}
		if slices.Contains(input.AddedLabelIDs, label.ID) {
			added[group]++
		}
		if group != "" && (slices.Contains(live, label.ID) != remove || added[group] > 1 || removed[group] > 1) && !labelGroupMultiSelect(data, group) {
			changed[group] = true
		}
	}
	r.skipped = nil
	skip := func(id string) bool {
		label := labelByID(data, id)
		switch {
		case label == nil:
			r.skipped = append(r.skipped, "label "+id+" (deleted)")
		case changed[label.GroupID]:
			r.skipped = append(r.skipped, "label "+id+" (group differs)")
		default:
			return slices.Contains(input.RemovedLabelIDs, id) != slices.Contains(live, id)
		}
		return true
	}
	r.add, r.remove = slices.DeleteFunc(slices.Clone(input.AddedLabelIDs), skip), slices.DeleteFunc(slices.Clone(input.RemovedLabelIDs), skip)
	input.AddedLabelIDs, input.RemovedLabelIDs = r.add, r.remove
}

// agentChangeLocks serializes Undo and Restore of one reply's change cards
// within this server; withAgentChangeLock adds the cross-server lock.
var agentChangeLocks sync.Map // digest prefix to one-slot channel

// agentChangeTargetsHook, when set (tests only), runs after an Undo or
// Restore chose the changes it applies, while it holds the reply's lock.
var agentChangeTargetsHook func()

// withAgentChangeLock runs action while no other Undo or Restore of the same
// agent reply runs, on this server or another one sharing the database: both
// would read the change cards as not yet applied and revert the same writes
// twice. Across servers it takes the Redis lock named after the reply (not
// the workspace's own lock, which the writes inside take).
func (s *server) withAgentChangeLock(ctx context.Context, workspace, sessionID, messageID string, action func() error) error {
	digest := sha256.Sum256([]byte(workspace + "\x00" + sessionID + "\x00" + messageID))
	slot, _ := agentChangeLocks.LoadOrStore(digest[0], make(chan struct{}, 1))
	lock := slot.(chan struct{})
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.coordinator != nil {
		return s.coordinator.WithWorkspaceLock(ctx, "agent-change-"+fmt.Sprintf("%x", digest), action)
	}
	return action()
}

// undoAgentMessageChanges reverts the writes an agent reply made (the reference app's Undo on a result card).
func (s *server) undoAgentMessageChanges(w http.ResponseWriter, r *http.Request) {
	s.applyAgentMessageChanges(w, r, true)
}

// restoreAgentMessageChanges re-applies writes that were undone (the reference app's Restore).
func (s *server) restoreAgentMessageChanges(w http.ResponseWriter, r *http.Request) {
	s.applyAgentMessageChanges(w, r, false)
}

func (s *server) applyAgentMessageChanges(w http.ResponseWriter, r *http.Request, undo bool) {
	var input agentChangeActionInput
	if r.ContentLength != 0 && !decodeJSON(w, r, &input) {
		return
	}
	sessionID, messageID := r.PathValue("id"), r.PathValue("messageId")
	ctx, admission := store.WithInteractiveWrite(r.Context(), time.Time{}, s.store)
	ctx, cancel := context.WithDeadline(ctx, admission.Deadline())
	defer cancel()
	workspace := firstNonEmpty(workspaceKey(r), s.store.DefaultWorkspaceKey())
	r = r.WithContext(context.WithValue(ctx, workspaceKeyContextKey{}, workspace))
	read, err := s.readAgentConversation(r, sessionID, false)
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	sessionID = read.Session.ID
	read.Close()
	answered := false
	if err := s.withAgentChangeLock(r.Context(), workspaceKey(r), sessionID, messageID, func() error {
		s.applyAgentMessageChangesLocked(w, r, input, sessionID, messageID, undo)
		answered = true
		return nil
	}); err != nil && !answered {
		writeError(w, http.StatusConflict, "This reply's changes are being undone or restored; try again")
	}
}

func (s *server) applyAgentMessageChangesLocked(w http.ResponseWriter, r *http.Request, input agentChangeActionInput, sessionID, messageID string, undo bool) {
	// Another server may have just undone or restored these changes: read the
	// chat as stored, not as this server's copy has it.
	if err := s.store.RefreshMetadataRecord(r.Context(), workspaceKey(r), "agentSessions", sessionID); err != nil {
		writeInternalError(w, r, err)
		return
	}
	data := s.workspaceData(r)
	session, err := ownedAgentSession(&data, sessionID)
	if err != nil || session.ID != sessionID {
		writeError(w, http.StatusNotFound, "agent chat not found")
		return
	}
	index := slices.IndexFunc(session.Messages, func(item domain.AgentMessage) bool { return item.ID == messageID && item.Role == "assistant" })
	if index < 0 {
		writeError(w, http.StatusNotFound, "agent reply not found")
		return
	}
	if session.Messages[index].Status == agentMessageStreaming {
		writeError(w, http.StatusConflict, "Wait for the reply to finish before using Undo or Restore.")
		return
	}
	type target struct {
		partID string
		call   domain.AgentToolCall
	}
	var targets []target
	done, warning := "Restored", "This change may already be restored. Check it first."
	if undo {
		done, warning = "Undone", "This change may already be undone. Check it first."
	}
	outcome := func(change *domain.AgentChange) string {
		if len(change.Skipped) > 0 {
			return "Partially " + strings.ToLower(done) + ". Kept " + strings.Join(change.Skipped, ", ") + "."
		}
		return done
	}
	outcomes := map[string]string{}
	answer := struct {
		domain.AgentSession
		Outcomes        map[string]string `json:"outcomes"`
		ConflictReasons map[string]string `json:"conflictReasons,omitempty"`
	}{*session, outcomes, map[string]string{}}
	var failure error
	parts := slices.Clone(session.Messages[index].Parts)
	if undo {
		slices.Reverse(parts)
	}
	for _, part := range parts {
		call := part.ToolCall
		if call == nil || call.Change == nil {
			continue
		}
		warned := !call.Change.Undoable && strings.HasPrefix(call.Change.Note, "This change may")
		if len(input.PartIDs) > 0 && !slices.Contains(input.PartIDs, part.ID) && (!warned || len(input.PartIDs) == 1) {
			continue
		}
		already := (call.Change.State == "undone") == undo && (undo || call.Change.UpdatedAt != nil)
		eligible := call.Change.Undoable && (call.Change.State == "undone") != undo
		if !warned && !already && !eligible {
			continue
		}
		if failure != nil {
			outcomes[part.ID] = "Not started"
		} else if warned {
			failure = errors.New(call.Change.Note)
			outcomes[part.ID] = call.Change.Note
		} else if already {
			outcomes[part.ID] = outcome(call.Change)
		} else {
			outcomes[part.ID] = "Not started"
			targets = append(targets, target{partID: part.ID, call: *call})
		}
	}
	if len(outcomes) == 0 {
		message := "There is nothing to undo in this reply"
		if !undo {
			message = "There is nothing to restore in this reply"
		}
		if len(input.PartIDs) == 0 {
			writeError(w, http.StatusConflict, message)
			return
		}
		failure = errors.New(message)
	}
	for _, id := range input.PartIDs {
		outcomes[id] = cmp.Or(outcomes[id], "Not saved")
	}
	if len(targets) > 0 && agentChangeTargetsHook != nil {
		agentChangeTargetsHook()
	}
	ctx, actor := s.agentChangeActor(r, data.Viewer)
	// The reverted records change on the server only: publish their realtime events to this tab too (the client did
	// not apply them locally), so an open editor shows the restored text right away.
	ctx = store.ContextWithRealtimeClient(ctx, "")
	var updated domain.AgentSession
	pending := func(item target) *domain.AgentChange {
		marker := *item.call.Change
		marker.Note, marker.Undoable = warning, false
		return &marker
	}
	cardCtx := store.WithDeliveryWorkspace(r.Context(), data.Workspace.ID)
	payload := map[string]any{"messageId": messageID, "undo": undo}
	saveCard := func(changes map[string]*domain.AgentChange) error {
		return s.mutateAgentConversationFor(cardCtx, workspaceKey(r), data.Viewer.ID, sessionID, "agent.message_changes", payload, false, func(current *domain.AgentSession) (*domain.AgentActivity, error) {
			// The writer also accepts slugs. Only edit the session locked for this reply.
			if current.ID != sessionID || data.Workspace.ID == "" {
				return nil, errNotFound
			}
			for messageIndex := range current.Messages {
				message := &current.Messages[messageIndex]
				if message.ID != messageID {
					continue
				}
				for id, change := range changes {
					i := slices.IndexFunc(message.Parts, func(part domain.AgentMessagePart) bool {
						return part.ID == id && part.ToolCall != nil
					})
					if i < 0 {
						return nil, errNotFound
					}
					call := *message.Parts[i].ToolCall
					call.Change = change
					message.Parts[i].ToolCall = &call
				}
				updated = *current
				return nil, nil
			}
			return nil, errNotFound
		})
	}
	// Only the first Undo warning precedes all entity writes. Confirm it
	// from the owned conversation while the reply lock is still held.
	warningStored := func(item target, marker *domain.AgentChange) bool {
		read, err := s.store.ReadAgentConversation(cardCtx, workspaceKey(r), data.Viewer.ID, sessionID, false)
		if err != nil {
			return false
		}
		defer read.Close()
		return read.Session.ID == sessionID && slices.ContainsFunc(read.Session.Messages, func(m domain.AgentMessage) bool {
			return m.ID == messageID && m.Role == "assistant" && m.Status != agentMessageStreaming &&
				slices.ContainsFunc(m.Parts, func(part domain.AgentMessagePart) bool {
					return part.ID == item.partID && part.ToolCall != nil &&
						agentToolCallKey(*part.ToolCall) == agentToolCallKey(item.call) && jsonEqual(part.ToolCall.Change, marker)
				})
		})
	}
	succeeded := len(targets) == 0 && failure == nil
	for i, item := range targets {
		if ctx.Err() != nil {
			failure = cmp.Or(failure, ctx.Err())
			break
		}
		original := item.call.Change
		recreate := !undo && original.Action == "created" && !agentChangeTrashTypes[original.EntityType]
		if undo && i == 0 || recreate {
			marker := pending(item)
			err := saveCard(map[string]*domain.AgentChange{item.partID: marker})
			if err != nil && (!undo || !store.MayHaveCommitted(err) || !warningStored(item, marker) || ctx.Err() != nil) {
				outcomes[item.partID], failure = "Not saved", err
				break
			}
			answer.AgentSession = updated
		}
		change, err := s.applyAgentChange(ctx, actor, item.call, undo)
		applied := err == nil
		uncertain := store.MayHaveCommitted(err)
		if uncertain {
			change = *pending(item)
		} else if err != nil {
			outcomes[item.partID] = "Not saved"
			if _, conflict := errors.AsType[agentChangeConflict](err); conflict || errors.Is(err, errConflict) {
				outcomes[item.partID] = "Conflict"
				answer.ConflictReasons[item.partID] = err.Error()
			}
			failure = cmp.Or(failure, err)
			if !undo && !recreate {
				continue
			}
			change = *original
		}
		// Save the next Undo warning with this step's result. Only the first
		// warning needs a separate write, even when undoing a whole reply.
		changes := map[string]*domain.AgentChange{item.partID: &change}
		if undo && !uncertain && i+1 < len(targets) {
			next := targets[i+1]
			changes[next.partID] = pending(next)
		}
		// Only the card can be retried within the remaining request budget.
		for attempt := 0; attempt < 2 && (attempt == 0 || ctx.Err() == nil); attempt++ {
			err = saveCard(changes)
			if err == nil {
				answer.AgentSession = updated
				break
			}
		}
		if uncertain || err != nil {
			delete(answer.ConflictReasons, item.partID)
			outcomes[item.partID], failure = warning, errors.New(warning)
			break
		}
		if applied {
			outcomes[item.partID], succeeded = outcome(&change), true
		}
	}
	answer.AgentSession = s.withAgentBodies(r, answer.AgentSession)
	if !succeeded {
		status := http.StatusConflict
		switch {
		case errors.Is(failure, errNotFound):
			status = http.StatusNotFound
		case errors.Is(failure, store.ErrAuthForbidden):
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]any{"error": failure.Error(), "current": answer})
		return
	}
	writeJSON(w, http.StatusOK, answer)
}

// applyAgentChange undoes (or, with undo false, re-applies) one recorded change and returns its new record.
func (s *server) applyAgentChange(ctx context.Context, actor mcpActor, call domain.AgentToolCall, undo bool) (domain.AgentChange, error) {
	// Release this step's authorization reads before the card write or next step needs a cold slot.
	ctx, finish := beginIndependentMetadataOutputReads(store.WithColdTool(store.WithAuxiliaryWrite(ctx)))
	defer finish()
	change := *call.Change
	if change.EntityType == "issue" && change.Action == "updated" {
		moved := change.Note == agentMoveNote || slices.Contains(change.Fields, "team")
		if change.TeamChanged != nil {
			moved = moved || *change.TeamChanged
		}
		// Only earlier cards need to infer a move from the identifier or its effects.
		var args, after map[string]any
		if change.TeamChanged == nil && !moved && json.Unmarshal(call.Arguments, &args) == nil && stringArg(args, "team") != "" && json.Unmarshal(change.After, &after) == nil {
			id := normalizeAgentReference(stringArg(args, "id"), true)
			moved = issueIdentifierPattern.MatchString(id) && issueIdentifierPattern.MatchString(change.Label) && !strings.EqualFold(id, change.Label)
			for _, field := range []string{"estimate", "cycle", "project", "labels"} {
				implicit := slices.Contains(change.Fields, field) && !hasAnyArg(args, field)
				moved = moved || implicit && (field == "labels" || after[field] == nil || after[field] == "")
			}
			var before struct{ State string }
			if !moved && slices.Contains(change.Fields, "state") && json.Unmarshal(change.Before, &before) == nil {
				catalog, err := s.issueWorkflowCatalog(ctx, actor.WorkspaceKey)
				if err != nil {
					return change, err
				}
				from := findWorkflowState(catalog.States, before.State, "")
				to := findWorkflowState(catalog.States, stringArg(after, "state"), "")
				moved = from != nil && to != nil && from.TeamID != to.TeamID
			}
		}
		if moved {
			return change, agentChangeConflict{agentMoveNote}
		}
	}
	ctx = context.WithValue(ctx, agentReplayKey{}, change.EntityID)
	var err error
	switch {
	case change.Action == "updated":
		change, err = s.applyAgentFieldChange(ctx, actor, change, undo)
	case change.Action == "created" && undo, change.Action == "deleted" && !undo:
		err = s.removeAgentChangeEntity(ctx, actor, change)
	case change.Action == "created":
		change, err = s.recreateAgentChangeEntity(ctx, actor, change, call)
	default: // undoing a delete
		err = s.restoreAgentChangeEntity(ctx, actor, change)
	}
	if err != nil && store.WriteMayHaveCommitted(ctx) {
		return change, store.ErrCommitOutcomeUnknown
	}
	if err != nil {
		return change, err
	}
	change.State = ""
	if undo {
		change.State = "undone"
		if change.Action == "created" && agentChangePermanentTypes[change.EntityType] {
			change.Undoable = false
			change.Note = fmt.Sprintf("%s was deleted permanently and can't be restored.", agentChangeName(change))
		}
	}
	now := time.Now().UTC()
	change.UpdatedAt = &now
	return change, nil
}

// applyAgentFieldChange writes back the fields the agent changed that still hold the value it left (undo) or the value
// it replaced (restore). Fields someone changed since are left alone; when that is every field nothing is written.
func (s *server) applyAgentFieldChange(ctx context.Context, actor mcpActor, change domain.AgentChange, undo bool) (domain.AgentChange, error) {
	var before, after map[string]any
	if json.Unmarshal(change.Before, &before) != nil || json.Unmarshal(change.After, &after) != nil {
		return change, fmt.Errorf("this change has no snapshot to undo")
	}
	expected, target := after, before
	if !undo {
		expected, target = before, after
	}
	current, found, err := s.agentEntitySnapshot(ctx, actor, change.EntityType, change.EntityID, change.ParentID, false)
	if err != nil {
		return change, err
	}
	if !found || current.ID != change.EntityID || change.EntityType == "milestone" && current.ParentID != change.ParentID {
		return change, agentChangeConflict{fmt.Sprintf("%s no longer exists", agentChangeName(change))}
	}
	args := map[string]any{"id": change.EntityID}
	if change.EntityType == "milestone" {
		args["project"] = change.ParentID
	}
	written, conflicts := []string{}, slices.Clone(change.Skipped)
	var labels agentLabelReplay
	for _, field := range change.Fields {
		switch {
		case slices.Contains(change.Skipped, field):
		case change.EntityType == "issue" && field == "labels":
			labels.add, labels.remove = diffStrings(stringsArg(expected, field), stringsArg(target, field))
			ctx = context.WithValue(ctx, agentLabelReplayKey{}, &labels)
			written = append(written, field)
		case agentValuesEqual(current.Fields[field], expected[field]):
			args[field] = target[field]
			written = append(written, field)
		case agentValuesEqual(current.Fields[field], target[field]):
		default:
			conflicts = append(conflicts, field)
		}
	}
	if len(written) == 0 {
		return change, agentChangeConflict{fmt.Sprintf("%s changed after the agent's edit (%s), so nothing was changed", agentChangeName(change), strings.Join(change.Fields, ", "))}
	}
	var replay *agentViewReplay
	var normalized bool
	if change.EntityType == "view" {
		replay = &agentViewReplay{fields: written, expected: expected}
		ctx = context.WithValue(ctx, agentViewReplayKey{}, replay)
	} else if change.EntityType == "issue" {
		ctx = context.WithValue(ctx, agentIssueReplayKey{}, &normalized)
	}
	if _, err := s.callFlowTool(ctx, actor, agentChangeSaveTools[change.EntityType], args); err != nil {
		// The internal PATCH returns only the public error message.
		if normalized {
			return change, agentChangeConflict{fmt.Sprintf("%s changed after the agent's edit (%s), so nothing was changed", agentChangeName(change), strings.Join(written, ", "))}
		}
		if replay != nil && replay.conflict != "" {
			return change, agentChangeConflict{fmt.Sprintf("%s changed after the agent's edit (%s), so nothing was changed", agentChangeName(change), replay.conflict)}
		}
		return change, err
	}
	if labels.add != nil {
		if len(labels.add)+len(labels.remove) == 0 {
			written = removeString(written, "labels")
		}
		if len(written) == 0 {
			return change, agentChangeConflict{fmt.Sprintf("%s changed after the agent's edit (%s), so nothing was changed", agentChangeName(change), cmp.Or(strings.Join(labels.skipped, ", "), "labels"))}
		}
		// The opposite action may replay only the labels this step actually changed.
		expected["labels"], target["labels"] = labels.remove, labels.add
		change.Before, _ = json.Marshal(before)
		change.After, _ = json.Marshal(after)
		conflicts = append(conflicts, labels.skipped...)
	}
	change.Fields = written
	if len(conflicts) > 0 {
		change.Skipped = conflicts
		change.Note = fmt.Sprintf("Left %s as is: it changed after the agent's edit.", strings.Join(conflicts, ", "))
	}
	return change, nil
}

// removeAgentChangeEntity deletes an entity the agent created (trash-backed types go to the trash; customers are
// deleted permanently).
func (s *server) removeAgentChangeEntity(ctx context.Context, actor mcpActor, change domain.AgentChange) error {
	id := change.EntityID
	var err error
	var missing bool
	switch change.EntityType {
	case "issue":
		path := "/api/issue-records/" + pathID(id)
		if change.Action == "created" {
			path += "?subIssues=keep"
		}
		_, err = s.invokeMCPRoute(ctx, actor, http.MethodDelete, path, map[string]string{"id": id}, nil, s.issueRecordAlias(s.deleteIssue))
	case "document":
		_, err = s.callFlowTool(ctx, actor, "delete_document", map[string]any{"id": id})
	case "project":
		_, err = s.invokeMCPRoute(ctx, actor, http.MethodDelete, "/api/projects/"+pathID(id), map[string]string{"id": id}, nil, s.deleteProject)
	case "initiative":
		_, err = s.invokeMCPRoute(ctx, actor, http.MethodDelete, "/api/initiatives/"+pathID(id), map[string]string{"id": id}, nil, s.deleteInitiative)
	case "customer":
		_, err = s.invokeMCPRoute(ctx, actor, http.MethodDelete, "/api/customers/"+pathID(id), map[string]string{"id": id}, nil, s.deleteCustomer)
	case "view":
		ctx = context.WithValue(ctx, missingSavedViewKey{}, &missing)
		_, err = s.invokeMCPRoute(ctx, actor, http.MethodDelete, "/api/views/"+pathID(id), map[string]string{"id": id}, nil, s.deleteSavedView)
	case "skill":
		_, err = s.invokeMCPRoute(ctx, actor, http.MethodDelete, "/api/agent/skills/"+pathID(id), map[string]string{"id": id}, nil, s.deleteAgentSkill)
	case "milestone":
		_, err = s.invokeMCPRoute(ctx, actor, http.MethodDelete, "/api/projects/"+pathID(change.ParentID)+"/milestones/"+pathID(id), map[string]string{"id": change.ParentID, "milestoneId": id}, nil, s.deleteProjectMilestone)
	case "project_update":
		_, err = s.invokeMCPRoute(ctx, actor, http.MethodDelete, "/api/projects/"+pathID(change.ParentID)+"/updates/"+pathID(id), map[string]string{"id": change.ParentID, "updateId": id}, nil, s.deleteProjectUpdate)
	case "initiative_update":
		_, err = s.invokeMCPRoute(ctx, actor, http.MethodDelete, "/api/initiatives/"+pathID(change.ParentID)+"/updates/"+pathID(id), map[string]string{"id": change.ParentID, "updateId": id}, nil, s.deleteInitiativeUpdate)
	default:
		err = fmt.Errorf("%s can't be undone", agentChangeName(change))
	}
	if err != nil && (missing || strings.Contains(strings.ToLower(err.Error()), "not found")) {
		return agentChangeConflict{fmt.Sprintf("%s no longer exists", agentChangeName(change))}
	}
	return err
}

// restoreAgentChangeEntity brings a trashed entity back (Restore after undoing a create, Undo after a delete).
func (s *server) restoreAgentChangeEntity(ctx context.Context, actor mcpActor, change domain.AgentChange) error {
	if !agentChangeTrashTypes[change.EntityType] {
		return fmt.Errorf("%s can't be restored", agentChangeName(change))
	}
	for _, entry := range s.store.TrashSnapshot(actor.WorkspaceKey) {
		if entry.ResourceType == change.EntityType && entry.ResourceID == change.EntityID {
			_, err := s.invokeMCPRoute(ctx, actor, http.MethodPost, "/api/trash/"+pathID(entry.ID)+"/restore", map[string]string{"id": entry.ID}, nil, s.restoreTrashEntry)
			return err
		}
	}
	return agentChangeConflict{fmt.Sprintf("%s is no longer in the trash", agentChangeName(change))}
}

// recreateAgentChangeEntity re-applies a create that was undone: trashed entities come back from the trash, the
// others (views, skills, milestones, updates) are created again from the agent's original arguments.
func (s *server) recreateAgentChangeEntity(ctx context.Context, actor mcpActor, change domain.AgentChange, call domain.AgentToolCall) (domain.AgentChange, error) {
	if agentChangeTrashTypes[change.EntityType] {
		return change, s.restoreAgentChangeEntity(ctx, actor, change)
	}
	var args map[string]any
	if json.Unmarshal(call.Arguments, &args) != nil || args == nil {
		return change, fmt.Errorf("%s can't be restored", agentChangeName(change))
	}
	if change.ParentID != "" && (change.EntityType == "milestone" || change.EntityType == "view") {
		args["project"] = change.ParentID
	}
	result, err := s.callFlowTool(ctx, actor, strings.TrimPrefix(call.Name, "mcp__flow."), args)
	if err != nil {
		return change, err
	}
	var receipt map[string]any
	if jsonClone(result, &receipt) == nil {
		change.EntityID = firstNonEmpty(receiptString(receipt, "id"), change.EntityID)
	}
	return change, nil
}

func agentChangeName(change domain.AgentChange) string {
	kind := strings.ReplaceAll(change.EntityType, "_", " ")
	if change.Label == "" {
		return "The " + kind
	}
	return fmt.Sprintf("%s %q", strings.ToUpper(kind[:1])+kind[1:], change.Label)
}

func receiptString(receipt map[string]any, key string) string {
	value, _ := receipt[key].(string)
	return value
}

func userIDOf(user *domain.User) string {
	if user == nil {
		return ""
	}
	return user.ID
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func sortedStrings(values []string) []string {
	sorted := append([]string{}, values...)
	slices.Sort(sorted)
	return sorted
}

func sortedKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
