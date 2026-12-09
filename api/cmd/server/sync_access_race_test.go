package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type syncAccessRaceKey struct {
	Key    domain.APIKey `json:"key"`
	Secret string        `json:"secret"`
}

// setSyncAccessRaceHook installs syncAccessSourceSelectedHook for one test.
// The hook runs on the server's request goroutine, so failures are recorded
// and reported by the test goroutine.
func setSyncAccessRaceHook(t *testing.T, hook func(ctx context.Context, attempt int) error) (attempts func() int, failure func() error) {
	t.Helper()
	var mu sync.Mutex
	var last int
	var failed error
	syncAccessSourceSelectedHook = func(ctx context.Context, attempt int) {
		mu.Lock()
		defer mu.Unlock()
		last = max(last, attempt)
		if err := hook(ctx, attempt); err != nil && failed == nil {
			failed = err
		}
	}
	t.Cleanup(func() { syncAccessSourceSelectedHook = nil })
	return func() int {
			mu.Lock()
			defer mu.Unlock()
			return last
		}, func() error {
			mu.Lock()
			defer mu.Unlock()
			return failed
		}
}

// resetSyncAccessCache drops this server's cached event accesses. A cached
// access for an unchanged epoch is reused without resolving, so the race is
// reached by another replica or after eviction; this stands in for both.
func resetSyncAccessCache(s *server) {
	if s.realtime == nil {
		return
	}
	cache := &s.realtime.rules.accesses
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.entries, cache.order, cache.bytes, cache.sources = nil, nil, 0, nil
}

type syncAccessRaceError string

func (e syncAccessRaceError) Error() string { return string(e) }

// recordUnrelatedKeyUse commits the asynchronous API key first-use update and
// waits until it advanced the workspace metadata revision without moving the
// authorization epoch, as reported in the issue.
func recordUnrelatedKeyUse(ctx context.Context, repo *store.SQLiteStore, workspace string, key domain.APIKey) error {
	before, epoch, err := repo.RealtimeSourceVersionAndEpoch(ctx, workspace)
	if err != nil {
		return err
	}
	if err := repo.RecordAPIKeyUse(ctx, workspace, key.ID, ""); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		after, afterEpoch, err := repo.RealtimeSourceVersionAndEpoch(ctx, workspace)
		if err != nil {
			return err
		}
		if after.Metadata > before.Metadata {
			if afterEpoch != epoch {
				return syncAccessRaceError("API key usage moved the authorization epoch")
			}
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return syncAccessRaceError("API key usage did not advance the metadata revision")
}

func syncAccessRaceStores(t *testing.T, run func(*testing.T, *store.SQLiteStore, func(scalePlatformFixture) scalePlatformFixture)) {
	t.Helper()
	for _, state := range []string{"warm", "reopened"} {
		t.Run(state, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			open := func() *store.SQLiteStore {
				t.Helper()
				repo, err := store.OpenDatabaseContext(t.Context(), config)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = repo.Close() })
				if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
					t.Fatal("required metadata and journal are not ready")
				}
				return repo
			}
			run(t, open(), func(f scalePlatformFixture) scalePlatformFixture {
				if state == "reopened" {
					repo := open()
					f.repository = repo
					f.service = &server{store: repo, uploadPath: f.service.uploadPath}
					f.host = httptest.NewServer(newTestHandler(t, f.service))
					t.Cleanup(f.host.Close)
				}
				return f
			})
		})
	}
}

func syncAccessRaceCursor(t *testing.T, f scalePlatformFixture) string {
	t.Helper()
	cursor, err := f.repository.RecordJournalHead(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	return cursor
}

func syncAccessRaceKeys(t *testing.T, f scalePlatformFixture, count int) []syncAccessRaceKey {
	t.Helper()
	keys := make([]syncAccessRaceKey, 0, count)
	for index := range count {
		keys = append(keys, authRequest[syncAccessRaceKey](t, f.admin, http.MethodPost, f.host.URL+"/api/api-keys",
			map[string]any{"name": "Sync race key " + strconv.Itoa(index) + " " + strconv.FormatInt(time.Now().UnixNano(), 10), "scopes": []string{"read"}}, f.data.Workspace.URLKey, http.StatusCreated))
	}
	return keys
}

// Issue #261: an unrelated metadata write (API key usage telemetry) that
// commits after the policy source was selected and before access is resolved
// from it is a revision race, not a denial. The request re-resolves against
// current authority and answers 200 with the pending changes.
func TestSyncChangesAccessRaceWithAPIKeyUse(t *testing.T) {
	syncAccessRaceStores(t, func(t *testing.T, repo *store.SQLiteStore, reader func(scalePlatformFixture) scalePlatformFixture) {
		f := resourceAccessScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		key := syncAccessRaceKeys(t, f, 1)[0]
		// A first successful read, as a client polling Sync V2 would have.
		cursor := syncAccessRaceCursor(t, f)
		authRequest[syncV2ChangesResponse](t, f.admin, http.MethodGet, f.host.URL+"/api/sync/changes?after="+cursor, nil, workspace, http.StatusOK)
		created := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Pending sync change", "teamId": f.data.Teams[0].ID}, workspace, http.StatusCreated)

		f = reader(f)
		resetSyncAccessCache(f.service)
		var fired atomic.Bool
		attempts, failure := setSyncAccessRaceHook(t, func(ctx context.Context, attempt int) error {
			if attempt != 1 || !fired.CompareAndSwap(false, true) {
				return nil
			}
			return recordUnrelatedKeyUse(ctx, repo, workspace, key.Key)
		})
		raced := authRequest[syncV2ChangesResponse](t, f.admin, http.MethodGet, f.host.URL+"/api/sync/changes?after="+cursor, nil, workspace, http.StatusOK)
		if err := failure(); err != nil {
			t.Fatal(err)
		}
		if !fired.Load() || attempts() < 2 {
			t.Fatalf("the unrelated write did not race access resolution: fired=%v attempts=%d", fired.Load(), attempts())
		}
		syncAccessSourceSelectedHook = nil
		if raced.ResyncRequired || raced.Next == cursor || len(raced.Transactions) == 0 {
			t.Fatalf("raced read did not return the pending changes: %+v", raced)
		}
		// The issue creation arrives as an upsert of the issue or, for a
		// summary-only issue transaction, an invalidation of issues.
		found := slices.ContainsFunc(raced.Transactions, func(tx syncV2Transaction) bool {
			return slices.Contains(tx.Invalidations, "issues") ||
				slices.ContainsFunc(tx.Upserts, func(upsert syncV2Upsert) bool { return upsert.Key.ID == created.ID })
		})
		if !found {
			t.Fatalf("raced read did not project the created issue: %+v", raced)
		}
		repeat := authRequest[syncV2ChangesResponse](t, f.admin, http.MethodGet, f.host.URL+"/api/sync/changes?after="+cursor, nil, workspace, http.StatusOK)
		if raced.Next != repeat.Next || raced.AuthzEpoch != repeat.AuthzEpoch || raced.HasMore != repeat.HasMore || !reflect.DeepEqual(syncAccessRaceShape(raced), syncAccessRaceShape(repeat)) {
			t.Fatalf("raced page differs from a settled read:\nraced=%+v\nrepeat=%+v", raced, repeat)
		}
	})
}

func TestSyncChangesResetAfterDocumentScopeRace(t *testing.T) {
	for _, surface := range []string{"sync-v2", "local-issues"} {
		t.Run(surface, func(t *testing.T) {
			testSyncChangesResetAfterDocumentScopeRace(t, surface)
		})
	}
}

func TestScaleSyncFirstDocumentInsertKeepsEpoch(t *testing.T) {
	syncAccessRaceStores(t, func(t *testing.T, seed *store.SQLiteStore, reader func(scalePlatformFixture) scalePlatformFixture) {
		f := reader(resourceAccessScaleFixture(t, seed))
		workspace := f.data.Workspace.URLKey
		team := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+workspace+"/teams",
			map[string]any{"name": "Private document team", "key": "PDT", "private": true}, "", http.StatusCreated)
		inside, _ := resourceAccessScaleJoin(t, f, "Team member", idgen.New("sync-doc-")+"@example.test", "member", team.ID)
		outside, _ := resourceAccessScaleJoin(t, f, "Outside member", idgen.New("sync-doc-")+"@example.test", "member", f.data.Teams[0].ID)
		cursor := syncAccessRaceCursor(t, f)
		read := func(t *testing.T, client *http.Client, epoch string) syncV2ChangesResponse {
			t.Helper()
			return authRequest[syncV2ChangesResponse](t, client, http.MethodGet,
				f.host.URL+"/api/sync/changes?after="+cursor+"&authzEpoch="+epoch, nil, workspace, http.StatusOK)
		}
		baseline := read(t, inside, "")
		if other := read(t, outside, baseline.AuthzEpoch); baseline.AuthzEpoch == "" || baseline.ResyncRequired || other.ResyncRequired || other.AuthzEpoch != baseline.AuthzEpoch {
			t.Fatalf("readers did not start at the same epoch: inside=%+v outside=%+v", baseline, other)
		}
		created := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
			map[string]any{"title": "New private document", "teamIds": []string{team.ID}}, workspace, http.StatusCreated)
		head := syncAccessRaceCursor(t, f)
		for _, reader := range []struct {
			name    string
			client  *http.Client
			visible bool
		}{
			{"team-member", inside, true},
			{"outside-member", outside, false},
		} {
			t.Run(reader.name, func(t *testing.T) {
				page := read(t, reader.client, baseline.AuthzEpoch)
				if head == cursor || page.ResyncRequired || page.AuthzEpoch != baseline.AuthzEpoch || page.Next != head {
					t.Fatalf("expected delivery through %q at epoch %q, got %+v", head, baseline.AuthzEpoch, page)
				}
				found := false
				for _, tx := range page.Transactions {
					for _, upsert := range tx.Upserts {
						if upsert.Key.ID == created.ID {
							found = true
							if upsert.Key.Kind != "documents" || upsert.Version != "1" || upsert.Projection != "summary" {
								t.Fatalf("unexpected first document upsert: %+v", upsert)
							}
						}
					}
					if slices.ContainsFunc(tx.Removals, func(removal syncV2Removal) bool { return removal.Key.ID == created.ID }) {
						t.Fatal("page exposed a new document as a removal")
					}
				}
				if found != reader.visible {
					t.Fatalf("new document upsert present=%t, want %t", found, reader.visible)
				}
			})
		}
	})
}

func testSyncChangesResetAfterDocumentScopeRace(t *testing.T, surface string) {
	t.Helper()
	syncAccessRaceStores(t, func(t *testing.T, seed *store.SQLiteStore, reader func(scalePlatformFixture) scalePlatformFixture) {
		f := reader(resourceAccessScaleFixture(t, seed))
		repo := f.repository
		workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
		document := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
			map[string]any{"title": "Document whose scope changes", "teamIds": []string{f.data.Teams[0].ID}}, workspace, http.StatusCreated)
		cursor := syncAccessRaceCursor(t, f)
		access, err := repo.ResolveEventAccess(t.Context(), workspace, f.data.Viewer.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		r := (scalePrincipal{user: f.data.Viewer}).request(workspace)
		r.Method = http.MethodGet
		r.URL.Path = "/api/sync/changes"
		r.Header.Set("X-Workspace-Key", workspace)
		r.URL.RawQuery = "surface=local-store&after=" + cursor + "&authzEpoch=" + access.AuthzEpoch
		reads := 0
		journal := scaleJournalFunc(func(ctx context.Context, id, after string, limit, maxBytes int) (store.CommittedPage, error) {
			page, err := repo.ReadCommittedChanges(ctx, id, after, limit, maxBytes)
			reads++
			if reads == 1 && err == nil {
				if page.Head != cursor || len(page.Transactions) != 0 || page.AuthzEpoch != access.AuthzEpoch {
					t.Fatalf("the poll must start at head %q and epoch %q: %+v", cursor, access.AuthzEpoch, page)
				}
				// Commit after the journal page was read and before its delivery check.
				authRequest[domain.Document](t, f.admin, http.MethodPatch, f.host.URL+"/api/documents/"+document.ID,
					map[string]any{"teamIds": []string{}}, workspace, http.StatusOK)
			}
			return page, err
		})
		w := httptest.NewRecorder()
		service := &server{store: repo, realtime: newRealtimeHub()}
		if surface == "local-issues" {
			service.localStoreIssueChanges(w, r, journal, workspaceID)
		} else {
			service.syncChangesWithJournal(w, r, journal)
		}
		epoch, err := repo.AuthzEpoch(t.Context(), workspaceID)
		if err != nil || epoch == access.AuthzEpoch {
			t.Fatalf("document scope write did not advance epoch: %q -> %q (%v)", access.AuthzEpoch, epoch, err)
		}
		if w.Code != http.StatusOK {
			t.Fatalf("authorized session got %d after %d journal reads: %s", w.Code, reads, w.Body)
		}
		var result syncV2ChangesResponse
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if reads != 2 || !result.ResyncRequired || result.Next != cursor || result.Head != syncAccessRaceCursor(t, f) ||
			result.AuthzEpoch != epoch || result.HasMore || len(result.Transactions) != 0 {
			t.Fatalf("expected an empty reset at the current epoch, got %+v after %d journal reads", result, reads)
		}
	})
}

// syncAccessRaceShape compares pages without upsert versions, which a later
// read may legitimately observe as newer for a record touched in between.
func syncAccessRaceShape(page syncV2ChangesResponse) []string {
	shape := []string{}
	for _, tx := range page.Transactions {
		shape = append(shape, "tx:"+tx.TxID+":"+tx.Seq)
		for _, upsert := range tx.Upserts {
			shape = append(shape, "upsert:"+upsert.Key.Kind+":"+upsert.Key.ID)
		}
		for _, removal := range tx.Removals {
			shape = append(shape, "removal:"+removal.Key.Kind+":"+removal.Key.ID)
		}
		shape = append(shape, tx.Invalidations...)
	}
	return shape
}

// A race that persists through every bounded attempt answers a retryable 503
// with Retry-After, never 403.
func TestSyncChangesAccessRaceExhaustedIsRetryable(t *testing.T) {
	syncAccessRaceStores(t, func(t *testing.T, repo *store.SQLiteStore, reader func(scalePlatformFixture) scalePlatformFixture) {
		f := resourceAccessScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		keys := syncAccessRaceKeys(t, f, syncAccessAttempts)
		cursor := syncAccessRaceCursor(t, f)
		f = reader(f)
		attempts, failure := setSyncAccessRaceHook(t, func(ctx context.Context, attempt int) error {
			if attempt > len(keys) {
				return syncAccessRaceError("resolution exceeded its attempt bound")
			}
			return recordUnrelatedKeyUse(ctx, repo, workspace, keys[attempt-1].Key)
		})
		w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, "/api/sync/changes?after="+cursor, workspace)
		if err := failure(); err != nil {
			t.Fatal(err)
		}
		if attempts() != syncAccessAttempts {
			t.Fatalf("attempts = %d, want %d", attempts(), syncAccessAttempts)
		}
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Fatalf("exhausted race: %d Retry-After=%q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
		}
	})
}

// Genuine denials in the same window still answer 403: a member removed from
// the workspace, and an API key revoked, between source selection and access
// resolution.
func TestSyncChangesAccessRaceKeepsGenuineDenials(t *testing.T) {
	syncAccessRaceStores(t, func(t *testing.T, repo *store.SQLiteStore, reader func(scalePlatformFixture) scalePlatformFixture) {
		f := resourceAccessScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		cursor := syncAccessRaceCursor(t, f)

		t.Run("removed-member", func(t *testing.T) {
			client, member := resourceAccessScaleJoin(t, f, "Sync race member", "sync-race-"+strconv.FormatInt(time.Now().UnixNano(), 10)+"@example.test", "member", f.data.Teams[0].ID)
			f := reader(f)
			authRequest[syncV2ChangesResponse](t, client, http.MethodGet, f.host.URL+"/api/sync/changes?after="+cursor, nil, workspace, http.StatusOK)
			resetSyncAccessCache(f.service)
			var fired atomic.Bool
			_, failure := setSyncAccessRaceHook(t, func(ctx context.Context, attempt int) error {
				if !fired.CompareAndSwap(false, true) {
					return nil
				}
				return repo.RemoveMember(context.WithoutCancel(ctx), f.data.Workspace.ID, member.ID)
			})
			w := resourceAccessScaleRead(t, f, client, "", http.MethodGet, "/api/sync/changes?after="+cursor, workspace)
			if err := failure(); err != nil {
				t.Fatal(err)
			}
			if !fired.Load() || w.Code != http.StatusForbidden {
				t.Fatalf("removed member: fired=%v %d %s", fired.Load(), w.Code, w.Body)
			}
			if _, status, _ := repo.WorkspaceRole(t.Context(), f.data.Workspace.ID, member.ID); status == "active" {
				t.Fatal("removed member is still active in SQL")
			}
		})

		t.Run("revoked-key", func(t *testing.T) {
			key := syncAccessRaceKeys(t, f, 1)[0]
			writer := f
			f := reader(f)
			if w := resourceAccessScaleRead(t, f, nil, key.Secret, http.MethodGet, "/api/sync/changes?after="+cursor, workspace); w.Code != http.StatusOK {
				t.Fatalf("key read before revocation: %d %s", w.Code, w.Body)
			}
			resetSyncAccessCache(f.service)
			var fired atomic.Bool
			_, failure := setSyncAccessRaceHook(t, func(ctx context.Context, attempt int) error {
				if !fired.CompareAndSwap(false, true) {
					return nil
				}
				if status := authRequestStatus(t, writer.admin, http.MethodDelete, writer.host.URL+"/api/api-keys/"+key.Key.ID, nil, workspace); status != http.StatusNoContent {
					return syncAccessRaceError("revoke answered " + strconv.Itoa(status))
				}
				return nil
			})
			w := resourceAccessScaleRead(t, f, nil, key.Secret, http.MethodGet, "/api/sync/changes?after="+cursor, workspace)
			if err := failure(); err != nil {
				t.Fatal(err)
			}
			if !fired.Load() || w.Code != http.StatusForbidden {
				t.Fatalf("revoked key: fired=%v %d %s", fired.Load(), w.Code, w.Body)
			}
			if w := resourceAccessScaleRead(t, f, nil, key.Secret, http.MethodGet, "/api/sync/changes?after="+cursor, workspace); w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
				t.Fatalf("revoked key was accepted on a new request: %d", w.Code)
			}
		})
	})
}
