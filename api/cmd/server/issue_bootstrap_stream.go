package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

// issueBootstrapAttempts bounds the reads of one request when workspace
// authorization keeps changing under them (store.ErrAccessChanged).
const issueBootstrapAttempts = 3

// errIssueBootstrapWorkspaceNotFound is a development read of a missing
// workspace (answered 404 "workspace not found").
var errIssueBootstrapWorkspaceNotFound = errors.New("workspace not found")

func (s *server) ownedIssueBootstrap(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == "/api/issue-records/bootstrap" && s.store.BoundedMetadataEnabled()
}

// The HTTP stream owns opaque body references. In-process bootstrap consumers
// continue to use their independent typed input contract.
func (s *server) issueRecordsBootstrapBounded(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	// The read may come from the workspace's resident decoded image; this
	// handler then encodes Data itself, exactly as flag-off does.
	ctx := store.WithResidentBootstrap(r.Context())
	shadow := s.bootstrapWantsJournalHead(r)
	floor := requestedBootstrapBarrier(r)
	if shadow || floor > 0 {
		ctx = store.WithBootstrapJournalHead(ctx)
	}
	if pagedIssueBootstrapOmitsBodies(r) {
		ctx = store.WithPagedBootstrapBodiesOmitted(ctx)
	}
	resident := r.WithContext(ctx)
	var read *store.IssueBootstrapRead
	for attempt := 1; ; attempt++ {
		var err error
		enterIssueBootstrapStage(r.Context(), telemetry.BootstrapRead)
		read, err = s.openIssueRecordsBootstrapRead(w, resident)
		if err == nil && sessionBootstrapFor(r) == nil {
			err = s.validateReadCredential(r)
			if err != nil {
				read.Close()
			}
		}
		if err == nil {
			// Bodies are left out before Prepare binds Data to the output.
			if err = omitPagedIssueBootstrapBodies(r, &read.Data, read.StreamString); err != nil {
				read.Close()
			}
		}
		if err == nil {
			// Authority and the output's admission are settled before the
			// status is written: a refusal is still a response.
			enterIssueBootstrapStage(r.Context(), telemetry.BootstrapPrepare)
			if err = read.Prepare(r.Context()); err != nil {
				read.Close()
			}
		}
		if err == nil {
			break
		}
		if deferAuthorizationRetry(r, err) {
			return
		}
		// The flag-off bootstrap reads one consistent workspace; a bounded
		// read whose authorization moved under it is read again.
		if sessionBootstrapFor(r) == nil && errors.Is(err, store.ErrAccessChanged) && attempt < issueBootstrapAttempts && r.Context().Err() == nil {
			enterIssueBootstrapStage(r.Context(), telemetry.BootstrapRefresh)
			if err := s.ensureCurrentWorkspace(r.Context(), workspaceKey(r)); err != nil {
				writeIssueBootstrapReadError(w, err)
				return
			}
			continue
		}
		writeIssueBootstrapReadError(w, err)
		return
	}
	defer read.Close()
	if sessionBootstrapFor(r) != nil {
		workspaceID, epoch := read.DeliveryAuthority()
		if !s.allowSessionBootstrapDelivery(w, r, workspaceID, epoch) {
			return
		}
		w.Header().Set(changeCursorHeader, strconv.FormatInt(read.EventHead(), 10))
	}
	if floor > 0 {
		confirmBootstrapBarrier(w, r, read, floor)
	}
	if epoch, head := read.JournalSnapshot(); shadow && head != "" {
		writeLocalStoreStamp(w, localStoreStamp{ViewerID: read.Data.Viewer.ID, WorkspaceID: read.Data.Workspace.ID, AuthzEpoch: epoch, Head: head})
	}
	w.Header().Add("Server-Timing", fmt.Sprintf("bootstrap;dur=%.2f", float64(time.Since(started).Microseconds())/1000))
	if batch, _ := r.Context().Value(issueBootstrapBatchKey{}).(*issueBootstrapBatch); batch != nil && batch.share &&
		batch.encode(r.Context(), read, w.Header(), acceptsGzip(r.Header.Get("Accept-Encoding"))) {
		return
	}
	streamIssueBootstrapFirstPage(w)
	if read.Resident() {
		s.bootstrapEncodings.write(w, r, read)
		return
	}
	ctx = hydratedSigningContext(r.Context(), w)
	signing, _ := ctx.Value(hydratedURLSigningKey{}).(*hydratedURLSigning)
	var rewrite store.MetadataJSONRewriter
	if signing != nil && signing.key != nil {
		rewrite = func(ctx context.Context, source store.MetadataJSONSource, dst io.Writer) error {
			return rewriteHydratedURLSource(ctx, source, source.Size(), dst, signing)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if err := read.WriteJSON(ctx, w, rewrite); err != nil {
		log.Printf("encode bounded bootstrap: %v", err)
		panic(http.ErrAbortHandler)
	}
}

// The caller owns the read through streaming or through its declared typed
// projection. All route filters and decoration errors share this boundary.
func (s *server) beginIssueRecordsBootstrapRead(w http.ResponseWriter, r *http.Request) (*store.IssueBootstrapRead, bool) {
	read, err := s.openIssueRecordsBootstrapRead(w, r)
	if err != nil {
		writeIssueBootstrapReadError(w, err)
		return nil, false
	}
	return read, true
}

func writeIssueBootstrapReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, errIssueBootstrapWorkspaceNotFound) {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	issueBootstrapError(w, err)
}

// openIssueRecordsBootstrapRead is beginIssueRecordsBootstrapRead without
// answering its failure.
func (s *server) openIssueRecordsBootstrapRead(w http.ResponseWriter, r *http.Request) (_ *store.IssueBootstrapRead, err error) {
	workspace := workspaceKey(r)
	session := sessionBootstrapFor(r)
	if session == nil {
		s.setChangeCursor(w, r, workspace)
	}
	principal := ""
	if !s.authDisabled {
		principal = authUser(r).ID
		if principal == "" {
			return nil, store.ErrAuthForbidden
		}
	}
	var credential *domain.APIKey
	if key, found := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); found {
		credential = &key
	}
	var project []func(context.Context, *store.IssueBootstrapRead) error
	if session != nil {
		project = append(project, func(ctx context.Context, read *store.IssueBootstrapRead) error {
			workspaceID, epoch := read.DeliveryAuthority()
			if session.workspaceID != workspaceID || session.epoch != epoch || session.role != read.Data.ViewerRole {
				return store.ErrAccessChanged
			}
			if session.workspace != read.Data.Workspace.URLKey || session.principal != read.Data.Viewer.ID {
				return store.ErrAuthForbidden
			}
			req := r.WithContext(ctx)
			if err := s.validateReadCredential(req); err != nil {
				return err
			}
			if failure := s.workspaceAuthenticationFailure(ctx, workspace, read.Data, session.role, s.policyPrincipalFor(ctx, req), false); failure != nil {
				if failure.cause != nil {
					return failure.cause
				}
				// Re-enter normal authorization to report a changed factor.
				return store.ErrAccessChanged
			}
			return s.decorateIssueBootstrapRead(req, read)
		})
	}
	read, err := s.store.BeginIssueBootstrapRead(r.Context(), workspace, principal, credential, project...)
	if err != nil {
		if principal == "" && errors.Is(err, sql.ErrNoRows) {
			return nil, errIssueBootstrapWorkspaceNotFound
		}
		return nil, err
	}
	if session == nil {
		if err := s.decorateIssueBootstrapRead(r, read); err != nil {
			read.Close()
			return nil, err
		}
	}
	return read, nil
}

func (s *server) decorateIssueBootstrapRead(r *http.Request, read *store.IssueBootstrapRead) error {
	enterIssueBootstrapStage(r.Context(), telemetry.BootstrapDecorate)
	data := read.Data
	if !s.authDisabled {
		store.OmitAdminPrivateTeamsFromDirectory(&data)
		filterBootstrapForAPIKey(&data, r)
	}
	data.IssueCollectionPaged = true
	data.CommentActions = nil
	s.filterCycleResources(r, &data)
	if err := s.filterPreferenceIssueTeams(r, &data); err != nil {
		return err
	}
	if projectListBootstrapRequested(r) {
		if err := s.projectListIssueBootstrap(r.Context(), &data); err != nil {
			return err
		}
	} else if r.Header.Get("X-Flow-Projection") == "issue-detail" {
		store.IssueDetailBootstrapProjection(&data)
	} else if err := s.store.PopulateReleaseProgress(r.Context(), &data); err != nil {
		return err
	}
	if err := s.decorateCycleCapacity(r.Context(), &data); err != nil {
		return err
	}
	if s.authDisabled && r.Header.Get(localStoreHeader) == localStoreShadowCapability {
		materializeDevelopmentMembers(&data)
	}
	if err := scaleSanitizeBootstrap(r.Context(), &data, read.StreamString); err != nil {
		return err
	}
	s.applyCalendarAway(r.Context(), &data)
	s.hideUnreadableLoops(r, &data)
	s.applyLoopRunCounts(r.Context(), data.Workspace.URLKey, data.Loops)
	data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
	data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
	read.Data = data
	return nil
}

// issueBootstrapError answers a bounded work refusal like the other bounded
// reads (503 with Retry-After); the original accessors had no budget. Every
// other failure keeps the original response.
func issueBootstrapError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrAccessChanged) {
		// Authorization kept changing under every read: a later read finds
		// it settled (a principal who lost access is refused by that read).
		logReadRefusal(w, err, busyDeadlineRetryAfter)
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusServiceUnavailable, "The workspace is busy loading for other people; retry in a moment")
		return
	}
	if !readLeafBusy(w, err) {
		issueRecordsError(w, err)
	}
}
