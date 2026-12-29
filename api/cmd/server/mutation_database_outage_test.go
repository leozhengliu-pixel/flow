package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestDatabaseOutageMutationRoutes(t *testing.T) {
	repo := openOutageStore(t, store.DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "mutations.db")}, true)
	s := &server{store: repo, coordinationContext: t.Context()}
	handler := newHandler(s)
	metadata, _ := repo.WorkspaceSettingsMetadata("")
	workspace := metadata.Workspace.URLKey
	user, token := outageSession(t, repo)
	cookie := outageCookie(workspace, token)
	teams := outageResponse[connection[domain.Team]](t, handler, outageRequest{"GET", "/api/teams", "", cookie}, http.StatusOK).Nodes
	if len(teams) == 0 {
		t.Fatal("fixture has no teams")
	}
	team := teams[0].ID
	issue := outageResponse[domain.Issue](t, handler, outageRequest{"POST", "/api/issue-records",
		fmt.Sprintf(`{"title":"Outage issue","teamId":%q}`, team), cookie}, http.StatusCreated)
	project := outageResponse[domain.Project](t, handler, outageRequest{"POST", "/api/projects",
		fmt.Sprintf(`{"name":"Outage project","teamIds":[%q]}`, team), cookie}, http.StatusCreated)
	initiative := outageResponse[domain.Initiative](t, handler, outageRequest{"POST", "/api/initiatives",
		fmt.Sprintf(`{"name":"Outage initiative","projectIds":[%q]}`, project.ID), cookie}, http.StatusCreated)
	view := outageResponse[domain.SavedView](t, handler, outageRequest{"POST", "/api/views",
		`{"name":"Outage view","resource":"issues","scope":"workspace"}`, cookie}, http.StatusCreated)
	document := outageResponse[domain.Document](t, handler, outageRequest{"POST", "/api/documents",
		`{"title":"Outage document"}`, cookie}, http.StatusCreated)
	keyID, _ := createOutageAPIKey(t, handler, cookie, "Outage revoke key")
	if _, err := repo.AuthenticateSession(t.Context(), token); err != nil {
		t.Fatal("fixture did not authenticate before outage")
	}
	if err := repo.CloseDatabasePoolForTesting(); err != nil {
		t.Fatal("could not close test database")
	}
	for _, tc := range []struct {
		method, pattern, path, body string
		mutation                    http.HandlerFunc
	}{
		{"POST", "/api/issue-records/{id}/comments", "/api/issue-records/" + issue.ID + "/comments", `{"body":"Outage comment"}`, func(w http.ResponseWriter, r *http.Request) {
			// The route alias binds the issue discussion before calling the
			// writer. A failed authorization read would hide the write error.
			ctx := store.WithIssueDiscussionMutation(r.Context(), r.PathValue("id"), "")
			s.createComment(w, r.WithContext(ctx))
		}},
		{"POST", "/api/documents", "/api/documents", `{"title":"New document"}`, s.createPortfolioDocument},
		{"PATCH", "/api/projects/{id}", "/api/projects/" + project.ID, `{"summary":"Updated project"}`, s.updatePortfolioProject},
		{"PATCH", "/api/projects/{id}", "/api/projects/" + project.ID, fmt.Sprintf(`{"teamIds":[%q]}`, team), s.updatePortfolioProject},
		{"PATCH", "/api/projects/{id}", "/api/projects/" + project.ID, `{"initiatives":[]}`, s.updateProject},
		{"POST", "/api/projects", "/api/projects", fmt.Sprintf(`{"name":"Linked project","teamIds":[%q],"initiatives":[%q]}`, team, initiative.ID), s.createProject},
		{"PATCH", "/api/initiatives/{id}", "/api/initiatives/" + initiative.ID, `{"summary":"Updated initiative"}`, s.updateInitiative},
		{"PATCH", "/api/initiatives/{id}", "/api/initiatives/" + initiative.ID, `{"projectIds":[]}`, s.updateInitiative},
		{"PATCH", "/api/initiatives/{id}", "/api/initiatives/" + initiative.ID, fmt.Sprintf(`{"contributingTeamIds":[%q]}`, team), s.updateInitiative},
		{"POST", "/api/api-keys", "/api/api-keys", `{"name":"New key","scopes":["read"]}`, s.createAPIKey},
		{"DELETE", "/api/api-keys/{id}", "/api/api-keys/" + keyID, "", s.revokeAPIKey},
		{"DELETE", "/api/views/{id}", "/api/views/" + view.ID, "", s.deleteSavedView},
		{"POST", "/api/views", "/api/views", `{"name":"New view","resource":"issues","scope":"workspace"}`, s.createSavedView},
		{"POST", "/api/labels", "/api/labels", `{"name":"New label"}`, s.createWorkspaceLabel},
		{"DELETE", "/api/documents/{id}", "/api/documents/" + document.ID, "", s.deletePortfolioDocument},
	} {
		t.Run(tc.method+" "+tc.pattern, func(t *testing.T) {
			// Begin at the normal route handler after the authenticated
			// workspace and actor are established.
			ctx := context.WithValue(t.Context(), authUserContextKey{}, user)
			ctx = context.WithValue(ctx, workspaceKeyContextKey{}, workspace)
			ctx, release := beginMetadataOutputReads(store.ContextWithActor(ctx, user))
			defer release()
			mux := http.NewServeMux()
			mux.HandleFunc(tc.method+" "+tc.pattern, tc.mutation)
			// The router opens a COLD scope for the routes that need one; without
			// it such a write is refused before it reaches the database.
			routed := apiErrorEnvelope(s.withColdMetadataRouteMux(mux, mux))
			assertDatabaseOutage(t, (outageRequest{tc.method, tc.path, tc.body, nil}).serve(ctx, routed))
		})
	}
}

func TestDatabaseOutageSharedErrorWriters(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/documents", nil)
	writers := map[string]func(http.ResponseWriter, error){
		"email intake": writeEmailIntakeError,
		"mutation":     func(w http.ResponseWriter, err error) { respondMutation(w, err, http.StatusCreated, nil) },
		"internal":     func(w http.ResponseWriter, err error) { writeInternalError(w, req, err) },
		"api":          func(w http.ResponseWriter, err error) { writeErrorFor(w, req, http.StatusBadRequest, err) },
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			for _, err := range []error{driver.ErrBadConn, mysql.ErrInvalidConn, io.EOF, syscall.ECONNREFUSED, pgconn.ErrConnClosed} {
				w := httptest.NewRecorder()
				write(w, fmt.Errorf("store operation: %w", err))
				assertDatabaseOutage(t, w)
			}
			w := httptest.NewRecorder()
			write(w, &mysql.MySQLError{Number: 1062})
			if w.Code != http.StatusInternalServerError || w.Header().Get("Retry-After") != "" {
				t.Fatalf("non-connection SQL error returned %d, want 500 without Retry-After", w.Code)
			}
		})
	}
}

func TestEmailIntakeMutationErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		retry  bool
	}{
		{store.ErrDatabaseWriteBusy, http.StatusServiceUnavailable, true},
		{store.ErrConcurrentWrite, http.StatusConflict, false},
		{errors.Join(store.ErrCommitOutcomeUnknown, driver.ErrBadConn), http.StatusServiceUnavailable, false},
	} {
		w := httptest.NewRecorder()
		writeEmailIntakeError(w, fmt.Errorf("save address: %w", tc.err))
		if w.Code != tc.status || (w.Header().Get("Retry-After") != "") != tc.retry {
			t.Errorf("status %d, retry %q for %v", w.Code, w.Header().Get("Retry-After"), tc.err)
		}
	}
}

func TestDatabaseOutageLogOmitsRequestValues(t *testing.T) {
	logs := captureServerLogs(t)
	const marker = "private-fixture-value"
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		err := fmt.Errorf("update project %s: %w", r.PathValue("id"), mysql.ErrInvalidConn)
		respondMutation(w, err, http.StatusOK, nil)
	})
	r := httptest.NewRequest(http.MethodPatch, "/api/projects/"+marker, nil)
	r.Header.Set("X-Request-ID", marker)
	w := httptest.NewRecorder()
	requestLog(mux, apiErrorEnvelope(mux)).ServeHTTP(w, r)
	assertDatabaseOutage(t, w)
	if text := logs.String(); strings.Contains(text, marker) || !strings.Contains(text, "cause=mysql_invalid_connection") {
		t.Fatal("outage log did not use a redacted driver code")
	}
}

func TestDatabaseOutageLostConnection(t *testing.T) {
	for _, code := range []uint16{1053, 1152, 1158, 1159, 1160, 1161, 1927} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			err := fmt.Errorf("read: %w", &mysql.MySQLError{Number: code})
			retry := false
			client := &realtimeSocketClient{closeForRetry: func() { retry = true }}
			if !client.retryForDatabase(err) || !retry {
				t.Error("editor did not reconnect")
			}
			w := httptest.NewRecorder()
			respondMutation(w, err, http.StatusOK, nil)
			assertDatabaseOutage(t, w)
			w = httptest.NewRecorder()
			writeDocumentCheckpointError(w, err)
			assertDatabaseOutage(t, w)
			w = httptest.NewRecorder()
			writeDocumentCheckpointError(w, errors.Join(store.ErrCommitOutcomeUnknown, err))
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || strings.Contains(w.Body.String(), "not saved") || !strings.Contains(w.Body.String(), "may have been saved") {
				t.Error("unconfirmed commit must not invite a retry")
			}
		})
	}
	for _, code := range []uint16{1205, 1213} {
		if store.IsDatabaseConnectionError(&mysql.MySQLError{Number: code}) {
			t.Errorf("lock conflict %d classified as connection loss", code)
		}
	}
}

func TestDocumentCheckpointCommitAndCancellation(t *testing.T) {
	lost := &mysql.MySQLError{Number: 1053}
	for _, cause := range []error{context.Canceled, sql.ErrTxDone, errors.Join(context.Canceled, lost)} {
		w := httptest.NewRecorder()
		writeDocumentCheckpointError(w, errors.Join(store.ErrCommitOutcomeUnknown, cause))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" || !strings.Contains(w.Body.String(), unconfirmedChangeMessage) {
			t.Errorf("unconfirmed checkpoint with %T returned %d, want unconfirmed 503 without retry", cause, w.Code)
		}
	}
	w := httptest.NewRecorder()
	writeDocumentCheckpointError(w, errors.Join(context.Canceled, lost))
	if w.Code != http.StatusRequestTimeout || w.Header().Get("Retry-After") != "" || strings.Contains(w.Body.String(), databaseUnavailableMessage) {
		t.Errorf("canceled checkpoint returned %d, want cancellation without retry", w.Code)
	}
}

func TestDocumentCheckpointDatabaseErrors(t *testing.T) {
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	defer db.Close()
	var value int
	failure := db.QueryRowContext(t.Context(), "SELECT missing_checkpoint_column").Scan(&value)
	if !store.IsDatabaseError(failure) || store.IsDatabaseConnectionError(failure) {
		t.Fatal("expected a statement error from the test database")
	}
	for _, err := range []error{sql.ErrTxDone, failure} {
		w := httptest.NewRecorder()
		writeDocumentCheckpointError(w, fmt.Errorf("private query: %w", err))
		if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "private") {
			t.Errorf("database error %T returned %d, want generic 503", err, w.Code)
		}
	}
	w := httptest.NewRecorder()
	writeDocumentBodyError(w, errors.Join(context.Canceled, sql.ErrTxDone))
	if w.Code != http.StatusRequestTimeout || w.Header().Get("Retry-After") != "" {
		t.Errorf("canceled body returned %d, want 408 without retry", w.Code)
	}
	w = httptest.NewRecorder()
	writeDocumentBodyError(w, errors.New("malformed body"))
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad body returned %d", w.Code)
	}
}

func TestDatabaseOutageAfterCommittedStep(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		ctx, admission := store.WithInteractiveWrite(workspaceFixtureContext(t.Context()), time.Time{})
		if err := repo.MutateWorkspace(ctx, f.data.Workspace.URLKey, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.MCPConnectorsEnabled = !data.WorkspaceSettings.MCPConnectorsEnabled
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !store.WriteMayHaveCommitted(ctx) {
			t.Fatal("first step did not record its commit")
		}
		lost := &mysql.MySQLError{Number: 1053}
		response := httptest.NewRecorder()
		w := &writeAdmissionWriter{ResponseWriter: response, ctx: ctx, admission: admission}
		respondMutation(w, lost, http.StatusOK, nil)
		if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "" || !strings.Contains(response.Body.String(), unconfirmedChangeMessage) {
			t.Error("connection loss after a stored step must report an unconfirmed change without inviting a retry")
		}
		checkUnconfirmedToolWrite(t, ctx, lost)
		// A later cancellation cannot describe the entire request as canceled.
		disconnected, cancel := context.WithCancel(ctx)
		cancel()
		r := httptest.NewRequestWithContext(disconnected, http.MethodPatch, "/api/application-policies", nil)
		after := httptest.NewRecorder()
		logs := captureServerLogs(t)
		apiErrorEnvelope(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writer := &writeAdmissionWriter{ResponseWriter: w, ctx: r.Context(), admission: admission}
			respondMutation(writer, r.Context().Err(), http.StatusOK, nil)
		})).ServeHTTP(after, r)
		if after.Code != http.StatusInternalServerError || !strings.Contains(logs.String(), "internal error response") {
			t.Errorf("cancellation after a stored step returned %d, want logged 500", after.Code)
		}
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded, sql.ErrTxDone, store.ErrResourceAccessChanged} {
			got := publicToolError(ctx, "save_comment", cause)
			if got.Error() != unconfirmedChangeMessage {
				t.Errorf("comment after a saved step with %v returned %v", cause, got)
			}
		}
	}
}

func checkUnconfirmedToolWrite(t *testing.T, ctx context.Context, failure error) {
	t.Helper()
	recorder := newToolRecorder(httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/documents", nil))
	respondMutation(recorder, failure, http.StatusOK, nil)
	_, err := recorder.result()
	for _, cause := range []error{failure, err} {
		public := publicToolError(ctx, "save_document", cause)
		// The transport sanitizes the result again outside the call context.
		public = publicToolError(t.Context(), "save_document", public)
		var busy *toolBusyError
		if !errors.As(public, &busy) || !busy.afterCommit || public.Error() != unconfirmedChangeMessage {
			t.Error("tool lost the unconfirmed result", public)
		}
	}
}

func TestDatabaseOutageToolCommit(t *testing.T) {
	lost := &mysql.MySQLError{Number: 1927}
	ctx := store.WithToolWriteOutcome(t.Context())
	checkUnconfirmedToolWrite(t, ctx, errors.Join(store.ErrCommitOutcomeUnknown, lost))
	checkUnconfirmedToolWrite(t, ctx, errors.Join(store.ErrCommitOutcomeUnknown, store.ErrDatabaseWriteBusy))
	if err := publicToolError(ctx, "save_document", lost); err == nil || err.Error() != databaseUnavailableMessage {
		t.Error("connection failure before a write changed its answer", err)
	}
}

func TestCommentToolUnknownCommit(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, sql.ErrTxDone, store.ErrResourceAccessChanged} {
		err := errors.Join(store.ErrCommitOutcomeUnknown, cause)
		got := publicToolError(store.WithToolWriteOutcome(t.Context()), "save_comment", err)
		got = publicToolError(t.Context(), "", got)
		if !errors.Is(got, cause) || got.Error() != unconfirmedChangeMessage {
			t.Errorf("comment commit with %v returned %v", cause, got)
		}
		body, ok := mcpToolCallResult(nil, got, nil)
		if !ok || !strings.Contains(string(mustJSON(t, body)), unconfirmedChangeMessage) {
			t.Errorf("comment result lost its unconfirmed message for %v", cause)
		}
	}
}
