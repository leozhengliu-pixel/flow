package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type keyUseBackoffContext struct {
	context.Context
	onBackoff func()
}

func (c *keyUseBackoffContext) Done() <-chan struct{} {
	// Skip forwarding Done methods. Only the retry select itself counts,
	// since reads beneath the same handler also check cancellation.
	var pcs [64]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, ".retryInstalledAuthorization.") {
			c.onBackoff()
			break
		}
		if !more || !strings.HasSuffix(frame.Function, ".Done") {
			break
		}
	}
	return c.Context.Done()
}

func TestKeyUseDuringWritePublication(t *testing.T) {
	checkKeyUseDuringWrite(t, http.StatusOK, 2)
}

func TestKeyUseDuringWriteRefreshNearDeadline(t *testing.T) {
	checkKeyUseDuringWriteRefresh(t, http.StatusOK, 2, true)
}

func TestKeyUseDuringWriteRevoked(t *testing.T) {
	checkKeyUseDuringWrite(t, http.StatusUnauthorized, 2)
}

func TestKeyUseDuringWritePersistentLag(t *testing.T) {
	checkKeyUseDuringWrite(t, http.StatusServiceUnavailable, 6)
}

type heldKeyUseRefresh struct {
	context.Context
	function string
	hold     func()
}

func (c heldKeyUseRefresh) Value(key any) any {
	if calledFrom(c.function) {
		c.hold()
	}
	return c.Context.Value(key)
}

func TestKeyUseDuringWriteRefreshDeadline(t *testing.T) {
	t.Run("deadline", func(t *testing.T) { checkKeyUseDuringWrite(t, http.StatusServiceUnavailable, 2) })
	t.Run("cancel", func(t *testing.T) { checkKeyUseDuringWrite(t, http.StatusRequestTimeout, 2) })
}

func TestIssuePatchSharedBackoffDeadline(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	service := &server{store: repo}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		attempts := 0
		handler := service.retryInstalledAuthorization(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts == 2 {
				// Simulate a rolled-back write asking for another admission.
				time.Sleep(1960 * time.Millisecond)
				writeRestartFrom(r).requested = true
				return
			}
			if !deferAuthorizationRetry(r, store.ErrResourceAccessChanged) {
				t.Fatal("expected authorization retry")
			}
		}))
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/api/issue-records/lag", strings.NewReader(`{"priority":2}`))
		w := httptest.NewRecorder()
		retryWriteAdmission(w, r, handler)
		if attempts != 3 || time.Since(start) != 2*time.Second || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "authorization_busy") {
			t.Fatalf("attempts=%d elapsed=%s status=%d", attempts, time.Since(start), w.Code)
		}
	})
}

func checkKeyUseDuringWrite(t *testing.T, wantStatus, wantAttempts int) {
	t.Helper()
	checkKeyUseDuringWriteRefresh(t, wantStatus, wantAttempts, false)
}

func checkKeyUseDuringWriteRefresh(t *testing.T, wantStatus, wantAttempts int, nearDeadline bool) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"title": "Priority edit", "teamId": f.data.Teams[0].ID, "priority": 3}, ws, http.StatusCreated)
	key := authRequest[struct {
		Key    domain.APIKey
		Secret string
	}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys",
		map[string]any{"name": "Issue editor", "scopes": []string{"read", "write"}}, ws, http.StatusCreated)

	blocked := wantAttempts == 2 && (wantStatus == http.StatusServiceUnavailable || wantStatus == http.StatusRequestTimeout)
	var second string
	if blocked {
		second = authRequest[struct{ Key domain.APIKey }](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys",
			map[string]any{"name": "Second editor", "scopes": []string{"read", "write"}}, ws, http.StatusCreated).Key.ID
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := f.service.stopDeliveryScheduler(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.DrainCredentialActivity(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForTesting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	handler := newTestHandler(t, &server{store: view, uploadPath: t.TempDir()})
	view.SetWebhookSink(func(string, domain.DomainEvent) {})
	before, err := view.WorkspacePeerState(ctx, ws)
	if err != nil || !before.Current {
		t.Fatalf("expected current policy before key use: %v", err)
	}

	// Hold the worker between the revision increment and the local install.
	committed, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	view.PauseAfterCommitForTesting(t, func(*sql.Tx) (bool, error) { return true, nil }, func() {
		close(committed)
		<-resume
	})
	if err := view.RecordAPIKeyUse(ctx, ws, key.Key.ID, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-committed:
	case <-ctx.Done():
		t.Fatalf("key use commit hook did not fire: %v", ctx.Err())
	}
	lag, err := view.WorkspacePeerState(ctx, ws)
	if err != nil || lag.Current || lag.MetadataRevision != before.MetadataRevision+1 || lag.AuthzEpoch != before.AuthzEpoch {
		t.Fatalf("expected only key activity ahead of publication: %v", err)
	}

	revoke := wantStatus == http.StatusUnauthorized
	credential := joinedSessionProfile + " WHERE s.token_hash=?"
	if config.Driver == "sqlite" {
		credential = separateSessionProfile
	}
	if revoke {
		credential = "FROM api_key_lookup locator"
	}
	attempts, waits := 0, 0
	policyRead := false
	client, disconnect := context.WithCancel(ctx)
	defer disconnect()
	var waitStart time.Time
	secondRefresh := false
	request := store.WithSQLStatementObserver(client, func(query string) {
		if (blocked || wantAttempts == 6 || nearDeadline) && waits == 0 && waitStart.IsZero() && calledFrom(".RefreshInstalledMetadataSource") {
			waitStart = time.Now()
		}
		if blocked && waits == 1 && !secondRefresh && calledFrom(".RefreshInstalledMetadataSource") {
			secondRefresh = true
			if wantStatus == http.StatusRequestTimeout {
				time.AfterFunc(50*time.Millisecond, disconnect)
			}
		}
		if strings.Contains(query, credential) {
			attempts++
		}
		if strings.Contains(query, "m.generation,m.enabled FROM workspace_states CROSS JOIN record_journal_mode") {
			policyRead = true
		}
	})
	resumeRefresh := make(chan struct{})
	defer close(resumeRefresh)
	request = &keyUseBackoffContext{Context: request, onBackoff: func() {
		waits++
		if !policyRead {
			t.Fatal("backoff without a point policy read")
		}
		policyRead = false
		if waits == 1 && wantAttempts == 2 {
			release()
			if err := view.DrainCredentialActivity(ctx); err != nil {
				t.Fatal(err)
			}
			if blocked {
				// A test view mirrors key use with an unknown revision. Install
				// the first commit so the next point read sees a known stale copy.
				if err := view.ReloadWorkspace(ctx, ws); err != nil {
					t.Fatal(err)
				}
				if err := repo.RecordAPIKeyUse(ctx, ws, second, ""); err != nil {
					t.Fatal(err)
				}
				if err := repo.DrainCredentialActivity(ctx); err != nil {
					t.Fatal(err)
				}
				if next, err := view.WorkspacePeerState(ctx, ws); err != nil || next.Current || next.InstalledRevision != lag.MetadataRevision || next.MetadataRevision != lag.MetadataRevision+1 {
					t.Fatalf("second key publication installed=%d SQL=%d want=%d/%d: %v", next.InstalledRevision, next.MetadataRevision, lag.MetadataRevision, lag.MetadataRevision+1, err)
				}
				started := make(chan struct{})
				// The leader has registered its flight before entering reloadPublication.
				leader := heldKeyUseRefresh{ctx, ".reloadPublication", sync.OnceFunc(func() {
					close(started)
					select {
					case <-resumeRefresh:
					case <-ctx.Done():
					}
				})}
				done := make(chan struct{})
				var refreshErr error
				go func() {
					defer close(done)
					refreshErr = view.RefreshInstalledMetadataSource(leader, ws)
				}()
				t.Cleanup(func() { <-done })
				select {
				case <-started:
				case <-done:
					t.Fatalf("leader returned before reloadPublication hook fired: %v", refreshErr)
				case <-ctx.Done():
					t.Fatalf("waiting for reloadPublication hook: %v", ctx.Err())
				}
			}
			if revoke {
				authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/api-keys/"+key.Key.ID, nil, ws, http.StatusNoContent)
			}
		}
	}}
	wantWaits := wantAttempts - 1
	path := "/api/issues/"
	if nearDeadline {
		path = "/api/issue-records/"
		wantWaits = 0
		// Finish publication before the refresh retains its source.
		request = heldKeyUseRefresh{request, ".RefreshInstalledMetadataSource", sync.OnceFunc(func() {
			if attempts != 1 || !policyRead {
				t.Fatal("expected a refresh after the first point policy read")
			}
			release()
			if err := view.DrainCredentialActivity(ctx); err != nil {
				t.Fatal(err)
			}
			if err := view.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
		})}
		clock := patchRetryUntil
		defer func() { patchRetryUntil = clock }()
		patchRetryUntil = func(time.Time) time.Duration {
			// The refresh finishes at 1,985 ms. A clipped wait reaches 2 s.
			if waits != 0 {
				return 0
			}
			return 2*time.Second - 1985*time.Millisecond
		}
	}
	r := httptest.NewRequestWithContext(request, http.MethodPatch, f.host.URL+path+issue.ID, strings.NewReader(`{"priority":2}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", ws)
	if revoke {
		r.Header.Set("Authorization", "Bearer "+key.Secret)
	} else {
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if nearDeadline && (waitStart.IsZero() || client.Err() != nil) {
		t.Fatalf("expected a live refresh: attempts=%d status=%d err=%v", attempts, w.Code, client.Err())
	}
	if blocked || wantAttempts == 6 {
		if waitStart.IsZero() {
			t.Fatalf("refresh SQL hook did not fire: status=%d attempts=%d waits=%d", w.Code, attempts, waits)
		}
		elapsed := time.Since(waitStart)
		if waits < attempts-1 {
			t.Fatalf("missing backoff hook between attempts: status=%d attempts=%d waits=%d elapsed=%s", w.Code, attempts, waits, elapsed)
		}
		if attempts < wantAttempts && elapsed >= 2*time.Second && w.Code == http.StatusServiceUnavailable && strings.Contains(w.Body.String(), "authorization_busy") {
			t.Fatalf("retry deadline expired after %s: status=%d attempts=%d waits=%d", elapsed, w.Code, attempts, waits)
		}
		if waits == 0 {
			t.Fatalf("backoff hook did not fire: status=%d attempts=%d elapsed=%s", w.Code, attempts, elapsed)
		}
	}
	if blocked {
		if !secondRefresh {
			t.Fatalf("second refresh SQL hook did not fire: status=%d attempts=%d waits=%d", w.Code, attempts, waits)
		}
		elapsed := time.Since(waitStart)
		if wantStatus == http.StatusServiceUnavailable {
			if elapsed > 2500*time.Millisecond || client.Err() != nil || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "authorization_busy") {
				t.Fatalf("refresh deadline after %s: status=%d attempts=%d waits=%d body=%s", elapsed, w.Code, attempts, waits, w.Body)
			}
		} else if client.Err() != context.Canceled || elapsed >= 2*time.Second {
			t.Fatalf("client cancellation after %s: status=%d attempts=%d waits=%d body=%s", elapsed, w.Code, attempts, waits, w.Body)
		}
	}
	release()
	if err := view.DrainCredentialActivity(ctx); err != nil {
		t.Fatal(err)
	}
	if w.Code != wantStatus || attempts != wantAttempts || waits != wantWaits {
		t.Fatalf("status=%d attempts=%d waits=%d body=%s", w.Code, attempts, waits, w.Body)
	}
	if wantAttempts == 6 && (!policyRead || !strings.Contains(w.Body.String(), "authorization_busy")) {
		t.Fatal("expected authorization retry exhaustion")
	}
	row, err := repo.IssueRecord(ctx, ws, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := repo.Events(ctx, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	updates := 0
	for _, event := range events {
		if event.Type == "issue.updated" {
			updates++
		}
	}
	wantUpdates, wantPriority := 0, issue.Priority
	if wantStatus == http.StatusOK {
		wantUpdates, wantPriority = 1, 2
	}
	if row.Version != issue.Version+int64(wantUpdates) || row.Priority != wantPriority || updates != wantUpdates {
		t.Fatalf("version=%d priority=%d updates=%d", row.Version, row.Priority, updates)
	}
}

func TestKeyUseDuringWriteSQLiteLock(t *testing.T) {
	// Close idle connections so the peer can take an exclusive file lock
	// before the refresh reads its stamp. The refusal comes from SQLite.
	path := filepath.Join(t.TempDir(), "refresh.db")
	repo := openScaleServerTestStore(t, store.DatabaseConfig{Driver: "sqlite", Path: path, MaxOpenConns: 4, MaxIdleConns: -1})
	f := resourceAccessScaleFixture(t, repo)
	ctx := t.Context()
	if err := f.service.stopDeliveryScheduler(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.DrainCredentialActivity(ctx); err != nil {
		t.Fatal(err)
	}
	peer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	conn, err := peer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, statement := range []string{"PRAGMA locking_mode=EXCLUSIVE", "BEGIN EXCLUSIVE"} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	defer conn.ExecContext(ctx, "ROLLBACK")
	if _, err := peer.ExecContext(ctx, "SELECT 1 FROM workspace_states LIMIT 1"); store.DatabaseErrorCode(err) != "sqlite_5" {
		t.Fatalf("expected SQLite busy, got %v", err)
	}
	attempts := 0
	handler := f.service.retryInstalledAuthorization(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if !deferAuthorizationRetry(r, store.ErrResourceAccessChanged) {
			t.Fatal("expected a refresh")
		}
	}))
	r := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/issue-records/locked", strings.NewReader(`{"priority":2}`))
	r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable || attempts != 1 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status=%d attempts=%d", w.Code, attempts)
	}
}
