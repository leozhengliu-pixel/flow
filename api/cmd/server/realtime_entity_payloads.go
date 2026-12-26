package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Realtime entity payloads let a client apply a document, project or
// initiative change locally instead of reloading the workspace metadata (tens
// of MiB in a large workspace) on every event. The stream's viewer gets the
// entity as their own bootstrap would show it:
//
//   - a document they may open, as stored (its favorite flag is per viewer and
//     left out), plus the document's comments for a comment event;
//   - a project or initiative they may see, with team, dependency, project and
//     parent links narrowed to the ones they may see, and no issue count (a
//     private team's backlog size);
//   - for an update event, the project's or initiative's updates as their
//     updates endpoint lists them;
//   - nothing else from the mutation input, which can name hidden teams.
//
// A change that moves a project or initiative between teams (or rewires its
// links) can change what the viewer sees beyond the entity: the payload says
// scopeChanged and the client reloads its metadata once. A document's access
// is the document's own, so a document moved out of a viewer's reach goes to
// that viewer as a bare removal.

// realtimeEntityPayloadKeys are the mutation input fields kept beside the
// entity: identifiers of the changed child, never other resources' links.
// progressHistory tells an open project that its chart can be read again.
var realtimeEntityPayloadKeys = []string{"commentId", "parentId", "updateId", "projectId", "initiativeId", "milestoneId", "resourceId", "id", "deleted", "state", "progressHistory"}

// realtimeScopeFields are the input fields of an update that change which
// resources the entity links to (and so who sees it, or what they see).
var realtimeScopeFields = map[string][]string{
	"project.updated":    {"teamIds", "initiatives", "dependencyIds", "dependencyRelations"},
	"initiative.updated": {"leadTeamId", "contributingTeamIds", "projectIds", "parentInitiativeIds"},
	"document.updated":   {"teamIds", "projectIds", "issueId"},
}

func realtimeScopeChanged(event domain.RealtimeEvent) bool {
	fields := realtimeScopeFields[event.Type]
	if len(fields) == 0 {
		return false
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(event.Payload, &payload) != nil {
		return false
	}
	return slices.ContainsFunc(fields, func(field string) bool { _, ok := payload[field]; return ok })
}

// realtimeEntityPayload builds {entity, kept input fields, extra}.
func realtimeEntityPayload(event domain.RealtimeEvent, entity any, extra map[string]any) json.RawMessage {
	encoded, _ := json.Marshal(realtimeEntityPayloadValue(event, entity, extra))
	return encoded
}

func realtimeEntityPayloadValue(event domain.RealtimeEvent, entity any, extra map[string]any) map[string]any {
	var input map[string]json.RawMessage
	_ = json.Unmarshal(event.Payload, &input)
	payload := map[string]any{}
	for _, key := range realtimeEntityPayloadKeys {
		if value, ok := input[key]; ok {
			payload[key] = value
		}
	}
	for key, value := range extra {
		payload[key] = value
	}
	if entity != nil {
		payload["entity"] = entity
	}
	return payload
}

// bareRealtimeEvent keeps only the event's identity and the given payload.
func bareRealtimeEvent(event domain.RealtimeEvent, payload map[string]any) domain.RealtimeEvent {
	bare := domain.RealtimeEvent{ID: event.ID, Seq: event.Seq, Type: event.Type, AggregateID: event.AggregateID, ClientID: event.ClientID, ActorID: event.ActorID, CreatedAt: event.CreatedAt}
	if len(payload) > 0 {
		bare.Payload, _ = json.Marshal(payload)
	}
	return bare
}

func keepStrings(values []string, keep func(string) bool) []string {
	kept := make([]string, 0, len(values))
	for _, value := range values {
		if keep(value) {
			kept = append(kept, value)
		}
	}
	return kept
}

// realtimeProjectView is a project as the viewer's paged bootstrap shows it.
// It copies the slices it narrows: the project belongs to the shared snapshot.
func realtimeProjectView(rules *pulseRules, viewer pulseViewer, project domain.Project) domain.Project {
	project.TeamIDs = keepStrings(project.TeamIDs, func(id string) bool { return viewer.Visible[id] })
	project.DependencyIDs = keepStrings(project.DependencyIDs, func(id string) bool { return rules.projectVisible(viewer, rules.projects[id]) })
	project.IssueCount = 0
	return project
}

// realtimeInitiativeView is an initiative as the viewer's bootstrap shows it
// (filterBootstrapTeams): links to hidden projects, teams and initiatives are
// removed and the parents come from the initiative relations.
func realtimeInitiativeView(rules *pulseRules, viewer pulseViewer, initiative domain.Initiative) domain.Initiative {
	initiative.ProjectIDs = keepStrings(initiative.ProjectIDs, func(id string) bool { return rules.projectVisible(viewer, rules.projects[id]) })
	initiative.ParentInitiativeIDs = keepStrings(rules.initiativeParents[initiative.ID], func(id string) bool {
		return rules.initiativeVisible(viewer, rules.initiatives[id])
	})
	if !viewer.Visible[initiative.LeadTeamID] {
		initiative.LeadTeamID = ""
	}
	initiative.ContributingTeamIDs = keepStrings(initiative.ContributingTeamIDs, func(id string) bool { return viewer.Visible[id] })
	// Per-viewer flags: the client keeps its own.
	initiative.Favorite, initiative.Subscribed = false, false
	return initiative
}

// pagedPulseSourceEvent authorizes and projects a project or initiative event
// for a paged client, whose request metadata carries no projects or
// initiatives: the aggregate's visibility is checked against the shared
// project/initiative snapshot with the viewer's teams, and the payload is
// replaced by the viewer's projection of the aggregate. decided is false for
// events of other kinds and for aggregates that are not a project or
// initiative (a relation, an update).
func (s *server) pagedPulseSourceEvent(r *http.Request, data domain.Bootstrap, event domain.RealtimeEvent) (projected domain.RealtimeEvent, visible, decided bool, err error) {
	kind := ""
	switch {
	case strings.HasPrefix(event.Type, "project.") || strings.HasPrefix(event.Type, "project_update."):
		kind = "project"
	case strings.HasPrefix(event.Type, "initiative.") || strings.HasPrefix(event.Type, "initiative_update."):
		kind = "initiative"
	default:
		return event, false, false, nil
	}
	if event.AggregateID == "" {
		return event, false, false, nil
	}
	var snapshot *store.PulseFeedSnapshot
	var rules *pulseRules
	if s.store.BoundedMetadataEnabled() {
		read, ok, err := s.store.BeginPulseRead(r.Context(), workspaceKey(r), false)
		if err != nil {
			return event, false, true, err
		}
		if !ok {
			return event, false, true, nil
		}
		defer read.Close()
		if err := read.LoadSource(r.Context(), kind, event.AggregateID); err != nil {
			return event, false, true, err
		}
		if strings.HasPrefix(event.Type, kind+".update_") {
			if err := read.LoadUpdates(r.Context(), kind, event.AggregateID, nil); err != nil {
				return event, false, true, err
			}
		}
		snapshot = read.Snapshot
		rules = newPulseRules(snapshot)
	} else {
		var ok bool
		snapshot, ok = s.store.PulseSources(workspaceKey(r))
		if !ok {
			return event, false, true, nil
		}
		// One index per installed workspace copy, shared by every stream.
		rules = s.realtime.pulseRulesFor(workspaceKey(r), snapshot)
	}
	role := data.ViewerRole
	if s.authDisabled && role == "" {
		role = "admin"
	}
	viewer := newPulseViewer(snapshot, data.Viewer.ID, role, data.TeamMembers, pulseRestrictTeams(r))
	scopeChanged := s.realtime.scopeChanged(event)
	extra := map[string]any{}
	if scopeChanged {
		extra["scopeChanged"] = true
	}
	if kind == "project" {
		project := rules.projects[event.AggregateID]
		if project == nil {
			if event.Type == "project.deleted" {
				// Gone: who could see it is no longer known, so the signal
				// names neither it nor who deleted it; clients reload.
				return anonymousRealtimeEvent(event), true, true, nil
			}
			return event, false, false, nil
		}
		if !rules.projectVisible(viewer, project) {
			if scopeChanged {
				// It may have just left this viewer's reach: they reload,
				// told neither which project it was nor who moved it.
				return anonymousRealtimeEvent(event), true, true, nil
			}
			return event, false, true, nil
		}
		view := realtimeProjectView(rules, viewer, *project)
		key := event.ID + "|" + strings.Join(view.TeamIDs, ",") + "|" + strings.Join(view.DependencyIDs, ",")
		event.Payload = s.realtime.cachedPayload(key, func() json.RawMessage {
			if strings.HasPrefix(event.Type, "project.update_") {
				// The project's updates as GET /api/projects/{id}/updates lists them.
				updates := append([]domain.ProjectUpdate{}, snapshot.ProjectUpdates[project.ID]...)
				for index := range updates {
					updates[index].Snapshot = nil
				}
				extra["updates"] = updates
			}
			return realtimeEntityPayload(event, view, extra)
		})
		return event, true, true, nil
	}
	initiative := rules.initiatives[event.AggregateID]
	if initiative == nil {
		if event.Type == "initiative.deleted" {
			return anonymousRealtimeEvent(event), true, true, nil
		}
		return event, false, true, nil
	}
	if !rules.initiativeVisible(viewer, initiative) {
		if scopeChanged {
			return anonymousRealtimeEvent(event), true, true, nil
		}
		return event, false, true, nil
	}
	view := realtimeInitiativeView(rules, viewer, *initiative)
	if strings.HasPrefix(event.Type, "initiative.update_") {
		// Removed and reverse-linked references can differ even for readers
		// with identical current initiative links. Project these per reader.
		refs := rules.comparisonReferences(r, viewer)
		updates := append([]domain.InitiativeUpdate{}, snapshot.InitiativeUpdates[initiative.ID]...)
		for index := range updates {
			updates[index].Snapshot = nil
			updates[index].Diff = refs.redact(updates[index].Diff)
		}
		extra["updates"] = updates
		event.Payload = realtimeEntityPayload(event, view, extra)
		return event, true, true, nil
	}
	key := event.ID + "|" + view.LeadTeamID + "|" + strings.Join(view.ContributingTeamIDs, ",") + "|" + strings.Join(view.ProjectIDs, ",") + "|" + strings.Join(view.ParentInitiativeIDs, ",")
	event.Payload = s.realtime.cachedPayload(key, func() json.RawMessage {
		return realtimeEntityPayload(event, view, extra)
	})
	return event, true, true, nil
}

// pagedDocumentEvent authorizes a document event against the document itself, since the realtime metadata carries no
// documents: the viewer gets it when they may open the document (a new one included, which no snapshot of theirs holds
// yet), with the stored document as its entity. A document that is gone (deleted or purged) sends only the bare signal
// (type and id) for clients to drop it; a document moved out of the viewer's reach sends them a bare removal. Drafts
// are their author's alone; a published draft changes the document for everyone who may open it.
func (s *server) pagedDocumentEvent(r *http.Request, data domain.Bootstrap, event domain.RealtimeEvent) (domain.RealtimeEvent, bool) {
	documentID := event.AggregateID
	if strings.HasPrefix(event.Type, "document.draft_") {
		author := s.authDisabled || event.ActorID != "" && event.ActorID == data.Viewer.ID
		if event.Type != "document.draft_published" {
			return event, author
		}
		var input struct {
			DocumentID string `json:"documentId"`
		}
		_ = json.Unmarshal(event.Payload, &input)
		if input.DocumentID == "" {
			return event, author
		}
		documentID = input.DocumentID
	}
	document, ok := s.store.DocumentByID(workspaceKey(r), documentID)
	if !ok {
		// Gone: its readers are no longer known, so the signal does not name it.
		return anonymousRealtimeEvent(event), true
	}
	scopeChanged := s.realtime.scopeChanged(event)
	if s.requestDocumentRole(r.Context(), data, document) == "none" || apiKeyDocumentOutsideScope(r, data, document) {
		if scopeChanged {
			// It may have just left this viewer's reach: an anonymous signal, they reload.
			return anonymousRealtimeEvent(event), true
		}
		return event, false
	}
	document, redacted := redactRealtimeDocument(r, data, document)
	cacheKey := event.ID + "|document"
	if redacted {
		cacheKey += "|" + strings.Join(document.TeamIDs, ",") + "|" + document.IssueID
	}
	event.Payload = s.realtime.cachedPayload(cacheKey, func() json.RawMessage {
		extra := map[string]any{"documentId": document.ID}
		if event.Type == "document.draft_published" {
			extra["draftId"] = event.AggregateID
		}
		if strings.HasPrefix(event.Type, "document.comment_") {
			// Comments follow the document's access: one read serves every viewer.
			comments, _, err := s.store.IssueContent(r.Context(), data.Workspace.URLKey, document.ID)
			if err == nil {
				if comments == nil {
					comments = []domain.Comment{}
				}
				extra["comments"] = comments
			}
		}
		document.Favorite = false
		return realtimeEntityPayload(event, document, extra)
	})
	return event, true
}

func (s *server) boundedLegacyDocumentPresenceAllowed(r *http.Request, documentID string) (bool, error) {
	data, _, err := s.pagedRealtimeMetadata(r)
	if err != nil {
		return false, boundedLegacyDocumentMetadataFailure(r.Context(), err)
	}
	read, found, err := s.store.BeginPresenceDocumentRead(r.Context(), workspaceKey(r), documentID)
	if err != nil || !found {
		return false, err
	}
	defer read.Close()
	return read.Found && s.requestDocumentRole(r.Context(), data, read.Document) != "none" && !apiKeyDocumentOutsideScope(r, data, read.Document), nil
}

func boundedLegacyDocumentMetadataFailure(ctx context.Context, err error) error {
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	if errors.Is(err, store.ErrMetadataWorkBudget) ||
		errors.Is(err, store.ErrBoundedMetadataCoverage) ||
		errors.Is(err, store.ErrMetadataPageBudget) ||
		errors.Is(err, store.ErrResourceAccessChanged) {
		return err
	}
	return nil
}

func (s *server) boundedPagedDocumentEvent(r *http.Request, data domain.Bootstrap, event domain.RealtimeEvent) (domain.RealtimeEvent, bool, error) {
	documentID := event.AggregateID
	if strings.HasPrefix(event.Type, "document.draft_") {
		author := s.authDisabled || event.ActorID != "" && event.ActorID == data.Viewer.ID
		if event.Type != "document.draft_published" {
			return event, author, nil
		}
		var input struct {
			DocumentID string `json:"documentId"`
		}
		_ = json.Unmarshal(event.Payload, &input)
		if input.DocumentID == "" {
			return event, author, nil
		}
		documentID = input.DocumentID
	}
	read, found, err := s.store.BeginPresenceDocumentRead(r.Context(), workspaceKey(r), documentID)
	if err != nil {
		return event, false, err
	}
	if !found {
		return anonymousRealtimeEvent(event), true, nil
	}
	defer read.Close()
	if !read.Found {
		return anonymousRealtimeEvent(event), true, nil
	}
	scopeChanged := s.realtime.scopeChanged(event)
	if s.requestDocumentRole(r.Context(), data, read.Document) == "none" || apiKeyDocumentOutsideScope(r, data, read.Document) {
		if scopeChanged {
			return anonymousRealtimeEvent(event), true, nil
		}
		return event, false, nil
	}
	redactedHeader, redacted := redactRealtimeDocument(r, data, read.Document)
	build := func() (json.RawMessage, error) {
		document, err := read.LoadDocument(r.Context())
		if err != nil {
			return nil, err
		}
		document, _ = redactRealtimeDocument(r, data, document)
		extra := map[string]any{"documentId": document.ID}
		if event.Type == "document.draft_published" {
			extra["draftId"] = event.AggregateID
		}
		if strings.HasPrefix(event.Type, "document.comment_") {
			comments, _, err := s.store.IssueContent(r.Context(), data.Workspace.URLKey, document.ID)
			if err == nil {
				if comments == nil {
					comments = []domain.Comment{}
				}
				extra["comments"] = comments
			}
		}
		document.Favorite = false
		return realtimeEntityPayload(event, document, extra), nil
	}
	cacheKey := event.ID + "|document"
	if redacted {
		cacheKey += "|" + strings.Join(redactedHeader.TeamIDs, ",") + "|" + redactedHeader.IssueID
	}
	var payload json.RawMessage
	if s.realtime == nil {
		payload, err = build()
	} else {
		payload, err = s.realtime.payloads.loadResult(cacheKey, build)
	}
	if err != nil {
		return event, false, err
	}
	event.Payload = payload
	return event, true, nil
}

// realtimePayloadCache shares a projected payload between the streams of
// viewers who get the same projection of one event: a document edit sent to
// every member builds and encodes the document once instead of once per
// stream. Every stream handles an event at about the same moment, so the
// first one builds and the others wait for its result instead of all building
// at once. It is small and bounded; an evicted entry is just built again.
type realtimePayloadCache struct {
	mu      sync.Mutex
	entries map[string]*realtimePayloadEntry
	order   []string
	bytes   int
}

type realtimePayloadEntry struct {
	ready   chan struct{}
	payload json.RawMessage
	err     error
}

const (
	realtimePayloadCacheEntries = 256
	// The remaining 8 MiB of presence and realtime's payload envelope holds event sources.
	realtimePayloadCacheBytes = 24 << 20
)

// cachedPayload is load on the hub's cache; a server without a hub (tests) builds every time.
func (h *realtimeHub) cachedPayload(key string, build func() json.RawMessage) json.RawMessage {
	if h == nil {
		return build()
	}
	return h.payloads.load(key, build)
}

func (c *realtimePayloadCache) load(key string, build func() json.RawMessage) json.RawMessage {
	payload, _ := c.loadResult(key, func() (json.RawMessage, error) { return build(), nil })
	return payload
}

func (c *realtimePayloadCache) loadResult(key string, build func() (json.RawMessage, error)) (json.RawMessage, error) {
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		c.mu.Unlock()
		<-entry.ready
		return entry.payload, entry.err
	}
	if c.entries == nil {
		c.entries = map[string]*realtimePayloadEntry{}
	}
	entry := &realtimePayloadEntry{ready: make(chan struct{})}
	c.entries[key] = entry
	c.order = append(c.order, key)
	c.mu.Unlock()
	var payload json.RawMessage
	var err error
	defer func() {
		// Also on a panic in build: the waiters get nil and build for themselves next time.
		c.mu.Lock()
		entry.payload = payload
		entry.err = err
		if c.entries[key] == entry {
			if payload == nil {
				delete(c.entries, key)
			}
			c.bytes += len(payload)
		}
		for len(c.order) > realtimePayloadCacheEntries || c.bytes > realtimePayloadCacheBytes {
			oldest := c.order[0]
			c.order = c.order[1:]
			if evicted, ok := c.entries[oldest]; ok {
				c.bytes -= len(evicted.payload)
				delete(c.entries, oldest)
			}
		}
		c.mu.Unlock()
		close(entry.ready)
	}()
	payload, err = build()
	return payload, err
}
