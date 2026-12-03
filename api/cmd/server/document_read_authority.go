package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// A document comment list, a document's history and the plain document list
// are authorized by a bounded read the authorization middleware opens.
// These routes hand that read to their handler within the request:
//
//   - comments and history authorize from the document's header (identity,
//     linkage and grants). The handler reads the requested comments or
//     versions and validates the authority before responding. If the
//     authority changed, the handler authorizes again.
//   - the plain list's authorization opens the directory read itself; the
//     handler encodes its items without a per-item check and validates once
//     before it publishes the spooled response.
//
// A handoff is keyed by workspace, viewer and route, is taken at most once,
// and its read closes with the request. A handler without one (development
// mode, a direct call) uses its own read as before.

// documentReadAuthorityOff turns the handoffs off, restoring the reads each
// route made before them. Tests compare the two paths.
var documentReadAuthorityOff atomic.Bool

// completeDocumentAuthorizationReads selects the previous authorization inputs in tests.
var completeDocumentAuthorizationReads atomic.Bool

// documentListEncodedHook, when set (tests only), runs after the bounded
// document list encodes an item.
var documentListEncodedHook func()

// documentReadPreparedHook, when set (tests only), runs once a comment list
// or a history page is read and before it is checked and answered.
var documentReadPreparedHook func()

type documentReadAuthorityKey struct{}

type documentReadAuthority struct {
	workspace, userID, route, ref string
	read                          *store.DocumentRead
	taken                         atomic.Bool
}

type documentDirectoryHandoffKey struct{}

type documentDirectoryHandoff struct {
	workspace, userID string
	read              *store.DocumentDirectoryRead
	taken             atomic.Bool
}

// documentReadAuthorityRoute names the document GET routes whose
// authorization read is handed to their handler: "comments" and "history".
func documentReadAuthorityRoute(r *http.Request) string {
	if documentReadAuthorityOff.Load() || r.Method != http.MethodGet && r.Method != http.MethodHead {
		return ""
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 4 || parts[0] != "api" || parts[1] != "documents" || parts[2] == "" {
		return ""
	}
	switch parts[3] {
	case "comments":
		return "comments"
	case "history":
		// The summary projection authorizes its own sync read.
		if r.URL.Query().Get("projection") != "summary" {
			return "history"
		}
	}
	return ""
}

func handOffDocumentReadAuthority(r *http.Request, workspace, userID, route string, read *store.DocumentRead) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	handoff := &documentReadAuthority{workspace: workspace, userID: userID, route: route, ref: parts[2], read: read}
	*r = *r.WithContext(context.WithValue(r.Context(), documentReadAuthorityKey{}, handoff))
}

// takeDocumentReadAuthority returns the read this request's authorization
// made for route, once, when it selected the document the handler names.
func takeDocumentReadAuthority(r *http.Request, route string) *store.DocumentRead {
	handoff, ok := r.Context().Value(documentReadAuthorityKey{}).(*documentReadAuthority)
	if !ok || handoff.route != route || handoff.workspace != workspaceKey(r) || handoff.userID != authUser(r).ID || handoff.ref != r.PathValue("id") {
		return nil
	}
	if !handoff.taken.CompareAndSwap(false, true) {
		return nil
	}
	return handoff.read
}

func (s *server) retryDocumentReadAuthorization(w http.ResponseWriter, r *http.Request, attempt int) bool {
	// A new request must authenticate the credential against the new epoch.
	if attempt > 0 || documentRecordCredential(r) != nil {
		writeProjectionBusy(w, busyDeadlineRetryAfter)
		return false
	}
	return s.authorizeResourceRequest(w, r, workspaceKey(r), authUser(r).ID)
}

// documentDirectoryAuthorization authorizes the plain bounded document list
// by opening the directory read its handler serves: one viewer projection
// for the request. Any failure returns false, and the policy read the
// authorization made before answers it as before.
func (s *server) documentDirectoryAuthorization(r *http.Request, workspace, userID string) (domain.Bootstrap, bool) {
	if documentReadAuthorityOff.Load() || s.authDisabled || userID == "" {
		return domain.Bootstrap{}, false
	}
	var read *store.DocumentDirectoryRead
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		read, err = s.store.BeginDocumentDirectoryRead(r.Context(), workspace, userID, documentRecordCredential(r))
		if !errors.Is(err, store.ErrResourceAccessChanged) || !errors.Is(err, store.ErrAuthForbidden) {
			break
		}
	}
	if err != nil {
		noteAuthorizationError(r, err)
		return domain.Bootstrap{}, false
	}
	if !registerRequestReadClose(r.Context(), read.Close) {
		read.Close()
		noteAuthorizationError(r, store.ErrMetadataRecordQuery)
		return domain.Bootstrap{}, false
	}
	handoff := &documentDirectoryHandoff{workspace: workspace, userID: userID, read: read}
	*r = *r.WithContext(context.WithValue(r.Context(), documentDirectoryHandoffKey{}, handoff))
	// The list's authorization reads policy only; its headers stay with
	// the directory read.
	data := read.Data
	data.Documents = nil
	return data, true
}

func takeDocumentDirectoryRead(r *http.Request, workspace, userID string) *store.DocumentDirectoryRead {
	handoff, ok := r.Context().Value(documentDirectoryHandoffKey{}).(*documentDirectoryHandoff)
	if !ok || handoff.workspace != workspace || handoff.userID != userID || !handoff.taken.CompareAndSwap(false, true) {
		return nil
	}
	return handoff.read
}

func (s *server) documentHistoryAuthorization(r *http.Request, workspace, userID string) (domain.Bootstrap, error, bool) {
	if !s.store.BoundedMetadataEnabled() || userID == "" || documentReadAuthorityRoute(r) != "history" {
		return domain.Bootstrap{}, nil, false
	}
	ref := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[2]
	key := documentRecordCredential(r)
	request := store.DocumentReadRequest{
		Ref: ref, ReadOnly: true, Trash: true, AuthorizationOnly: true,
		ProjectionFallback: true, SkipProjects: key == nil,
	}
	for attempt := range 3 {
		read, err := s.store.BeginDocumentRead(r.Context(), workspace, userID, key, request)
		if err == nil && read.Origin() == store.DocumentReadStaleInstalled {
			read.Close()
			err = store.ErrResourceAccessChanged
		}
		if errors.Is(err, store.ErrResourceAccessChanged) && attempt < 2 {
			continue
		}
		if err != nil {
			return domain.Bootstrap{}, err, true
		}
		if !registerRequestReadClose(r.Context(), read.Close) {
			read.Close()
			return domain.Bootstrap{}, store.ErrMetadataRecordQuery, true
		}
		handOffDocumentReadAuthority(r, workspace, userID, "history", read)
		return read.Data, nil, true
	}
	return domain.Bootstrap{}, store.ErrResourceAccessChanged, true
}

func writeDocumentHistoryFailure(w http.ResponseWriter, r *http.Request, phase string, err error) {
	logResourceReadFailure(r, phase, authorizationErrorCode(err))
	if writeRequestCanceled(w, err) {
		return
	}
	setRetryAfter(w, authorizationRetryAfter(err))
	writeError(w, http.StatusServiceUnavailable, "document history is temporarily unavailable")
}

// serveAuthorizedDocumentHistory answers GET /api/documents/{id}/history from
// the document header its authorization read, loading only the selected
// page's version bodies. When the authority it began with moved while the
// page was prepared, it authorizes again as the middleware did and answers
// from that authorization. It returns false, having written nothing, when
// the auxiliary history read must answer instead: no handoff, a header read
// from canonical rows, or a deleted or missing document (the auxiliary read
// resolves the trash).
func (s *server) serveAuthorizedDocumentHistory(w http.ResponseWriter, r *http.Request) bool {
	if !s.store.BoundedMetadataEnabled() || s.authDisabled {
		return false
	}
	for attempt := 0; ; attempt++ {
		authority := takeDocumentReadAuthority(r, "history")
		// A header read from canonical rows (a source catching up with the
		// latest write) can carry version bodies the installed source holds
		// inline as offloaded references: the auxiliary read answers it.
		if authority == nil || !authority.InstalledSource() {
			return false
		}
		data, ok := takePagedMetadata(r, workspaceKey(r), authUser(r).ID)
		if !ok {
			return false
		}
		filterBootstrapForAPIKey(&data, r)
		document, err := documentByID(&data, r.PathValue("id"))
		if err != nil {
			return false
		}
		if documentRole(s, data, *document) == "none" {
			writeError(w, http.StatusNotFound, "document not found")
			return true
		}
		start, limit := pageRequest(r)
		revisions, total, err := authority.LoadRevisionPage(r.Context(), r.PathValue("id"), start, limit)
		if err != nil {
			writeDocumentHistoryFailure(w, r, "history_page", err)
			return true
		}
		if documentReadPreparedHook != nil {
			documentReadPreparedHook()
		}
		if err := authority.ValidateAuthority(r.Context()); err != nil {
			if errors.Is(err, store.ErrResourceAccessChanged) {
				authority.Close()
				if !s.retryDocumentReadAuthorization(w, r, attempt) {
					return true
				}
				continue
			}
			writeDocumentHistoryFailure(w, r, "history_validation", err)
			return true
		}
		writeSelectedPage(w, revisions, min(start, total)+len(revisions), total)
		return true
	}
}
