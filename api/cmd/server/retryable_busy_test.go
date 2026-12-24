package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"flow/api/internal/coordination"
	"flow/api/internal/store"
)

func TestIssueRecordsErrorMapsBusyTo503WithRetryAfter(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		code  int
		retry string
	}{
		{"cold slot busy", fmt.Errorf("query: %w", store.ErrColdMetadataBusy), http.StatusServiceUnavailable, "5"},
		{"workspace lock busy", fmt.Errorf("lock: %w", coordination.ErrWorkspaceLockBusy), http.StatusServiceUnavailable, "1"},
		{"work budget", store.ErrMetadataWorkBudget, http.StatusServiceUnavailable, "2"},
		{"handler deadline", fmt.Errorf("search: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, "2"},
		{"authorization revision changed", errors.Join(store.ErrAuthForbidden, store.ErrResourceAccessChanged), http.StatusServiceUnavailable, "2"},
		{"other error stays 500", errors.New("boom"), http.StatusInternalServerError, ""},
		{"forbidden stays 403", store.ErrAuthForbidden, http.StatusForbidden, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			issueRecordsErrorFor(w, httptest.NewRequest(http.MethodGet, "/api/search?q=x", nil), tc.err)
			if w.Code != tc.code || w.Header().Get("Retry-After") != tc.retry {
				t.Fatalf("status %d Retry-After %q, want %d %q: %s", w.Code, w.Header().Get("Retry-After"), tc.code, tc.retry, w.Body.String())
			}
		})
	}
	w := httptest.NewRecorder()
	issueRecordsError(w, context.Canceled)
	if w.Body.Len() != 0 {
		t.Fatalf("a cancelled request must write nothing: %s", w.Body.String())
	}
}

func TestSyncChangesUnavailableCarriesRetryAfter(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/sync/changes?after=0", nil)
	w := httptest.NewRecorder()
	writeSyncChangesUnavailable(w, r, fmt.Errorf("journal: %w", store.ErrColdMetadataBusy))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("busy: %d %q", w.Code, w.Header().Get("Retry-After"))
	}
	w = httptest.NewRecorder()
	writeSyncChangesUnavailable(w, r, errors.New("journal unreadable"))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "2" {
		t.Fatalf("other: %d %q", w.Code, w.Header().Get("Retry-After"))
	}
}

func TestWriteSyncErrorMapsBusy(t *testing.T) {
	logs := captureServerLogs(t)
	w := httptest.NewRecorder()
	writeSyncError(w, fmt.Errorf("synthetic credential record: %w", store.ErrColdMetadataBusy))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Retry-After"))
	}
	w = httptest.NewRecorder()
	writeSyncError(w, fmt.Errorf("synthetic credential record: %w", mysqlDataTooLong()))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unexpected database error status %d", w.Code)
	}
	logged := logs.String()
	if strings.Contains(logged, "synthetic credential record") || strings.Contains(logged, "Data too long") ||
		!strings.Contains(logged, "cause=cold_slot_busy") || !strings.Contains(logged, "cause=mysql_1406") {
		t.Fatal("sync logs must record only safe cause codes")
	}
}

func TestMutationBusyPreservesPermanentRefusals(t *testing.T) {
	for _, err := range []error{store.ErrDatabaseWriteBusy, store.ErrRecordSpoolContended} {
		w := httptest.NewRecorder()
		respondMutation(w, err, http.StatusCreated, nil)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "2" {
			t.Fatalf("transient write refusal returned %d", w.Code)
		}
	}
	for _, err := range []error{store.ErrMetadataWorkBudget, store.ErrRecordSpoolBudget, context.DeadlineExceeded} {
		w := httptest.NewRecorder()
		if writeStoreBusy(w, err) || w.Header().Get("Retry-After") != "" {
			t.Fatal("classified a permanent or uncertain write failure as retryable")
		}
	}
}

func TestMutationWorkRefusalCarriesRetryAfterAndCause(t *testing.T) {
	logs := captureServerLogs(t)
	handler := apiErrorEnvelope(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		respondMutation(w, fmt.Errorf("scoped inputs: %w", store.ErrMetadataWorkBudget), http.StatusOK, nil)
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/projects/project", nil))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "2" ||
		!strings.Contains(w.Body.String(), "UNAVAILABLE") || !strings.Contains(w.Body.String(), metadataWorkRefusedMessage) {
		t.Fatalf("status %d Retry-After %q: %s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	if !strings.Contains(logs.String(), "metadata work refused") || !strings.Contains(logs.String(), "cause=work_budget") {
		t.Fatal("expected the metadata refusal and its cause in the log")
	}
}

func TestSCIMMemberRemovalConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scim.db")
	repo, err := store.OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	handler := newHandler(&server{store: repo, authDisabled: true, uploadPath: t.TempDir()})
	token := requestJSON[store.SCIMToken](t, handler, http.MethodPost, "/api/scim/tokens?workspace=test-workspace", map[string]string{"name": "idp"}, http.StatusCreated)
	requestJSON[any](t, handler, http.MethodPatch, "/api/workspace/preferences?workspace=test-workspace", map[string]string{"scimDeprovisionAction": "remove"}, http.StatusOK)
	f := scimFixture{handler: handler, token: token.Secret}
	const users = "/scim/v2/test-workspace/Users"
	user := f.call(t, http.MethodPost, users, map[string]string{"userName": "leaver@example.test"}, http.StatusCreated)

	id := user["id"].(string)
	workspace := repo.Bootstrap().Workspace.ID
	remove := outageRequest{http.MethodDelete, users + "/" + id, "", outageBearer(f.token)}
	// Token authentication writes its last-use time. Take the writer on
	// the group lookup that follows it, before deprovisioning starts.
	peer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	race := teamCreateMembershipRaceRace{t: t, database: peer}
	defer race.release()
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		if query == "SELECT group_id FROM scim_group_memberships WHERE workspace_id=? AND user_id=?" {
			race.hook()
		}
		if race.conn != nil && strings.Contains(query, " FROM workspace_states WHERE workspace_id=?") {
			t.Error("deprovisioning read the viewer before taking the SQLite writer")
		}
	})
	w := remove.serve(ctx, handler)
	if race.conn == nil || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "2" || w.Header().Get("Content-Type") != scimContentType {
		t.Fatalf("writer held %t, status %d, type %q, Retry-After %q", race.conn != nil, w.Code, w.Header().Get("Content-Type"), w.Header().Get("Retry-After"))
	}
	race.release()
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	requireSCIMError(t, body, "503", "")
	if _, present := body["scimType"]; present || body["detail"] != databaseUnavailableMessage {
		t.Fatal("expected a retryable SCIM database refusal")
	}
	if member, err := repo.SCIMUser(t.Context(), workspace, id); err != nil || !member.Active() {
		t.Fatalf("after refusal: active member %t, error %v", member.Active(), err)
	}

	// On retry the separate workspace removal must already hold the
	// writer when it reads the team rows. The peer has no busy timeout.
	reads := 0
	ctx = store.WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.Contains(query, "FROM team_memberships m WHERE m.workspace_id=? AND m.user_id=? ORDER BY m.team_id") {
			reads++
			_, err := peer.ExecContext(t.Context(), "UPDATE record_journal_context SET tx_id=tx_id WHERE 0")
			if store.DatabaseErrorCode(err) != "sqlite_5" {
				t.Errorf("expected SQLITE_BUSY at the team read, got %v", err)
			}
		}
	})
	if retry := remove.serve(ctx, handler); retry.Code != http.StatusNoContent || reads != 1 {
		t.Fatalf("retry: status %d, team reads %d", retry.Code, reads)
	}
	if _, _, err := repo.WorkspaceRole(t.Context(), workspace, id); !errors.Is(err, store.ErrAuthForbidden) {
		t.Fatalf("expected no workspace membership after retry, got %v", err)
	}
}

func TestOAuthTokenWriteConflict(t *testing.T) {
	db := newScaleDatabase(t)
	host := httptest.NewServer(db.handler(t, false))
	defer host.Close()
	admin := db.login(t, host.URL, db.users[0])
	app := createConfidentialApp(t, host, admin, db.key, []string{"read"})
	code := authorizeCode(t, host, admin, db.key, app.ClientID, "read", "")
	request := outageOAuth("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {oauthTestRedirect}}, app.ClientID, app.ClientSecret)

	view, err := db.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), db.key)
	if err != nil {
		t.Fatal(err)
	}
	handler := uncached((&server{store: view}).exchangeMCPToken)
	// Force a reload, then move the revision while each reload still holds
	// its snapshot. The token transaction must check it again before exchange.
	advance := func() {
		metadataReloadSourceExec(t, db, `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind='metadata'`, db.key)
	}
	advance()
	attempts := 0
	view.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
		attempts++
		return apply()
	}))
	ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.Contains(query, "MAX(head),0) FROM workspace_record_journal_heads") {
			advance()
		}
	})
	w := request.serve(ctx, handler)
	if attempts < 2 || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "2" {
		t.Fatalf("exchange attempts %d, status %d, Retry-After %q", attempts, w.Code, w.Header().Get("Retry-After"))
	}
	var body map[string]string
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || body["error"] != "temporarily_unavailable" || body["error_description"] != store.ErrConcurrentWrite.Error() {
		t.Fatal("expected a retryable OAuth conflict")
	}
	if pair := outageResponse[oauthTokenPair](t, handler, request, http.StatusOK); pair.AccessToken == "" {
		t.Fatal("retry did not issue a token")
	}
}

func TestProtocolWriteErrors(t *testing.T) {
	for _, tc := range []struct {
		err   error
		retry string
	}{
		{store.ErrConcurrentWrite, "2"},
		{store.ErrColdMetadataBusy, "5"},
		{coordination.ErrWorkspaceLockBusy, "1"},
		{store.ErrWriteLockBusy, "2"},
		{store.ErrMetadataWorkBudget, "2"},
		{store.ErrRecordSpoolContended, "2"},
		{store.ErrDatabaseUnavailable, "2"},
		{store.ErrDatabaseWriteBusy, "2"},
		{errors.Join(store.ErrDatabaseWriteBusy, store.ErrConcurrentWrite), "2"},
		{store.ErrResourceAccessChanged, "2"},
		{errors.Join(store.ErrResourceAccessChanged, store.ErrAuthForbidden), "2"},
	} {
		err := fmt.Errorf("operation: %w", tc.err)
		for _, protocol := range []string{"scim", "oauth"} {
			w := httptest.NewRecorder()
			if protocol == "scim" {
				writeSCIMStoreError(w, err)
			} else if !writeOAuthStoreUnavailable(w, err) {
				t.Errorf("OAuth did not handle %v", tc.err)
				continue
			}
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != tc.retry {
				t.Errorf("%s: %v returned %d, Retry-After %q", protocol, tc.err, w.Code, w.Header().Get("Retry-After"))
				continue
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if protocol == "scim" {
				requireSCIMError(t, body, "503", "")
			} else if body["error"] != "temporarily_unavailable" || body["error_description"] == "" {
				t.Error("expected an OAuth temporary failure")
			}
		}
	}
}

func TestMutationConflictResponses(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/issues", nil)
	for name, respond := range map[string]func(http.ResponseWriter, error){
		"mutation":           func(w http.ResponseWriter, err error) { respondMutation(w, err, http.StatusNoContent, nil) },
		"internal":           func(w http.ResponseWriter, err error) { writeInternalError(w, r, err) },
		"api":                func(w http.ResponseWriter, err error) { writeErrorFor(w, r, http.StatusBadRequest, err) },
		"API fallback":       func(w http.ResponseWriter, err error) { writeAPIStoreFailure(w, err, "failed") },
		"records":            issueRecordsError,
		"auth":               func(w http.ResponseWriter, err error) { writeAuthCheckFailure(w, err) },
		"authorization":      func(w http.ResponseWriter, err error) { writeAuthorizationReadFailure(w, r, err) },
		"coding read":        writeCodingReadFailure,
		"coding environment": writeCodingEnvironmentError,
		"coding trigger":     writeCodingTriggerError,
	} {
		for _, tc := range []struct {
			err    error
			status int
			retry  string
		}{
			{store.ErrConcurrentWrite, http.StatusConflict, ""},
			{store.ErrResourceAccessChanged, http.StatusServiceUnavailable, "2"},
			{store.ErrMetadataWorkBudget, http.StatusServiceUnavailable, "2"},
			{errors.Join(store.ErrDatabaseWriteBusy, store.ErrConcurrentWrite), http.StatusServiceUnavailable, "2"},
		} {
			w := httptest.NewRecorder()
			respond(w, fmt.Errorf("fixture detail: %w", tc.err))
			if w.Code != tc.status || w.Header().Get("Retry-After") != tc.retry || strings.Contains(w.Body.String(), "fixture detail") {
				t.Errorf("%s: %v returned %d, Retry-After %q", name, tc.err, w.Code, w.Header().Get("Retry-After"))
			}
		}
	}
}
