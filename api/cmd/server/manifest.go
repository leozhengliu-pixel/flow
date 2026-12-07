package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const projectsManifestTimeout = 2 * time.Second

func (s *server) queryWindowUnavailable() string {
	if _, ready := s.syncV2Journal(); !ready {
		return "journal_unavailable"
	}
	if !store.RecordCursorReady() {
		return "cursor_key_unavailable"
	}
	return ""
}

func (s *server) manifestScaleManifest(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Query().Get("surface") {
	case "projects-page":
		// A stale installed generation can require SQL recovery. Bound that
		// work and leave startup to the compatibility reads if it runs long.
		ctx, cancel := context.WithTimeout(r.Context(), projectsManifestTimeout)
		defer cancel()
		r = r.WithContext(ctx)
	case "initiatives-page":
	default:
		writeSyncError(w, store.ErrMetadataRecordQuery)
		return
	}
	if cause := s.queryWindowUnavailable(); cause != "" {
		s.writeSyncFallbackManifest(w, r, cause)
		return
	}
	head, err := s.store.WorkspaceChangeHead(r.Context(), workspaceKey(r))
	if err != nil {
		writeSyncError(w, err)
		return
	}
	access, ok := s.syncAccess(w, r)
	if !ok {
		return
	}
	journalHead, err := s.store.RecordJournalHead(r.Context(), access.WorkspaceID)
	if err != nil {
		writeSyncError(w, err)
		return
	}
	snapshot, ok := s.queryWindowMetadataScaleMetadata(w, r, true)
	if !ok {
		return
	}
	data := snapshot.Data
	if s.authDisabled {
		data.TeamMembers, err = s.store.ListTeamMembers(r.Context(), data.Workspace.ID)
		if err != nil {
			writeSyncError(w, err)
			return
		}
	}
	// Keep navigation and chooser summaries in core, with explicit incomplete
	// collection markers. Project memberships and initiative aggregates stay on
	// the query endpoint, never in the manifest.
	initiatives := make([]map[string]any, 0, len(data.Initiatives))
	for _, item := range data.Initiatives {
		initiatives = append(initiatives, map[string]any{"id": item.ID, "slugId": item.SlugID, "name": item.Name, "icon": item.Icon, "color": item.Color, "status": item.Status, "parentInitiativeIds": item.ParentInitiativeIDs})
	}
	labels, groups, templates, customers, statuses, tiers := data.Labels, data.LabelGroups, data.ProjectTemplates, data.Customers, data.CustomerStatuses, data.CustomerTiers
	teamSettings, savedViews := data.TeamSettings, data.SavedViews
	store.ProjectListBootstrapProjection(&data)
	data.Labels, data.LabelGroups, data.ProjectTemplates = labels, groups, templates
	data.Customers, data.CustomerStatuses, data.CustomerTiers = customers, statuses, tiers
	data.TeamSettings, data.SavedViews = teamSettings, savedViews
	data.Initiatives = []domain.Initiative{}
	core := map[string]any{}
	// Reuse the bootstrap's exact JSON field names, including nil versus empty.
	raw, err := json.Marshal(data)
	if err != nil {
		writeSyncError(w, err)
		return
	}
	if err = json.Unmarshal(raw, &core); err != nil {
		writeSyncError(w, err)
		return
	}
	core["initiatives"] = initiatives
	for _, field := range []string{"users", "teams", "labels", "labelGroups", "projectStatuses", "projectTemplates", "projectRelations", "savedViews", "favorites", "favoriteFolders", "subscriptions", "agentSkills", "invitations", "customers", "customerStatuses", "customerTiers", "customerRequests"} {
		if core[field] == nil {
			core[field] = []any{}
		}
	}
	core["resourceDetailsOmitted"] = true
	collections := map[string]map[string]any{}
	for _, kind := range []string{"users", "teams", "labels", "savedViews", "favorites"} {
		collections[kind] = map[string]any{"revision": strconv.FormatInt(head, 10), "complete": true}
	}
	for _, kind := range []string{"projects", "initiatives"} {
		collections[kind] = map[string]any{"revision": strconv.FormatInt(head, 10), "complete": false}
	}
	if err := s.store.ValidateAccess(r.Context(), access); err != nil {
		writeSyncError(w, err)
		return
	}
	result := map[string]any{"schema": 2, "workspaceId": access.WorkspaceID, "viewerId": access.PrincipalID, "authzEpoch": access.AuthzEpoch, "head": journalHead, "capabilities": []string{"sync-v2", scaleCapability}, "core": core, "collections": collections}
	encoded, _ := json.Marshal(result)
	if len(encoded)+1 > store.MetadataRecordPageMaxBytes {
		s.writeSyncFallbackManifest(w, r, "manifest_budget")
		return
	}
	s.writeSyncJSON(w, r, result, store.MetadataRecordPageMaxBytes)
}
