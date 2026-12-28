package main

import (
	"errors"
	"net/http"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func draftRecordWriteRequest(r *http.Request) bool {
	if r.Method == http.MethodPost {
		return r.URL.Path == "/api/drafts"
	}
	id, ok := strings.CutPrefix(r.URL.Path, "/api/drafts/")
	return r.Method == http.MethodPatch && ok && id != "" && !strings.Contains(id, "/")
}

func draftRecordReadRequest(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/api/drafts"
}

// listDrafts returns the caller's own drafts. Pages loaded from a sync
// surface carry no drafts, so the web app reads the sidebar's Drafts row here.
func (s *server) listDrafts(w http.ResponseWriter, r *http.Request) {
	if err := s.validateReadCredential(r); err != nil {
		writeSyncError(w, err)
		return
	}
	access, ok := s.syncAccess(w, r)
	if !ok {
		return
	}
	drafts, next, err := s.store.UserDraftPage(r.Context(), access, r.URL.Query().Get("cursor"))
	if deferAuthorizationRetry(r, err) || errors.Is(err, store.ErrAccessPolicyMoved) &&
		(!s.validateIssueRead(w, r, nil) || s.writePolicyMoved(w, r, &err)) {
		return
	}
	if err != nil {
		writeSyncError(w, err)
		return
	}
	if r.Context().Value(issueReadSnapshotKey{}) == nil && !s.validateResourceWindowAccess(w, r, access) {
		return
	}
	if !s.validateIssueRead(w, r, nil) {
		return
	}
	if next != "" {
		w.Header().Set("X-Next-Cursor", next)
		w.Header().Add("Access-Control-Expose-Headers", "X-Next-Cursor")
	}
	writeJSON(w, http.StatusOK, drafts)
}

func (s *server) draftRecordValidator(r *http.Request, repo *store.SQLiteStore) (func(*domain.Bootstrap, domain.Draft) error, error) {
	// Resource authorization checks membership. The full projection belongs
	// here, after decoding, so draft validation sees the current references.
	if !s.store.BoundedMetadataEnabled() && !acquireProjectionWaiting(r) {
		return nil, r.Context().Err()
	}
	metadata, query, err := s.issueRecordsQueryWithStore(r, repo)
	if err != nil {
		return nil, err
	}
	if !s.authDisabled {
		if !repo.BoundedMetadataEnabled() {
			if err := repo.RefreshColdMetadataRead(r.Context(), query.Workspace); err != nil {
				return nil, err
			}
		}
		metadata, err = repo.PagedWorkspaceMetadata(r.Context(), query.Workspace, authUser(r).ID)
		if err != nil {
			return nil, err
		}
		filterBootstrapForAPIKey(&metadata, r)
	}
	return func(_ *domain.Bootstrap, draft domain.Draft) error {
		var queryError error
		err := validateDraftResource(&metadata, draft, func(data *domain.Bootstrap, kind, id string) bool {
			if kind != "issue" {
				return resourceExists(data, kind, id)
			}
			q := query
			q.Filter, q.Archived, q.Limit = store.IssueFilter{Field: "id", Values: []string{id}}, "all", 1
			page, err := repo.QueryIssueRecords(r.Context(), q)
			queryError = err
			return err == nil && len(page.Items) == 1
		})
		if queryError != nil {
			return queryError
		}
		return err
	}, nil
}
