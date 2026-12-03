package main

import (
	"net/http"
	"strings"

	"flow/api/internal/publicapi"
)

func (s *server) listDocumentTemplateOptions(w http.ResponseWriter, r *http.Request) {
	viewer, err := s.requestTemplateAccess(r)
	if err != nil {
		issueRequestAccessError(w, r, err)
		return
	}
	teamID := strings.TrimSpace(r.URL.Query().Get("teamId"))
	if teamID != "" && !viewer.teamContent(teamID) {
		writeError(w, http.StatusForbidden, "This resource is outside your teams")
		return
	}
	items, release, err := s.store.DocumentTemplateHeaders(r.Context(), workspaceKey(r), teamID)
	if err != nil {
		issueRequestAccessError(w, r, err)
		return
	}
	defer release()
	options := make([]publicapi.DocumentTemplateOption, 0, len(items))
	for _, item := range items {
		options = append(options, publicapi.DocumentTemplateOption{ID: item.ID, TeamID: item.TeamID, Name: item.Name, Description: item.Description, Title: item.Title, Icon: item.Icon, Color: item.Color})
	}
	writeJSON(w, http.StatusOK, options)
}
