package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type syncManifestCollection struct {
	Ready    bool   `json:"ready"`
	Revision string `json:"revision"`
}

type syncManifestResponse struct {
	Schema       int                               `json:"schema"`
	WorkspaceID  string                            `json:"workspaceId"`
	ViewerID     string                            `json:"viewerId"`
	AuthzEpoch   string                            `json:"authzEpoch"`
	Head         string                            `json:"head"`
	Capabilities []string                          `json:"capabilities"`
	Core         store.RecordReadCore              `json:"core"`
	Collections  map[string]syncManifestCollection `json:"collections"`
}

type syncManifestJournalHeadReader interface {
	RecordJournalHead(context.Context, string) (string, error)
}

func syncReadRequest(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && (r.URL.Path == "/api/sync/manifest" || r.URL.Path == "/api/sync/records" || r.URL.Path == "/api/sync/changes") ||
		r.Method == http.MethodPost && r.URL.Path == "/api/sync/batch"
}

type notificationStateReader interface {
	notificationState(http.ResponseWriter, *http.Request)
}

func (s *server) notificationStateReadRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead || r.URL.Path != "/api/notifications/state" {
		return false
	}
	_, ok := any(s).(notificationStateReader)
	return ok
}

func (s *server) registerSyncRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/sync/manifest", s.syncManifest)
	mux.HandleFunc("GET /api/sync/records", s.syncRecords)
	mux.HandleFunc("POST /api/sync/batch", s.syncBatch)
	// inbox recipients supplies recipient state when its independently reviewed package lands.
	if handler, ok := any(s).(notificationStateReader); ok {
		mux.HandleFunc("GET /api/notifications/state", handler.notificationState)
	}
}

func (s *server) syncAccess(w http.ResponseWriter, r *http.Request) (store.AccessContext, bool) {
	var key *domain.APIKey
	if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		key = &credential
	}
	access, err := s.store.ResolveAccess(r.Context(), workspaceKey(r), authUser(r).ID, key)
	if err != nil {
		if !deferAuthorizationRetry(r, err) {
			writeSyncError(w, err)
		}
		return store.AccessContext{}, false
	}
	if installed, _ := r.Context().Value(installedReadKey{}).(*issueReadRetry); installed != nil && installed.workspaceID != "" && installed.workspaceID != access.WorkspaceID {
		writeSyncError(w, store.ErrAuthForbidden)
		return store.AccessContext{}, false
	}
	return access, true
}

func (s *server) syncManifest(w http.ResponseWriter, r *http.Request) {
	if s.resourceReadsScaleManifest(w, r) {
		return
	}
	if r.URL.Query().Get("surface") == "local-store" {
		s.localStoreManifest(w, r)
		return
	}
	if r.URL.Query().Has("surface") {
		s.manifestScaleManifest(w, r)
		return
	}
	// H0 must precede every snapshot/page read. Never replace it with a later
	// head: callers must replay all changes committed while initialization ran.
	head, err := s.store.WorkspaceChangeHead(r.Context(), workspaceKey(r))
	if err != nil {
		writeSyncError(w, err)
		return
	}
	_, journalReady := s.syncV2Journal()
	journalHead := ""
	if reader, ok := any(s.store).(syncManifestJournalHeadReader); ok && journalReady {
		workspaceID, err := s.store.WorkspaceIDForKey(r.Context(), workspaceKey(r))
		if err != nil {
			writeSyncError(w, err)
			return
		}
		journalHead, err = reader.RecordJournalHead(r.Context(), workspaceID)
		if err != nil {
			writeSyncError(w, err)
			return
		}
	}
	access, ok := s.syncAccess(w, r)
	if !ok {
		return
	}
	core, err := s.store.ReadRecordCore(r.Context(), access)
	if err != nil {
		writeSyncError(w, err)
		return
	}
	result := syncManifestResponse{
		Schema: 2, WorkspaceID: access.WorkspaceID, ViewerID: access.PrincipalID,
		AuthzEpoch: access.AuthzEpoch, Head: strconv.FormatInt(head, 10),
		Capabilities: []string{}, Core: core, Collections: map[string]syncManifestCollection{},
	}
	projects, initiatives, err := s.store.ReadManifestStatuses(r.Context(), access)
	if err != nil {
		writeSyncError(w, err)
		return
	}
	result.Collections["projects"] = syncManifestCollection{Ready: projects.Ready, Revision: projects.Revision}
	result.Collections["initiatives"] = syncManifestCollection{Ready: initiatives.Ready, Revision: initiatives.Revision}
	if projects.Ready && initiatives.Ready && journalReady && journalHead != "" && len(core.Omitted) == 0 {
		result.Head = journalHead
		result.Capabilities = []string{"sync-v2"}
	}
	// Incomplete core collections or an uncovered journal keep clients on the
	// compatibility bootstrap, including during rolling upgrades.
	if err := s.store.ValidateAccess(r.Context(), access); err != nil {
		writeSyncError(w, err)
		return
	}
	s.writeSyncJSON(w, r, result, store.MetadataRecordPageMaxBytes)
}

func (s *server) writeSyncFallbackManifest(w http.ResponseWriter, r *http.Request, cause string) {
	head, err := s.store.WorkspaceChangeHead(r.Context(), workspaceKey(r))
	if err != nil {
		writeSyncError(w, err)
		return
	}
	access, ok := s.syncAccess(w, r)
	if !ok {
		return
	}
	core, err := s.store.ReadRecordCore(r.Context(), access)
	if err != nil {
		if !errors.Is(err, store.ErrAuthForbidden) || !deferAuthorizationRetry(r, store.ErrResourceAccessChanged) {
			writeSyncError(w, err)
		}
		return
	}
	if !s.validateResourceWindowAccess(w, r, access) {
		return
	}
	requestLoggerFrom(r.Context()).InfoContext(r.Context(), "sync manifest using compatibility reads", "surface", r.URL.Query().Get("surface"), "cause", cause)
	s.writeSyncJSON(w, r, syncManifestResponse{
		Schema: 2, WorkspaceID: access.WorkspaceID, ViewerID: access.PrincipalID,
		AuthzEpoch: access.AuthzEpoch, Head: strconv.FormatInt(head, 10),
		Capabilities: []string{}, Core: core, Collections: map[string]syncManifestCollection{},
	}, store.MetadataRecordPageMaxBytes)
}

func (s *server) marshalSyncJSON(ctx context.Context, value any) ([]byte, func(), error) {
	if s.store == nil || !s.store.BoundedMetadataEnabled() {
		raw, err := json.Marshal(value)
		return raw, func() {}, err
	}
	read, err := s.store.BeginMetadataJSONRead(ctx)
	if err != nil {
		return nil, nil, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			read.Close()
		}
	}()
	if err := read.ReserveEncoding(ctx, value); err != nil {
		return nil, nil, err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, nil, err
	}
	handedOff = true
	return raw, read.Close, nil
}

func (s *server) writeSyncJSON(w http.ResponseWriter, r *http.Request, value any, budget int) {
	raw, release, err := s.marshalSyncJSON(r.Context(), value)
	if release != nil {
		defer release()
	}
	if isRetryableBusy(err) {
		writeSyncError(w, err)
		return
	}
	if err != nil || len(raw)+1 > budget {
		writeError(w, http.StatusServiceUnavailable, "Sync response exceeds the page budget")
		return
	}
	if (r.URL.Path == "/api/sync/manifest" || r.URL.Path == "/api/sync/records" ||
		r.URL.Path == "/api/sync/changes" || r.URL.Path == "/api/resource-windows/members") && !s.validateIssueRead(w, r, release) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(raw); err == nil {
		_, _ = io.WriteString(w, "\n")
	}
}

func syncReadLogger(w http.ResponseWriter) *slog.Logger {
	if r := apiErrorRequest(w); r != nil {
		logger := requestLoggerFrom(r.Context()).With("route", r.URL.Path)
		switch r.URL.Query().Get("surface") {
		case "projects-page", "initiatives-page", "resource-window", "local-store":
			logger = logger.With("surface", r.URL.Query().Get("surface"))
		}
		return logger
	}
	return slog.Default()
}

func writeSyncWindowUnavailable(w http.ResponseWriter, cause string) {
	syncReadLogger(w).Info("sync window unavailable", "cause", cause)
	writeError(w, http.StatusNotFound, "Sync window unavailable; use the legacy read endpoint")
}

func writeSyncError(w http.ResponseWriter, err error) {
	switch {
	case store.MayHaveCommitted(err):
		writeUnconfirmed(w, err)
	case errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrEventAccessStale):
		cause := "access_forbidden"
		if errors.Is(err, store.ErrResourceAccessChanged) {
			cause = "resource_access_changed"
		}
		syncReadLogger(w).Info("sync read refused", "cause", cause)
		writeError(w, http.StatusForbidden, "Sync access changed; reload the manifest")
	case errors.Is(err, store.ErrMetadataRecordQuery), errors.Is(err, store.ErrMetadataPageBudget):
		writeError(w, http.StatusBadRequest, "invalid sync query")
	case errors.Is(err, store.ErrMetadataCursor):
		syncReadLogger(w).Info("sync read refused", "cause", "cursor_changed")
		writeError(w, http.StatusConflict, "Sync cursor changed; reload the manifest")
	case isRetryableBusy(err):
		retryAfter, _ := retryableBusy(err)
		logger := syncReadLogger(w).With(append([]any{"phase", "handler"}, workBudgetLogAttrs(err)...)...)
		logger.Warn("sync records busy", "cause", requestErrorCode(err))
		(&metadataReadGate{}).busy(w, retryAfter)
	default:
		syncReadLogger(w).Warn("sync records unavailable", "cause", requestErrorCode(err))
		writeError(w, http.StatusServiceUnavailable, "Sync records are not ready; use the legacy read endpoint")
	}
}
