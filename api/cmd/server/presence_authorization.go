package main

import (
	"errors"
	"net/http"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

var (
	errPresenceIssue    = errors.New("Issue is outside your teams")
	errPresenceDocument = errors.New("Document is outside your permissions")
)

func presencePointRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/api/realtime/presence" && pointWorkspaceQuery(r)
}

func (s *server) presencePointAuthority(r *http.Request, issueID, documentID string) (*store.PointAuthorization, error) {
	defer telemetry.Begin(r.Context(), telemetry.Authorization).End()
	for attempt := 0; ; attempt++ {
		point, err := s.beginPointAuthorization(r, "documents")
		if err == nil {
			err = s.authorizePresenceTargets(r, point, issueID, documentID)
			if err == nil {
				return point, nil
			}
			point.Close()
		}
		if !errors.Is(err, store.ErrResourceAccessChanged) || attempt == 5 || writeAdmissionFrom(r.Context()) != nil {
			return nil, err
		}
		// Discard the old decision before trying again under live policy.
		wait := time.NewTimer(5 * time.Millisecond << attempt)
		select {
		case <-r.Context().Done():
			wait.Stop()
			return nil, r.Context().Err()
		case <-wait.C:
		}
		if err := s.validateReadCredential(r); err != nil {
			return nil, err
		}
		if err := s.ensureCurrentWorkspace(r.Context(), workspaceKey(r)); err != nil {
			return nil, err
		}
	}
}

func (s *server) authorizePresenceTargets(r *http.Request, point *store.PointAuthorization, issueID, documentID string) error {
	if a := writeAdmissionFrom(r.Context()); a != nil && (a.workspaceID != point.Workspace.ID || a.epoch != point.AccessEpoch()) {
		return store.ErrResourceAccessChanged
	}
	if issueID != "" {
		visible, err := point.VisibleIssues(r.Context(), store.IssueRecordQuery{}, []string{issueID})
		if err != nil {
			return err
		}
		if !visible[issueID] {
			return errPresenceIssue
		}
	}
	if documentID != "" {
		document, found, err := point.PresenceDocument(r.Context(), documentID)
		if err != nil {
			return err
		}
		data := point.DocumentPolicy(document)
		if !found || s.requestDocumentRole(r.Context(), data, document) == "none" || apiKeyDocumentOutsideScope(r, data, document) {
			return errPresenceDocument
		}
	}
	return s.validatePointAuthorization(r, point)
}

func writePresenceAuthorizationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errPresenceIssue), errors.Is(err, errPresenceDocument):
		writeError(w, http.StatusForbidden, err.Error())
	case authorizationDenied(err):
		writeError(w, http.StatusForbidden, "You don't have access to this workspace")
	default:
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "Presence is temporarily unavailable")
	}
}

func (s *server) pointPresenceRoster(r *http.Request, point *store.PointAuthorization, presence []domain.Presence) ([]domain.Presence, error) {
	defer telemetry.Begin(r.Context(), telemetry.Authorization).End()
	issues := make(map[string]bool)
	documents := make(map[string]bool)
	var ids []string
	for _, item := range presence {
		if item.IssueID != "" && !issues[item.IssueID] {
			issues[item.IssueID] = true
			ids = append(ids, item.IssueID)
		}
		if item.DocumentID == "" {
			continue
		}
		if _, checked := documents[item.DocumentID]; checked {
			continue
		}
		document, found, err := point.PresenceDocument(r.Context(), item.DocumentID)
		if err != nil {
			return nil, err
		}
		data := point.DocumentPolicy(document)
		documents[item.DocumentID] = found && s.rosterDocumentVisible(r, data, document)
	}
	visible, err := point.VisibleIssues(r.Context(), store.IssueRecordQuery{}, ids)
	if err != nil {
		return nil, err
	}
	if err := s.validatePointAuthorization(r, point); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(presence, func(item domain.Presence) bool {
		return item.IssueID != "" && !visible[item.IssueID] || item.DocumentID != "" && !documents[item.DocumentID]
	}), nil
}
