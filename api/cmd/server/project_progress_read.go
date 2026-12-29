package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

func projectProgressHistoryRead(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	id, found := strings.CutPrefix(r.URL.Path, "/api/projects/")
	id, suffix := strings.CutSuffix(id, "/progress-history")
	return found && suffix && id != "" && !strings.Contains(id, "/")
}

func (s *server) getProjectProgressHistory(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	window := store.ProjectProgressWindow{Limit: store.ProjectProgressMaxPage}
	for name, date := range map[string]*time.Time{"from": &window.From, "to": &window.To, "before": &window.Before} {
		if raw := query.Get(name); raw != "" {
			var err error
			*date, err = time.Parse(time.DateOnly, raw)
			if err != nil {
				writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, name+" must be a date (YYYY-MM-DD)")
				return
			}
		}
	}
	if raw := query.Get("limit"); raw != "" {
		window.Limit, _ = strconv.Atoi(raw)
	}
	if window.Limit < 1 || window.Limit > store.ProjectProgressMaxPage || !window.To.IsZero() && window.To.Before(window.From) {
		writeAPIError(w, http.StatusBadRequest, apiErrorInvalidInput, "Use a limit between 1 and 256 and an ordered date range")
		return
	}
	window.Limit = listPageSize(r, window.Limit)
	var principal string
	if !s.authDisabled {
		principal = authUser(r).ID
		if principal == "" || workspaceKey(r) == "" {
			writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
			return
		}
	}
	var key *domain.APIKey
	if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		key = &credential
	}
	read, err := s.store.BeginProjectProgressRead(r.Context(), workspaceKey(r), principal, key, r.PathValue("id"), window)
	if err != nil {
		if s.writePolicyMoved(w, r, &err) {
			return
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			writePublicRecordNotFound(w, "project")
		case errors.Is(err, store.ErrAuthForbidden):
			writeAPIError(w, http.StatusForbidden, apiErrorForbidden, "You don't have access to this workspace")
		default:
			issueRecordsError(w, err)
		}
		return
	}
	defer read.Close()
	if !s.validateIssueRead(w, r, read.Close) {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, read.History)
}

func writeProjectDetail(w http.ResponseWriter, project domain.Project) {
	store.OmitProjectProgress(&project)
	empty := []domain.ProjectProgressHistoryPoint{}
	writeJSON(w, http.StatusOK, publicapi.ProjectDetail{
		Project: project, IssueCountHistory: empty, ScopeHistory: empty,
		CompletedScopeHistory: empty, InProgressScopeHistory: empty, ProgressHistory: empty,
	})
}
