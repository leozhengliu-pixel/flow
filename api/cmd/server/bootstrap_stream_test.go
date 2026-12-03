package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestCompatibilityBootstrapConcurrentAdmission(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	repo, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := issueBootstrapRoutesSeed(t, repo)
	workspace := f.data.Workspace.URLKey
	member, viewer := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Checking admission", idgen.New("admission-")+"@example.test", "member", f.public)
	if err := repo.MutateWorkspace(t.Context(), workspace, "test.bootstrap_admission", "", nil, func(data *domain.Bootstrap) error {
		data.ExportJobs = append(data.ExportJobs, domain.ExportJob{ID: "admission-export", UserID: f.data.Viewer.ID, Format: "csv", Status: "completed", Filename: "test.csv"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	service := &server{store: view, uploadPath: t.TempDir()}
	handler := newTestHandler(t, service)
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	finish := func() { unblock.Do(func() { close(release) }) }
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Hold-Outline") == "yes" {
			var once sync.Once
			ctx := store.WithSQLStatementObserver(r.Context(), func(query string) {
				if strings.Contains(query, "FROM issue_records i WHERE i.workspace_key=") {
					once.Do(func() {
						close(entered)
						select {
						case <-release:
						case <-r.Context().Done():
						}
					})
				}
			})
			r = r.WithContext(ctx)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(host.Close)
	t.Cleanup(finish)
	type result struct {
		status int
		header http.Header
		body   []byte
		err    error
	}
	get := func(client *http.Client, path string, hold bool) result {
		timeout := 2 * time.Second
		if hold {
			timeout = 20 * time.Second
		}
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, host.URL+path, nil)
		request.Header.Set("X-Workspace-Key", workspace)
		if hold {
			request.Header.Set("X-Test-Hold-Outline", "yes")
		}
		response, err := client.Do(request)
		if err != nil {
			return result{err: err}
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		return result{response.StatusCode, response.Header, body, err}
	}
	first := make(chan result, 1)
	go func() { first <- get(member, "/api/bootstrap", true) }()
	select {
	case <-entered:
	case got := <-first:
		t.Fatalf("bootstrap did not reach the outline: status=%d err=%v", got.status, got.err)
	case <-time.After(10 * time.Second):
		t.Fatal("bootstrap did not start its outline")
	}
	others := make(chan result, 9)
	for range cap(others) {
		go func() { others <- get(member, "/api/bootstrap", false) }()
	}
	for range cap(others) {
		got := <-others
		assertDownloadBusy(t, got.status, got.header, got.body, got.err, "BOOTSTRAP_BUSY")
	}
	if got := get(f.admin, "/api/exports/admission-export/download", false); got.err != nil || got.status != http.StatusOK ||
		!bytes.Contains(got.body, []byte("SW145_HAND_ISSUE")) || !strings.Contains(got.header.Get("Content-Disposition"), "test.csv") {
		t.Fatalf("bootstrap blocked the export: status=%d err=%v body=%.*s", got.status, got.err, 200, got.body)
	}
	finish()
	got := <-first
	var data domain.Bootstrap
	if got.err != nil || got.status != http.StatusOK || json.Unmarshal(got.body, &data) != nil || got.header.Get(changeCursorHeader) == "" {
		t.Fatalf("bootstrap did not finish: status=%d err=%v body=%.*s", got.status, got.err, 200, got.body)
	}
	if data.Viewer.ID != viewer.ID || len(data.Comments[f.issue]) == 0 || data.Comments[f.issue][0].ID == "" ||
		!bytes.Contains(got.body, []byte("SW145_HAND_COMMENT")) || !bytes.Contains(got.body, []byte("Issue body /uploads/sw145-issue.png")) ||
		bytes.Contains(got.body, []byte("M2 private grant")) || bytes.Contains(got.body, []byte(`"id":"m2-unrelated"`)) {
		t.Fatal("bootstrap did not deliver the member's full permission-filtered snapshot")
	}
}

func assertDownloadBusy(t *testing.T, status int, header http.Header, body []byte, err error, code string) {
	t.Helper()
	var answer apiErrorBody
	if err != nil || status != http.StatusServiceUnavailable || header.Get("Retry-After") != "3" ||
		json.Unmarshal(body, &answer) != nil || answer.Code != code || answer.Type != apiErrorUnavailable {
		t.Fatalf("want %s with Retry-After, got status=%d retry=%q err=%v body=%.*s", code, status, header.Get("Retry-After"), err, 200, body)
	}
}

func TestCompatibilityBootstrapCancellationReleasesAdmission(t *testing.T) {
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_SPOOL_MAX_BYTES", "1048576")
	t.Setenv("TMPDIR", t.TempDir())
	mux := http.NewServeMux()
	entered, finished := make(chan struct{}), make(chan struct{})
	mux.Handle(compatibilityBootstrapRoute, detachLegacyDownload(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "hold" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"issues":[`)
			close(entered)
			<-r.Context().Done()
			return
		}
		writeBootstrapJSON(w, domain.Bootstrap{})
	})))
	handler := admitLegacyDownloads(mux, mux, compatibilityBootstrapBudget)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "hold" {
			defer close(finished)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(host.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, host.URL+"/api/bootstrap?hold", nil)
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		if response, err := host.Client().Do(request); err == nil {
			_ = response.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first bootstrap was not admitted")
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not release the cancelled request")
	}
	<-clientDone
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil))
	if w.Code != http.StatusOK || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("admission did not recover: status=%d", w.Code)
	}
}

func TestCompatibilityBootstrapDeadline(t *testing.T) {
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("TMPDIR", t.TempDir())
	for _, spool := range []string{"1048576", "0"} {
		t.Run("spool="+spool, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_SPOOL_MAX_BYTES", spool)
			mux := http.NewServeMux()
			mux.Handle(compatibilityBootstrapRoute, detachLegacyDownload(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(changeCursorHeader, "123")
				_, _ = io.WriteString(w, `{"issues":[`)
				_ = http.NewResponseController(w).Flush()
				<-r.Context().Done()
			})))
			host := httptest.NewServer(admitLegacyDownloads(mux, compressAPIResponses(mux), 250*time.Millisecond))
			defer host.Close()
			client := host.Client()
			client.Timeout = 2 * time.Second
			response, err := client.Get(host.URL + "/api/bootstrap")
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if spool == "0" {
				if response.StatusCode != http.StatusOK || err == nil {
					t.Fatalf("a timed-out direct stream must fail its body read: status=%d err=%v", response.StatusCode, err)
				}
				return
			}
			assertDownloadBusy(t, response.StatusCode, response.Header, body, err, "BOOTSTRAP_DEADLINE")
			if response.Header.Get(changeCursorHeader) != "" {
				t.Fatal("deadline refusal carried a snapshot cursor")
			}
		})
	}
}

func TestStreamBootstrapPreservesJSONContract(t *testing.T) {
	for _, data := range []domain.Bootstrap{
		{},
		{Issues: []domain.Issue{}, Comments: map[string][]domain.Comment{}, Activities: map[string][]domain.ActivityEvent{}, Notifications: []domain.Notification{}, NotificationDeliveries: []domain.NotificationDelivery{}},
		{Issues: []domain.Issue{{ID: "issue", Title: "quoted \"<title>\""}}, Comments: map[string][]domain.Comment{"issue": {{ID: "comment", Body: "body\ntext"}}}, Activities: map[string][]domain.ActivityEvent{"issue": {{ID: "event", Type: "issue.created"}}}, Notifications: []domain.Notification{{ID: "notification"}}, NotificationDeliveries: []domain.NotificationDelivery{{ID: "delivery"}}},
	} {
		w := httptest.NewRecorder()
		writeBootstrapJSON(w, data)
		var got, want any
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatal("streaming changed the bootstrap JSON contract")
		}
	}
}

type failedBootstrapWriter struct{ writes int }

func (w *failedBootstrapWriter) Write(p []byte) (int, error) {
	w.writes++
	return 0, errors.New("disconnected")
}

func TestBootstrapArrayStopsAfterDisconnectedClient(t *testing.T) {
	w := &failedBootstrapWriter{}
	if err := encodeBootstrapArray(w, json.NewEncoder(w), make([]domain.Issue, 1000)); err == nil || w.writes != 1 {
		t.Fatalf("continued writing after disconnect: writes=%d err=%v", w.writes, err)
	}
}

func notificationIDs(data domain.Bootstrap) map[string]bool {
	ids := map[string]bool{}
	for _, notification := range data.Notifications {
		ids[notification.ID] = true
	}
	return ids
}

// A deleted or archived notification is inbox history. The full bootstrap must
// not ship it, or a client that caches the snapshot keeps rendering the row
// after the server has removed it.
func TestLegacyBootstrapOmitsDeletedAndArchivedNotifications(t *testing.T) {
	_, handler, data, _ := applicationFixture(t)
	issue := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Reminder target", "teamId": data.Teams[0].ID}, http.StatusCreated)
	remindAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	live := requestJSON[domain.Notification](t, handler, http.MethodPost, "/api/issues/"+issue.ID+"/reminders", map[string]any{"remindAt": remindAt}, http.StatusCreated)
	if !notificationIDs(requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK))[live.ID] {
		t.Fatal("live reminder missing from bootstrap")
	}

	deleted := requestJSON[domain.Notification](t, handler, http.MethodPost, "/api/issues/"+issue.ID+"/reminders", map[string]any{"remindAt": remindAt}, http.StatusCreated)
	requestJSON[domain.Notification](t, handler, http.MethodPatch, "/api/notifications/"+deleted.ID, map[string]any{"deleted": true}, http.StatusOK)
	archived := requestJSON[domain.Notification](t, handler, http.MethodPost, "/api/issues/"+issue.ID+"/reminders", map[string]any{"remindAt": remindAt}, http.StatusCreated)
	requestJSON[domain.Notification](t, handler, http.MethodPatch, "/api/notifications/"+archived.ID, map[string]any{"archived": true}, http.StatusOK)

	ids := notificationIDs(requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK))
	if ids[deleted.ID] {
		t.Fatal("deleted notification remained in bootstrap")
	}
	if ids[archived.ID] {
		t.Fatal("archived notification remained in bootstrap")
	}
	if !ids[live.ID] {
		t.Fatal("live notification disappeared from bootstrap")
	}
}

// The full bootstrap streams issue records (which store the agent state empty)
// but keeps the outline's delegated session status, so list rows can draw the
// session pill without the paged issue-records endpoint.
func TestBootstrapIssuesIncludeAgentSessionState(t *testing.T) {
	s, handler, data, app := applicationFixture(t)
	issue := requestJSON[domain.Issue](t, handler, http.MethodPost, "/api/issues", map[string]any{"title": "Delegated work", "teamId": data.Teams[0].ID, "assigneeId": data.Viewer.ID}, http.StatusCreated)
	updated := requestJSON[domain.Issue](t, handler, http.MethodPatch, "/api/issue-records/"+issue.ID, map[string]any{"delegateId": app.UserID}, http.StatusOK)
	task, err := s.store.AgentTask(t.Context(), data.Workspace.URLKey, updated.AgentSessionID)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	for _, item := range bootstrap.Issues {
		if item.ID == issue.ID {
			if item.AgentSessionState != task.Status {
				t.Fatalf("bootstrap agent session state = %q, want %q", item.AgentSessionState, task.Status)
			}
			return
		}
	}
	t.Fatalf("issue %s missing from bootstrap", issue.ID)
}
