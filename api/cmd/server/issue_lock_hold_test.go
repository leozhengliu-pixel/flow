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

func TestIssueLockHold343PersonalCreate(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			sign := signedByKey(scaleKey(t, f, []string{"read", "write"}, []string{team}))
			key := idgen.New("issue_")
			for _, phase := range []string{"missing", "plain", "save", "replay", "deleted"} {
				invalid := phase == "missing" || phase == "replay" || phase == "deleted"
				if phase == "deleted" {
					authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/issue-records/"+key, nil, ws, http.StatusNoContent)
				}
				if err := repo.DrainCredentialActivity(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				ctx, admission := store.WithInteractiveWrite(t.Context(), time.Now())
				input := domain.IssueCreateInput{TeamID: team, Title: "From a personal key"}
				if invalid {
					state := "unlisted"
					input.StateID = &state
				}
				if phase != "plain" {
					ctx = store.WithIssueCreationKey(ctx, key)
				}
				raw, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				var numbered, checked, locked atomic.Bool
				ctx = store.WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, "FROM issue_records") && strings.Contains(q, "FOR UPDATE") && !numbered.Load() {
						locked.Store(true)
					}
					if strings.Contains(q, "SELECT last_number FROM issue_number_sequences") {
						numbered.Store(true)
					}
					if numbered.Load() && strings.Contains(q, "field='apiKeys'") {
						checked.Store(true)
					}
				})
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/issue-records", strings.NewReader(string(raw)))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Workspace-Key", ws)
				sign(r)
				w := httptest.NewRecorder()
				unlock := func() {}
				if phase != "save" && phase != "replay" {
					unlock = repo.HoldWriteLockForTesting()
				}
				f.host.Config.Handler.ServeHTTP(w, r)
				unlock()
				_, waits := admission.LockWait()
				if phase == "save" || phase == "replay" {
					var issue domain.Issue
					if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &issue) != nil || issue.ID != key {
						t.Fatalf("%s status=%d issue=%q", phase, w.Code, issue.ID)
					}
					if phase == "replay" && (!numbered.Load() || driver != "sqlite" && !locked.Load()) {
						t.Error("replay did not reserve the issue before the sequence")
					}
				} else if invalid {
					if waits != 0 || numbered.Load() || w.Code != 400 || !strings.Contains(w.Body.String(), "unknown state") {
						t.Errorf("invalid state: status=%d numbered=%t waits=%d", w.Code, numbered.Load(), waits)
					}
				} else if w.Code != 201 || !checked.Load() || waits != 0 {
					t.Errorf("create: status=%d live key read=%t waits=%d", w.Code, checked.Load(), waits)
				}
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
