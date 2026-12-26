package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

type epochMoveFixture struct {
	scalePlatformFixture
	repo      *store.SQLiteStore
	handler   http.Handler
	workspace string
	bystander string
	role      string
}

func newEpochMoveFixture(t *testing.T) *epochMoveFixture {
	t.Helper()
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := &epochMoveFixture{scalePlatformFixture: apiKeyScopeFixture(t, repo), repo: repo, role: "member"}
	f.workspace = f.data.Workspace.URLKey
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{miniredis.RunT(t).Addr()}, Prefix: idgen.New("epoch"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	f.handler = newTestHandler(t, &server{store: repo, coordinator: coordinator, uploadPath: t.TempDir()})
	_, bystander := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Epoch bystander", idgen.New("epoch-bystander")+"@example.com", "member", "scope-public")
	f.bystander = bystander.ID
	return f
}

// changeOtherAccess moves the epoch without touching the reader's access.
func (f *epochMoveFixture) changeOtherAccess(t *testing.T) {
	f.role = map[string]string{"member": "admin", "admin": "member"}[f.role]
	if err := f.repo.UpdateMemberRole(t.Context(), f.data.Workspace.ID, f.bystander, f.role); err != nil {
		t.Error(err)
	}
}

// read runs one GET with the reader's session, or with token when it is set.
// before runs ahead of each epoch check, counted from 1. For the Inbox count
// only the check after each page, independently of policy recovery reads.
func (f *epochMoveFixture) read(t *testing.T, client *http.Client, token, path string, before func(int)) (*httptest.ResponseRecorder, int) {
	t.Helper()
	checks, changing := 0, false
	pageRead := false
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("X-Workspace-Key", f.workspace)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	} else {
		origin, _ := url.Parse(f.host.URL)
		for _, cookie := range client.Jar.Cookies(origin) {
			r.AddCookie(cookie)
		}
	}
	r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
		if path == "/api/notifications" && !pageRead {
			pageRead = strings.Contains(query, "n.kind='notification'") && strings.Contains(query, "AS listed")
			return
		}
		if changing || !strings.HasPrefix(query, "SELECT") || !strings.Contains(query, "workspace_authz_epochs") {
			return
		}
		pageRead = false
		checks++
		if before != nil {
			changing = true
			before(checks)
			changing = false
		}
	}))
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w, checks
}

// A read checks the authorization epoch after its snapshot and runs once more
// when it moved. Another person's role change is no reason to tell the reader
// that access is gone; the reader's own removal is.
func TestSnapshotReadWhenEpochMovesTwice(t *testing.T) {
	f := newEpochMoveFixture(t)
	reader, viewer := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Epoch reader", idgen.New("epoch-reader")+"@example.com", "member", "scope-public")
	for _, path := range []string{
		"/api/notifications", "/api/issue-records", "/api/issue-records/scope-issue", "/api/projects", "/api/search?q=Visible", "/api/sync/changes?after=0&limit=1", "/api/labels",
	} {
		t.Run(path, func(t *testing.T) {
			inbox := path == "/api/notifications"
			const notice = "epoch-reader-notice"
			if inbox {
				if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "test.notice", "", nil, func(data *domain.Bootstrap) error {
					now := time.Now().UTC()
					data.Notifications = append(data.Notifications, domain.Notification{ID: notice, RecipientID: viewer.ID, IssueID: "scope-issue", CreatedAt: now, UpdatedAt: now})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := f.repo.ReloadWorkspace(t.Context(), f.workspace); err != nil {
					t.Fatal(err)
				}
			}
			read := func(before func(int)) (*httptest.ResponseRecorder, int) {
				t.Helper()
				w, checks := f.read(t, reader, "", path, before)
				if inbox {
					want := 1
					if before != nil {
						want = 2
					}
					if checks != want || strings.Contains(w.Body.String(), notice) != (w.Code == http.StatusOK) {
						t.Fatalf("Inbox: %d after %d page checks, want %d: %.200s", w.Code, checks, want, w.Body)
					}
				}
				return w, checks
			}
			if w, _ := read(nil); w.Code != http.StatusOK {
				t.Fatalf("undisturbed read: %d: %.200s", w.Code, w.Body)
			}
			// The last check of an undisturbed read is the one before delivery.
			_, last := read(nil)
			once, checks := read(func(n int) {
				if n == last {
					f.changeOtherAccess(t)
				}
			})
			if once.Code != http.StatusOK || checks <= last {
				t.Fatalf("one change: %d after %d checks: %.200s", once.Code, checks, once.Body)
			}
			// The rerun repeats the same checks and finds another change.
			twice, _ := read(func(n int) {
				if n == last || n == 2*last {
					f.changeOtherAccess(t)
				}
			})
			if twice.Code != http.StatusServiceUnavailable || twice.Header().Get("Retry-After") == "" {
				t.Fatalf("two changes: %d, Retry-After %q: %.200s", twice.Code, twice.Header().Get("Retry-After"), twice.Body)
			}
			if again, _ := read(nil); again.Code != http.StatusOK {
				t.Fatalf("read after the changes: %d: %.200s", again.Code, again.Body)
			}
			removed, _ := read(func(n int) {
				switch n {
				case last:
					f.changeOtherAccess(t)
				case 2 * last:
					if err := f.repo.SuspendMember(t.Context(), f.data.Workspace.ID, viewer.ID); err != nil {
						t.Error(err)
					}
				}
			})
			if removed.Code != http.StatusForbidden && removed.Code != http.StatusNotFound {
				t.Fatalf("reader suspended during the second run: %d: %.200s", removed.Code, removed.Body)
			}
			if err := f.repo.ResumeMember(t.Context(), f.data.Workspace.ID, viewer.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
	if used := f.repo.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatal("a refused read kept its work reservation", used)
	}
}

// The handlers below resolve the reader's access themselves. Wherever another
// person's access changes during the request, the reader gets the resource or
// a 503 to retry, never a denial; the reader's own suspension stays a denial.
func TestResourceReadWhenEpochMoves(t *testing.T) {
	f := newEpochMoveFixture(t)
	reader, viewer := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Epoch reader", idgen.New("epoch-reader")+"@example.com", "member", "scope-public")
	key := authRequest[struct{ Secret string }](t, reader, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Epoch key", "scopes": []string{"read"}, "teamIds": []string{"scope-public"}}, f.workspace, http.StatusCreated).Secret
	document := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Epoch", "teamIds": []string{"scope-public"}}, f.workspace, http.StatusCreated)
	for _, tc := range []struct{ name, token, path string }{
		{name: "team", path: "/api/teams/scope-public"},
		{name: "label", path: "/api/issue-labels/scope-label"},
		{name: "cycle", path: "/api/cycles/scope-cycle"},
		{name: "document", path: "/api/documents/" + document.ID},
		{name: "document by key", token: key, path: "/api/documents/" + document.ID},
		{name: "document comments", path: "/api/comments?documentId=" + document.ID},
		{name: "project comments", path: "/api/comments?projectId=scope-allowed-project"},
		{name: "initiative comments", path: "/api/comments?initiativeId=scope-allowed-initiative"},
		{name: "project progress", path: "/api/projects/scope-allowed-project/progress-history"},
		{name: "projects by key", token: key, path: "/api/projects"},
		{name: "project connection", path: "/api/projects?first=5"},
		{name: "document connection", token: key, path: "/api/documents?first=5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, first := f.read(t, reader, tc.token, tc.path, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("undisturbed read: %d: %.200s", w.Code, w.Body)
			}
			// A late access notice can make either read run twice.
			_, last := f.read(t, reader, tc.token, tc.path, nil)
			last = min(first, last)
			busy, denied := 0, 0
			for from := 1; from <= last; from++ {
				w, _ := f.read(t, reader, tc.token, tc.path, func(n int) {
					if n >= from {
						f.changeOtherAccess(t)
					}
				})
				switch {
				case w.Code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != "":
					busy++
				case w.Code != http.StatusOK:
					t.Errorf("other access changes from check %d of %d on: %d, Retry-After %q: %.200s", from, last, w.Code, w.Header().Get("Retry-After"), w.Body)
				}
				suspended := false
				w, _ = f.read(t, reader, tc.token, tc.path, func(n int) {
					if n == from {
						suspended = true
						if err := f.repo.SuspendMember(t.Context(), f.data.Workspace.ID, viewer.ID); err != nil {
							t.Error(err)
						}
					}
				})
				if !suspended {
					t.Fatalf("the read ended before check %d of %d", from, last)
				}
				if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden || w.Code == http.StatusNotFound {
					denied++
				} else {
					t.Errorf("reader suspended at check %d of %d: %d: %.200s", from, last, w.Code, w.Body)
				}
				if err := f.repo.ResumeMember(t.Context(), f.data.Workspace.ID, viewer.ID); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("%d epoch checks: %d busy, %d denied", last, busy, denied)
			if w, _ := f.read(t, reader, tc.token, tc.path, nil); w.Code != http.StatusOK {
				t.Fatalf("read after the changes: %d: %.200s", w.Code, w.Body)
			}
		})
	}
	if used := f.repo.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatal("a refused read kept its work reservation", used)
	}
}
