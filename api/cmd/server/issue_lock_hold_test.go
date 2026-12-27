package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func seedDeliveryWorkspace(t *testing.T, repo *store.SQLiteStore, workspace string) domain.ChatIntegrationRecord {
	t.Helper()
	record := domain.ChatIntegrationRecord{WorkspaceKey: workspace, ConnectionID: idgen.New("chat_"), Provider: "lark", AppID: "test-app", Connected: true}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "chat_health.seed", "", nil, func(data *domain.Bootstrap) error {
		for i := 0; i < 256; i++ {
			data.Documents = append(data.Documents, domain.Document{ID: fmt.Sprintf("doc_%s_%d", record.ConnectionID, i), Title: "Other document", Creator: data.Viewer})
		}
		data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: record.ConnectionID, Provider: record.Provider, Name: "Target", Status: "connected"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutChatIntegration(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestChatDeliveryPointWrite(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			record := seedDeliveryWorkspace(t, repo, workspace)
			s := &server{store: repo}
			var locks, writes atomic.Int32
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, key string, run func() error) error {
				if key == workspace {
					locks.Add(1)
				}
				return run()
			}))
			defer repo.SetWorkspaceCoordinator(nil)
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.HasPrefix(q, "UPDATE workspace_metadata_records ") || strings.HasPrefix(q, "INSERT INTO workspace_metadata_records") {
					writes.Add(1)
				}
			})
			clones, decodes := store.WorkspaceMetadataClonesForTesting(), repo.WorkspaceMetadataDecodes()
			failure := &chatPlatformError{Status: 503, Code: 999, Retryable: true}
			for i, deliveryErr := range []error{failure, failure, nil} {
				count := store.CountMetadataReadsForTesting()
				before := count()
				err := s.recordChatDeliveryResultLocked(ctx, record, deliveryErr)
				reads := count()
				if n := reads.SpoolReads - before.SpoolReads; n > 2500 {
					t.Errorf("delivery %d: %d spool reads for one connection", i, n)
				} else {
					t.Logf("delivery %d: %d spool reads", i, n)
				}
				if err != nil {
					t.Fatal(err)
				}
				want := int32(1)
				if i == 1 {
					want = 0
				}
				if clones != store.WorkspaceMetadataClonesForTesting() || decodes != repo.WorkspaceMetadataDecodes() {
					t.Error("delivery cloned or decoded workspace metadata")
				}
				if n, m := locks.Swap(0), writes.Swap(0); n != 0 || m != want {
					t.Errorf("attempt %d: workspace locks=%d metadata writes=%d, want 0 and %d", i, n, m, want)
				}
			}
		})
	}
}

// An exhausted wait allowance makes queueing observable without a timer
// race or a threshold on handler duration.
func issueWriteWithoutWaiting(t *testing.T, f scalePlatformFixture, method, path, body string) (*httptest.ResponseRecorder, int64) {
	t.Helper()
	ctx, admission := store.WithInteractiveWrite(t.Context(), time.Now())
	r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	origin, _ := url.Parse(f.host.URL)
	for _, cookie := range f.admin.Jar.Cookies(origin) {
		r.AddCookie(cookie)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	_, waits := admission.LockWait()
	return w, waits
}

func TestIssueLockHold343(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			record := seedDeliveryWorkspace(t, repo, workspace)
			base := f.host.URL + "/api/issue-records"
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, base, map[string]any{"title": "Work bound", "teamId": f.data.Teams[0].ID}, workspace, http.StatusCreated)
			ctx, cancel := context.WithCancel(store.ContextWithActor(t.Context(), f.data.Viewer))
			defer cancel()
			arrived, done := make(chan struct{}), make(chan error, 1)
			go func() {
				priority := 2
				_, err := repo.UpdateIssueRecord(ctx, workspace, issue.ID, nil, store.IssueMutationScope{Payload: domain.IssueUpdateInput{Priority: &priority}}, func(_ *domain.Bootstrap, target *domain.Issue) error {
					close(arrived)
					<-ctx.Done()
					target.Priority = priority
					return ctx.Err()
				})
				done <- err
			}()
			select {
			case <-arrived:
			case err := <-done:
				t.Fatalf("writer failed before callback: %v", err)
			}
			busy, admission := store.WithInteractiveWrite(t.Context(), time.Now())
			s := &server{store: repo}
			err := s.recordChatDeliveryResultLocked(busy, record, nil)
			if _, n := admission.LockWait(); err != nil || n != 0 {
				t.Errorf("chat waited for the issue writer %d times, error %v", n, err)
			}
			blocked, waits := issueWriteWithoutWaiting(t, f, http.MethodDelete, "/api/issue-records/"+issue.ID, "")
			if blocked.Code != http.StatusServiceUnavailable || blocked.Header().Get("Retry-After") == "" || waits != 1 {
				t.Errorf("contended delete waited %d times, status=%d Retry-After=%q", waits, blocked.Code, blocked.Header().Get("Retry-After"))
			}
			got := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, "/api/issue-records/bootstrap", workspace)
			if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), workspace) {
				t.Errorf("bootstrap during write: %d %.200s", got.Code, got.Body.String())
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled write: %v", err)
			}
			count := store.CountMetadataReadsForTesting()
			before := count()
			updated := authRequest[domain.Issue](t, f.admin, http.MethodPatch, base+"/"+issue.ID, map[string]any{"priority": 1}, workspace, http.StatusOK)
			if n := count().SpoolReads - before.SpoolReads; n > 5000 {
				t.Errorf("patch: %d spool reads", n)
			} else {
				t.Logf("patch: %d spool reads", n)
			}
			if updated.Version != issue.Version+1 || updated.Priority != 1 {
				t.Fatalf("canceled patch committed or following patch failed: version %d priority %d", updated.Version, updated.Priority)
			}
			deleted := make(chan domain.DomainEvent, 1)
			repo.SetWebhookSink(func(key string, event domain.DomainEvent) {
				if key == workspace && event.Type == "issue.deleted" && event.AggregateID == issue.ID {
					deleted <- event
				}
			})
			defer repo.SetWebhookSink(nil)
			before = count()
			authRequest[any](t, f.admin, http.MethodDelete, base+"/"+issue.ID, nil, workspace, http.StatusNoContent)
			if n := count().SpoolReads - before.SpoolReads; n > 12000 {
				t.Errorf("delete: %d spool reads including link cleanup", n)
			} else {
				t.Logf("delete: %d spool reads", n)
			}
			select {
			case event := <-deleted:
				var payload struct {
					Deleted bool              `json:"deleted"`
					Entity  json.RawMessage   `json:"entity"`
					Access  []json.RawMessage `json:"issueAccess"`
				}
				// Deletion only publishes the access snapshot. The store does not
				// attach the old issue body, even when a webhook is configured.
				if len(event.PreviousValues) != 0 {
					t.Fatalf("deletion disclosed %d bytes of previous values", len(event.PreviousValues))
				}
				if json.Unmarshal(event.Snapshot, &payload) != nil || !payload.Deleted || payload.Entity != nil || len(payload.Access) != 1 {
					t.Fatal("wrong deletion snapshot or audience")
				}
			default:
				t.Fatal("missing issue.deleted event")
			}
		})
	}
}

func TestIssueLockHold343InvalidState(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			unlock := repo.HoldWriteLockForTesting()
			defer unlock()
			body := fmt.Sprintf(`{"title":"Invalid","teamId":%q,"stateId":"missing-state-id"}`, f.data.Teams[0].ID)
			w, n := issueWriteWithoutWaiting(t, f, http.MethodPost, "/api/issue-records", body)
			if n != 0 || w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unknown state") {
				t.Fatalf("invalid state waited %d times, status %d %.200s", n, w.Code, w.Body.String())
			}
			// Do not reveal whether a state exists before checking target access.
			body = fmt.Sprintf(`{"title":"Invalid","teamId":%q,"stateId":"missing-state-id","projectId":"inaccessible-project"}`, f.data.Teams[0].ID)
			w, n = issueWriteWithoutWaiting(t, f, http.MethodPost, "/api/issue-records", body)
			if n != 0 || w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "unknown state") {
				t.Fatalf("target denial waited %d times, status %d %.200s", n, w.Code, w.Body.String())
			}
		})
	}
}

func TestIssueLockHold343AccountWork(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			seedDeliveryWorkspace(t, repo, workspace)
			s := &server{store: repo}
			// TestMain resolves the legacy preimage as a differential. Keep
			// its reads out of the isolated writer budget, but report both.
			count := store.CountMetadataReadsForTesting()
			measure := func(t *testing.T) func() int64 {
				t.Helper()
				total, checks := count().SpoolReads, store.AggregateCheckSpoolReadsForTesting()
				work := store.CountAggregateResolutionForTesting()
				return func() int64 {
					t.Helper()
					n, extra := count().SpoolReads-total, store.AggregateCheckSpoolReadsForTesting()-checks
					if got := work(); got.ImageSearches != 0 || got.RecordReads > 8 {
						t.Errorf("unexpected aggregate resolution work: %+v", got)
					}
					if extra < 0 || n < extra {
						t.Fatalf("invalid spool accounting: total %d, differential %d", n, extra)
					}
					t.Logf("total %d, differential %d", n, extra)
					return n - extra
				}
			}
			checkActor := func(t *testing.T, kind, id string) {
				t.Helper()
				rows, err := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{ResourceTypes: []string{kind}, ResourceID: id})
				if err != nil || len(rows) != 1 || rows[0].Actor.ID != f.data.Viewer.ID {
					t.Fatalf("%s audit: want one entry by the acting user, got %d, err=%v", kind, len(rows), err)
				}
			}
			t.Run("audit", func(t *testing.T) {
				id := idgen.New("cha_")
				reads := measure(t)
				s.auditCodeHostAccount(store.ContextWithActor(t.Context(), f.data.Viewer), nil, workspace, "code_host_account.linked", domain.CodeHostAccount{ID: id, UserID: f.data.Viewer.ID})
				if n := reads(); n > 5000 {
					t.Errorf("code host audit read %d frames", n)
				} else {
					t.Logf("audit: %d spool reads", n)
				}
				checkActor(t, "code_host_account", id)
			})
			for _, mode := range []string{"key", "keyWithoutWebhook"} {
				t.Run(mode, func(t *testing.T) {
					if mode == "keyWithoutWebhook" {
						repo.SetWebhookSink(nil)
					}
					reads := measure(t)
					result := authRequest[struct {
						Key domain.APIKey `json:"key"`
					}](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": mode, "scopes": []string{"read"}}, workspace, http.StatusCreated)
					if n := reads(); n > 5000 {
						t.Errorf("api key create read %d frames", n)
					} else {
						t.Logf("api key: %d spool reads", n)
					}
					if result.Key.ID == "" || result.Key.CreatorID != f.data.Viewer.ID {
						t.Fatal("wrong API key owner")
					}
					checkActor(t, "api_key", result.Key.ID)
				})
			}
		})
	}
}

func TestChatDeliveryCompatibility(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			record := seedDeliveryWorkspace(t, repo, workspace)
			view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			if view.SmallRecordWritesEnabled() {
				t.Fatal("fixture needs a view without point writes")
			}
			for _, target := range []*store.SQLiteStore{view, repo} {
				if target == repo {
					if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
						t.Fatal(err)
					}
				}
				service := &server{store: target}
				events := 0
				target.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
					if key == workspace && e.Type == "integration.updated" && e.AggregateID == record.ConnectionID {
						events++
						var payload struct {
							Entity domain.IntegrationConnection `json:"entity"`
						}
						if json.Unmarshal(e.Payload, &payload) != nil || payload.Entity.ID != record.ConnectionID || payload.Entity.Name != "Target" || payload.Entity.LastDeliveryAt == nil {
							t.Error("missing connection snapshot")
						}
					}
				})
				err := service.recordChatDeliveryResultLocked(t.Context(), record, nil)
				target.SetRealtimeSink(nil)
				if err != nil || events != 1 {
					t.Fatalf("point write=%v: events=%d, err=%v", target.SmallRecordWritesEnabled(), events, err)
				}
			}
		})
	}
}

func TestIssueLockHold343Settings(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			member, _ := resourceAccessScaleJoin(t, f, "Editor", idgen.New("editor-")+"@example.test", "member", team)
			record := seedDeliveryWorkspace(t, repo, ws)
			const path = "/api/issue-records"
			issue := authRequest[domain.Issue](t, member, http.MethodPost, f.host.URL+path, map[string]string{"title": "Original", "teamId": team}, ws, http.StatusCreated)
			f.admin = member
			s := &server{store: repo}
			var locks atomic.Int32
			repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, key string, run func() error) error {
				if key == ws {
					locks.Add(1)
				}
				return run()
			}))
			defer repo.SetWorkspaceCoordinator(nil)
			for _, name := range []string{"status", "connect", "audit"} {
				t.Run(name, func(t *testing.T) {
					id := idgen.New("cha_")
					if name == "connect" {
						record.ConnectionID = idgen.New("chat_")
					}
					arrived, resume, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
					var transactions atomic.Int64
					var stopped atomic.Bool
					ctx := store.WithSQLTransactionCountForTesting(store.ContextWithActor(t.Context(), f.data.Viewer), &transactions)
					ctx = store.WithSQLStatementObserver(ctx, func(q string) {
						if transactions.Load() > 0 && stopped.CompareAndSwap(false, true) {
							close(arrived)
							<-resume
						}
					})
					locks.Store(0)
					go func() {
						if name == "audit" {
							s.auditCodeHostAccount(ctx, nil, ws, "code_host_account.linked", domain.CodeHostAccount{ID: id, UserID: f.data.Viewer.ID})
							done <- nil
							return
						}
						done <- s.syncChatConnection(ctx, record, f.data.Viewer.ID, "configured", "success", "")
					}()
					select {
					case err := <-done:
						t.Fatalf("no transaction observed: %v", err)
					case <-arrived:
					}
					if n := locks.Load(); n != 0 {
						t.Errorf("workspace locks at transaction start = %d", n)
					}
					// SQLite reserves its only writer at BEGIN. Exercise concurrent
					// commits on the engines with independent row locks.
					if driver != "sqlite" {
						edit, waits := issueWriteWithoutWaiting(t, f, http.MethodPatch, path+"/"+issue.ID, fmt.Sprintf(`{"title":%q}`, "Edited "+name))
						if edit.Code != http.StatusOK || waits != 0 {
							t.Errorf("edit status %d, waits %d", edit.Code, waits)
						}
						create, waits := issueWriteWithoutWaiting(t, f, http.MethodPost, path, fmt.Sprintf(`{"title":"Next","teamId":%q,"priority":2}`, team))
						if create.Code != http.StatusCreated || waits != 0 {
							t.Errorf("create status %d, waits %d", create.Code, waits)
						}
						page := resourceAccessScaleRead(t, f, member, "", http.MethodGet, path+"/bootstrap", ws)
						if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), ws) {
							t.Errorf("bootstrap status %d", page.Code)
						}
					}
					close(resume)
					if err := <-done; err != nil {
						t.Fatal(err)
					}
					if name == "audit" {
						rows, err := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{ResourceID: id})
						if err != nil || len(rows) != 1 || rows[0].Actor.ID != f.data.Viewer.ID {
							t.Fatalf("audit rows=%d err=%v", len(rows), err)
						}
					} else {
						if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
							t.Fatal(err)
						}
						found := 0
						err := repo.StreamMetadataRecords(t.Context(), ws, "integrationConnections", func(_ store.RecordKey, r io.Reader) error {
							var c domain.IntegrationConnection
							if err := json.NewDecoder(r).Decode(&c); err != nil {
								return err
							}
							if c.ID == record.ConnectionID && c.Status == "configured" && c.LastTestStatus == "ready" {
								found++
							}
							return nil
						})
						if err != nil || found != 1 {
							t.Fatalf("saved connections = %d, err=%v", found, err)
						}
					}
				})
			}
		})
	}
}

func TestIssueLockHold343SharedSelection(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			record := seedDeliveryWorkspace(t, repo, ws)
			ctx := store.ContextWithActor(t.Context(), f.data.Viewer)
			other, err := repo.CreateWorkspace(ctx, "Other", idgen.New("other-"), "us")
			if err != nil {
				t.Fatal(err)
			}
			f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
			s := &server{store: repo, authDisabled: true}
			check := func(want string) {
				t.Helper()
				read, err := repo.BeginAccountRead(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer read.Close()
				if read.Account.LastWorkspaceKey != want {
					t.Fatalf("selected %q, want %q", read.Account.LastWorkspaceKey, want)
				}
			}
			check(other.Workspace.URLKey)
			if err := s.syncChatConnection(ctx, record, f.data.Viewer.ID, "configured", "success", ""); err != nil {
				t.Fatal(err)
			}
			check(ws)
			s.auditCodeHostAccount(ctx, nil, other.Workspace.URLKey, "code_host_account.linked", domain.CodeHostAccount{ID: idgen.New("cha_"), UserID: f.data.Viewer.ID})
			check(other.Workspace.URLKey)
		})
	}
}

// The coordinator serializes deletions. The local lock must remain free
// through family planning, status work and delivery. Give the competing
// writers no queue allowance, and count progress at the SQL boundaries.
func TestIssueLockHold343Mixed(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	base := resourceAccessScaleFixture(t, repo)
	ws := base.data.Workspace.URLKey
	f := initiativeLinkFixture{scalePlatformFixture: base, key: ws, public: base.data.Teams[0].ID}
	member, _ := f.join(t, "Editor", "member", f.public)
	record := seedDeliveryWorkspace(t, repo, ws)
	parent, single, other := f.issueOf(t, f.public), f.issueOf(t, f.public), f.issueOf(t, f.public)
	const children = 64
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.family", parent, nil, func(data *domain.Bootstrap) error {
		root := data.Issues[issueIndexByID(data, parent)]
		for i := range children {
			child := domain.Issue{ID: fmt.Sprintf("child-%03d", i), Identifier: fmt.Sprintf("%s-%d", root.Team.Key, 101+i),
				Number: 101 + i, ParentID: &parent, Team: root.Team, State: root.State, Creator: root.Creator,
				Title: "Child", CreatedAt: root.CreatedAt, UpdatedAt: root.UpdatedAt, Version: 1}
			data.Issues = append(data.Issues, child)
		}
		data.Documents[0].IssueID = parent
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	type deletionKey struct{}
	var coordinated atomic.Bool
	repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, key string, run func() error) error {
		if key != ws || ctx.Value(deletionKey{}) == nil {
			t.Error("unexpected workspace lock outside deletion")
		}
		coordinated.Store(true)
		defer coordinated.Store(false)
		return run()
	}))
	defer repo.SetWorkspaceCoordinator(nil)
	delivered := map[string]int{}
	repo.SetWebhookSink(func(key string, event domain.DomainEvent) {
		if key != ws || event.Type != "issue.deleted" {
			return
		}
		// An untyped callback takes the local writer lock. Stop at the
		// callback so the probe has no changes or events of its own.
		probe, admission := store.WithInteractiveWrite(store.ContextWithActor(t.Context(), f.data.Viewer), time.Now())
		entered := false
		_, err := repo.UpdateIssueRecord(probe, ws, other, nil, store.IssueMutationScope{}, func(*domain.Bootstrap, *domain.Issue) error {
			entered = true
			return store.ErrNoMutation
		})
		if _, waits := admission.LockWait(); err != nil || waits != 0 || !entered || coordinated.Load() {
			t.Errorf("delivery under lock: entered=%t waits=%d coordinated=%t err=%v", entered, waits, coordinated.Load(), err)
		}
		var payload struct {
			IDs []string `json:"issueIds"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil {
			t.Error("missing deletion payload")
		}
		delivered[event.AggregateID] += len(payload.IDs)
	})
	defer repo.SetWebhookSink(nil)

	const path = "/api/issue-records/"
	// Park each request at its first statement until the other requests
	// have entered. Release the single deletion after the family.
	park := func(ctx context.Context, call func(context.Context) int) func() int {
		started, resume, done := make(chan struct{}), make(chan struct{}), make(chan int, 1)
		finish := sync.OnceValue(func() int { close(resume); return <-done })
		var first sync.Once
		ctx = store.WithSQLStatementObserver(ctx, func(string) {
			first.Do(func() { close(started); <-resume })
		})
		go func() { done <- call(ctx) }()
		select {
		case <-started:
		case code := <-done:
			t.Fatalf("request ended before SQL: %d", code)
		}
		return finish
	}
	del := context.WithValue(t.Context(), deletionKey{}, true)
	finishSingle := park(del, func(ctx context.Context) int {
		return f.serve(ctx, f.admin, "", http.MethodDelete, path+single, "").Code
	})
	defer finishSingle()
	finishEdit := park(t.Context(), func(ctx context.Context) int {
		return f.serve(ctx, member, "", http.MethodPatch, path+other, `{"title":"During planning"}`).Code
	})
	defer finishEdit()
	unlock := repo.HoldWriteLockForTesting()
	defer unlock()
	var crossed, locked bool
	ctx, admission := store.WithInteractiveWrite(del, time.Now())
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?") {
			locked = true
			if !crossed {
				t.Error("policy locked before link preparation")
			}
		}
		if crossed || !strings.Contains(q, "THEN record_key ELSE NULL END,collection_order FROM workspace_metadata_records WHERE") {
			return
		}
		crossed = true
		if locked {
			unlock()
			return
		}
		chat, status := store.WithInteractiveWrite(t.Context(), time.Now())
		writes := 0
		var browser sync.Once
		chat = store.WithSQLStatementObserver(chat, func(statement string) {
			browser.Do(func() {
				start := f.serve(t.Context(), f.admin, "", http.MethodGet, path+"bootstrap", "")
				if start.Code != http.StatusOK || !strings.Contains(start.Body.String(), ws) {
					t.Errorf("bootstrap during delivery: %d", start.Code)
				}
			})
			if strings.HasPrefix(statement, "UPDATE workspace_metadata_records ") {
				writes++
				unlock() // installation may take the lock after commit
			}
		})
		err := f.service.recordChatDeliveryResultLocked(chat, record, nil)
		unlock()
		if _, waits := status.LockWait(); err != nil || waits != 0 || writes != 1 {
			t.Errorf("chat: writes=%d waits=%d err=%v", writes, waits, err)
		}
		if code := finishEdit(); code != http.StatusOK {
			t.Errorf("edit during planning: %d", code)
		}
		if saved, err := repo.IssueRecord(t.Context(), ws, other); err != nil || saved.Title != "During planning" {
			t.Errorf("edit not committed during preparation: %v", err)
		}
	})
	family := f.serve(ctx, f.admin, "", http.MethodDelete, path+parent, "")
	unlock()
	finishEdit()
	plain := finishSingle()
	if _, waits := admission.LockWait(); !crossed || !locked || waits != 0 || family.Code != http.StatusNoContent || plain != http.StatusNoContent ||
		delivered[parent] != children+1 || delivered[single] != 1 {
		t.Fatalf("prepared=%t policy=%t waits=%d family=%d single=%d delivered=%v", crossed, locked, waits, family.Code, plain, delivered)
	}
}
