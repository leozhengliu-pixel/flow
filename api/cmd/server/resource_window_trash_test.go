package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func trashWindowDocument(id, title, team string, actor domain.User, at time.Time) domain.TrashEntry {
	raw, _ := json.Marshal(map[string]any{"id": id, "title": title, "teamIds": []string{team}, "slugId": id + "-slug", "content": "restore body"})
	return domain.TrashEntry{ID: "trash-" + id, ResourceType: "document", ResourceID: id, Title: title,
		TeamIDs: []string{team}, DeletedBy: actor, DeletedAt: at, ExpiresAt: at.AddDate(0, 0, 30), Payload: raw, Links: &domain.TrashLinks{}}
}

func TestResourceWindowTrashPages(t *testing.T) {
	enableConnectorSecrets(t)
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	private := func(key string) string {
		return setupCreate[domain.Team](t, f.admin, f.host.URL+"/api/workspaces/"+ws+"/teams",
			map[string]any{"name": key, "key": key, "private": true}, "").ID
	}
	a, b := private("TPA"), private("TPB")
	join := func(role, team string) (*http.Client, domain.User) {
		return resourceAccessScaleJoin(t, f, "Trash "+role, idgen.New("trash-reader-")+"@example.test", role, team)
	}
	admin, _ := join("admin", a)
	other, _ := join("admin", b)
	member, author := join("member", b)
	guest, visitor := join("guest", a)
	key := scaleKey(t, f, []string{"read"}, []string{a})
	at := time.Now().UTC().Truncate(time.Second)
	title := strings.Repeat("t", 1024)
	var want [2][]string
	var entries []domain.TrashEntry
	for i := range 3000 {
		team, actor := a, visitor
		if i%2 == 1 {
			team, actor = b, author
		}
		entry := trashWindowDocument(fmt.Sprintf("doc-%04d", 3000-i), title, team, actor, at)
		entries = append(entries, entry)
		want[i%2] = append(want[i%2], entry.ID)
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.trash_pages", "", nil, func(data *domain.Bootstrap) error {
		data.Trash = entries
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, reader := range []struct {
		name   string
		client *http.Client
		token  string
		ids    []string
	}{
		{"admin", admin, "", want[0]}, {"member", member, "", want[1]}, {"guest", guest, "", want[0]},
		{"private team", other, "", want[1]}, {"team key", nil, key, want[0]},
	} {
		t.Run(reader.name, func(t *testing.T) {
			// Settle the key-use revision just before opening its first cursor.
			if reader.token != "" {
				scaleWarmCredential(t, repo, ws, reader.token)
			}
			const path = "/api/resource-windows/trash?limit=100&maxBytes=196608&cursor="
			cursor, revision, seen := "", "", 0
			for {
				w := resourceAccessScaleRead(t, f, reader.client, reader.token, http.MethodGet, path+url.QueryEscape(cursor), ws)
				var page store.RecordPage
				if w.Code != http.StatusOK || w.Body.Len() > 196608 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) == 0 {
					t.Fatalf("after %d rows: status %d, %d bytes", seen, w.Code, w.Body.Len())
				}
				if page.Revision == "" || revision != "" && page.Revision != revision || page.AuthzEpoch == "" {
					t.Fatalf("page identity changed after %d rows", seen)
				}
				revision = page.Revision
				for _, item := range page.Items {
					var entry domain.TrashEntry
					var doc domain.Document
					if seen >= len(reader.ids) || item.Key.ID != reader.ids[seen] || item.Key.Kind != "trash" || item.Version != revision ||
						json.Unmarshal(item.Data, &entry) != nil || entry.ID != item.Key.ID || entry.Title != title || entry.Links != nil ||
						json.Unmarshal(entry.Payload, &doc) != nil || doc.ID != entry.ResourceID || doc.SlugID != doc.ID+"-slug" ||
						doc.Title != title || doc.Content != "" || doc.DeletedAt == nil || !doc.DeletedAt.Equal(at) {
						t.Fatalf("unexpected header at %d: %q", seen, item.Key.ID)
					}
					seen++
				}
				if !page.HasMore {
					if seen != 1500 || page.Next != "" {
						t.Fatalf("finished after %d of 1500 visible entries", seen)
					}
					break
				}
				if page.Next == "" || page.Next == cursor {
					t.Fatal("continuation did not advance")
				}
				cursor = page.Next
			}
		})
	}
}

func TestResourceWindowTrashRevision(t *testing.T) {
	enableConnectorSecrets(t)
	f := resourceAccessScaleFixture(t, scaleServerStore(t))
	ws, api := f.data.Workspace.URLKey, f.host.URL+"/api/"
	var docs []domain.Document
	for i := range 3 {
		docs = append(docs, setupCreate[domain.Document](t, f.admin, api+"documents", map[string]any{
			"title": fmt.Sprint("Deleted ", i), "teamIds": []string{f.data.Teams[0].ID}}, ws))
	}
	remove := func(i int) {
		authRequest[any](t, f.admin, http.MethodDelete, api+"documents/"+docs[i].ID, nil, ws, http.StatusNoContent)
	}
	remove(0)
	remove(1)
	path := api + "resource-windows/trash?limit=1"
	first := func(i int) store.RecordPage {
		page := authRequest[store.RecordPage](t, f.admin, http.MethodGet, path, nil, ws, http.StatusOK)
		var entry domain.TrashEntry
		if !page.HasMore || page.Next == "" || len(page.Items) != 1 || json.Unmarshal(page.Items[0].Data, &entry) != nil || entry.ResourceID != docs[i].ID {
			t.Fatalf("expected document %d first", i)
		}
		return page
	}
	stale := func(page store.RecordPage) {
		authRequest[any](t, f.admin, http.MethodGet, path+"&cursor="+url.QueryEscape(page.Next), nil, ws, http.StatusConflict)
	}
	before := first(1)
	remove(2)
	stale(before)
	deleted := first(2)
	authRequest[any](t, f.admin, http.MethodPost, api+"trash/"+deleted.Items[0].Key.ID+"/restore", nil, ws, http.StatusOK)
	stale(deleted)
	first(1)
}

func TestResourceWindowTrashBudgets(t *testing.T) {
	enableConnectorSecrets(t)
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	service := &server{store: repo}
	read := func(cursor string, limit int) *httptest.ResponseRecorder {
		ctx := context.WithValue(t.Context(), authUserContextKey{}, f.data.Viewer)
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/resource-windows/trash?limit=%d&cursor=%s", limit, url.QueryEscape(cursor)), nil)
		r.Header.Set("X-Workspace-Key", ws)
		r, closeOutput := beginRequestResourceReads(r)
		defer closeOutput()
		w := httptest.NewRecorder()
		service.scaleTrash(w, r)
		return w
	}
	seed := func(size int) {
		t.Helper()
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.trash_budget", "", nil, func(data *domain.Bootstrap) error {
			data.Trash = nil
			for i, slug := range []string{"first", strings.Repeat("s", size), "last"} {
				entry := trashWindowDocument(fmt.Sprint(i), "Document", f.data.Teams[0].ID, f.data.Viewer, time.Now().UTC())
				entry.Payload, _ = json.Marshal(map[string]string{"id": entry.ResourceID, "slugId": slug})
				data.Trash = append(data.Trash, entry)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed(110 << 10)
	release, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkReadRoomForTesting() - 6<<20)
	if err != nil {
		t.Fatal(err)
	}
	busy := read("", 100)
	release()
	if busy.Code != http.StatusServiceUnavailable || busy.Header().Get("Retry-After") == "" {
		t.Errorf("busy window returned %d, Retry-After %q", busy.Code, busy.Header().Get("Retry-After"))
	}
	var page store.RecordPage
	if w := read("", 100); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 3 {
		t.Fatalf("retry returned %d with %d items", w.Code, len(page.Items))
	}
	seed(store.MetadataRecordPageMaxBytes)
	peer := trashWindowPeer(t, repo, ws)
	for _, source := range []string{"installed", "SQL"} {
		if source == "SQL" {
			service.store = peer
		}
		w := read("", 100)
		if w.Code == http.StatusOK {
			var first store.RecordPage
			if json.Unmarshal(w.Body.Bytes(), &first) != nil || len(first.Items) != 1 || first.Items[0].Key.ID != "trash-0" || !first.HasMore || first.Next == "" {
				t.Errorf("%s: expected a continuation at the large entry", source)
				continue
			}
			w = read(first.Next, 100)
		}
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "Sync window unavailable") {
			t.Errorf("%s: oversized row returned %d", source, w.Code)
		}
	}

	seed(16)
	cursor := ""
	for i := range 3 {
		w := read(cursor, 1)
		var page store.RecordPage
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].Key.ID != fmt.Sprint("trash-", i) || page.HasMore != (i < 2) || (page.Next != "") != page.HasMore {
			t.Fatalf("SQL row %d: status %d, items %d", i, w.Code, len(page.Items))
		}
		cursor = page.Next
	}
}

func trashWindowPeer(t *testing.T, repo *store.SQLiteStore, ws string) *store.SQLiteStore {
	t.Helper()
	peer, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.WithdrawInstalledWorkspaceForTesting(ws); err != nil {
		t.Fatal(err)
	}
	return peer
}

func trashWindowResponse(ctx context.Context, ws string, viewer domain.User, handler http.HandlerFunc) *httptest.ResponseRecorder {
	ctx = context.WithValue(ctx, authUserContextKey{}, viewer)
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/resource-windows/trash", nil)
	r.Header.Set("X-Workspace-Key", ws)
	r, closeOutput := beginRequestResourceReads(r)
	defer closeOutput()
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

func observeTrashHeaderRead(ctx context.Context, read func()) context.Context {
	return store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
		if strings.Contains(query, "SELECT SUBSTR(") && strings.Contains(query, "FROM workspace_metadata_records") && len(args) == 5 && args[3] == "trash" {
			read()
		}
	})
}

func TestResourceWindowTrashHeaders(t *testing.T) {
	enableConnectorSecrets(t)
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	private := setupCreate[domain.Team](t, f.admin, f.host.URL+"/api/workspaces/"+ws+"/teams",
		map[string]any{"name": "Closed", "key": "CLD", "private": true}, "").ID
	join := func(role string) domain.User {
		_, user := resourceAccessScaleJoin(t, f, "Trash "+role, idgen.New("trash-reader-")+"@example.test", role, team)
		return user
	}
	member, admin := join("member"), join("admin")
	at := time.Now().UTC().Truncate(time.Second)
	check := func(t *testing.T, viewer domain.User, entries []domain.TrashEntry, want ...string) {
		t.Helper()
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.trash_headers", "", nil, func(data *domain.Bootstrap) error {
			data.Trash = entries
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !repo.InstalledWorkspaceForTesting(ws) {
			t.Fatal("missing installed workspace")
		}
		peer := trashWindowPeer(t, repo, ws)
		var installed string
		for _, db := range []*store.SQLiteStore{repo, peer} {
			sql := db == peer
			reads := 0
			ctx := observeTrashHeaderRead(t.Context(), func() { reads++ })
			w := trashWindowResponse(ctx, ws, viewer, (&server{store: db}).scaleTrash)
			if (reads > 0) != sql {
				t.Errorf("SQL=%t: observed %d SQL header reads", sql, reads)
			}
			var page store.RecordPage
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.HasMore || len(page.Items) != len(want) {
				t.Errorf("SQL=%t: status %d, got %d items, want %d", sql, w.Code, len(page.Items), len(want))
				continue
			}
			for i, id := range want {
				var entry domain.TrashEntry
				if json.Unmarshal(page.Items[i].Data, &entry) != nil || entry.ID != id || strings.Contains(string(entry.Payload), "permissions") {
					t.Errorf("SQL=%t: unexpected header for %s", sql, id)
				}
				if id == "trash-long" {
					var doc domain.Document
					if json.Unmarshal(entry.Payload, &doc) != nil || doc.Title != strings.Repeat("🙂", 2000) || entry.Title != doc.Title {
						t.Errorf("SQL=%t: mismatched document title prefixes", sql)
					}
				}
				if id == "trash-request" && entry.Title != strings.Repeat("a", 1999)+"界" {
					t.Errorf("SQL=%t: unexpected request prefix of %d bytes", sql, len(entry.Title))
				}
			}
			if !sql {
				installed = w.Body.String()
			} else if installed != w.Body.String() {
				t.Error("installed and SQL pages differ")
			}
		}
	}
	for role, viewer := range map[string]domain.User{"member": member, "outside admin": admin} {
		t.Run(role, func(t *testing.T) {
			var entries []domain.TrashEntry
			for _, last := range []domain.IssuePermission{
				{ID: "direct", SubjectType: "user", SubjectID: viewer.ID, Role: "viewer"},
				{ID: "none", SubjectType: "user", SubjectID: viewer.ID, Role: "None"},
				{ID: "team", SubjectType: "team", SubjectID: team, Role: "viewer"},
				{ID: "other", SubjectType: "team", SubjectID: private, Role: "viewer"},
				{ID: "workspace", SubjectType: "workspace", SubjectID: ws, Role: "viewer"},
			} {
				grants := make([]domain.IssuePermission, 500)
				for i := range grants {
					grants[i] = domain.IssuePermission{SubjectType: "user", SubjectID: fmt.Sprint("other-", i), Role: "viewer"}
				}
				grants[499] = last
				entry := trashWindowDocument(last.ID, last.ID, private, viewer, at)
				entry.ResourceType = "issue"
				entry.Payload, _ = json.Marshal(deletedIssuePayload{Issue: domain.Issue{ID: last.ID, Permissions: grants}})
				entries = append(entries, entry)
			}
			check(t, viewer, entries, "trash-direct", "trash-team", "trash-workspace")
		})
	}
	t.Run("request", func(t *testing.T) {
		title := strings.Repeat("a", 1999) + "界🙂" + strings.Repeat("b", (200<<10)-2006)
		entry := trashWindowDocument("request", title, team, member, at)
		entry.ResourceType = "customer_request"
		entry.Payload, _ = json.Marshal(domain.CustomerRequest{ID: entry.ResourceID, Body: title})
		check(t, member, []domain.TrashEntry{entry}, entry.ID)
	})
	t.Run("document title", func(t *testing.T) {
		entry := trashWindowDocument("long", strings.Repeat("🙂", 2001), team, member, at)
		check(t, member, []domain.TrashEntry{entry}, entry.ID)
	})
	t.Run("document", func(t *testing.T) {
		entry := trashWindowDocument("doc", "Title", team, member, at)
		doc := domain.Document{ID: entry.ResourceID, Title: entry.Title, TeamIDs: entry.TeamIDs}
		for i := range 500 {
			doc.Permissions = append(doc.Permissions, domain.DocumentPermission{SubjectType: "user", SubjectID: fmt.Sprint("other-", i), Role: "viewer"})
		}
		entry.Payload, _ = json.Marshal(doc)
		check(t, member, []domain.TrashEntry{entry}, entry.ID)
	})
}

func TestResourceWindowTrashAccessRetry(t *testing.T) {
	enableConnectorSecrets(t)
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	private := setupCreate[domain.Team](t, f.admin, f.host.URL+"/api/workspaces/"+ws+"/teams",
		map[string]any{"name": "Private", "key": "PRV", "private": true}, "").ID
	_, viewer := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", f.data.Teams[0].ID)
	entry := trashWindowDocument("issue", "Issue", private, viewer, time.Now().UTC())
	entry.ResourceType, entry.Payload = "issue", json.RawMessage(`{"issue":{}}`)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.trash_retry", "", nil, func(data *domain.Bootstrap) error {
		data.Trash = []domain.TrashEntry{entry}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := &server{store: trashWindowPeer(t, repo, ws)}
	attempts := 0
	handler := s.retryAuthorizationRead(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts > 1 {
			s.scaleTrash(w, r)
			return
		}
		access, ok := s.syncAccess(w, r)
		if !ok {
			t.Fatal("initial access")
		}
		if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, private, viewer.ID, "member", true); err != nil {
			t.Fatal(err)
		}
		_, err := s.store.TrashWindowPage(r.Context(), access, store.PageRequest{Kind: "trash", Limit: 100, MaxBytes: store.MetadataRecordPageMaxBytes}, false)
		if !deferAuthorizationRetry(r, err) {
			t.Fatalf("expected a retry after team membership changed, got %v", err)
		}
	}))
	w := trashWindowResponse(t.Context(), ws, viewer, handler.ServeHTTP)
	var page store.RecordPage
	if attempts != 2 || w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].Key.ID != entry.ID {
		t.Fatalf("attempts %d, status %d, items %d", attempts, w.Code, len(page.Items))
	}
}

func TestResourceWindowTrashReadError(t *testing.T) {
	enableConnectorSecrets(t)
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.trash_read", "", nil, func(data *domain.Bootstrap) error {
		data.Trash = []domain.TrashEntry{trashWindowDocument("doc", "Document", f.data.Teams[0].ID, f.data.Viewer, time.Now().UTC())}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := &server{store: trashWindowPeer(t, repo, ws)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	interrupted := false
	ctx = observeTrashHeaderRead(ctx, func() {
		interrupted = true
		cancel()
	})
	w := trashWindowResponse(ctx, ws, f.data.Viewer, s.scaleTrash)
	if !interrupted || w.Code != http.StatusServiceUnavailable {
		t.Fatalf("interrupted header query %t, status %d", interrupted, w.Code)
	}
}

func TestResourceWindowTrashInheritedTeams(t *testing.T) {
	enableConnectorSecrets(t)
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
	other := setupCreate[domain.Team](t, f.admin, f.host.URL+"/api/workspaces/"+ws+"/teams",
		map[string]any{"name": "Other", "key": "OTH"}, "")
	doc := domain.Document{ID: "inherited", Title: "Inherited", InheritedTeamIDs: []string{team}}
	full := domain.Bootstrap{Viewer: f.data.Viewer, Teams: []domain.Team{f.data.Teams[0], other}}
	if err := appendTrash(&full, "document", doc.ID, doc.Title, doc); err != nil {
		t.Fatal(err)
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.trash_inherited", "", nil, func(data *domain.Bootstrap) error {
		data.Trash = full.Trash
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer := trashWindowPeer(t, repo, ws)
	for _, allowed := range []string{team, other.ID} {
		key := domain.APIKey{Actor: "app", TeamRestriction: "selected", TeamIDs: []string{allowed}, Scopes: []string{"read"}}
		ctx := context.WithValue(t.Context(), apiKeyContextKey{}, key)
		want := full
		want.Trash = append([]domain.TrashEntry(nil), full.Trash...)
		filterKeyDocuments(&want, key, apiKeyTeamSet(key))
		if (len(want.Trash) == 1) != (allowed == team) {
			t.Fatal("unexpected full list for selected team", allowed)
		}
		var installed string
		for _, db := range []*store.SQLiteStore{repo, peer} {
			sql := db == peer
			read := false
			w := trashWindowResponse(observeTrashHeaderRead(ctx, func() { read = true }), ws, f.data.Viewer, (&server{store: db}).scaleTrash)
			var page store.RecordPage
			if read != sql || w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.HasMore ||
				len(page.Items) != len(want.Trash) || len(page.Items) == 1 && page.Items[0].Key.ID != want.Trash[0].ID {
				t.Errorf("team %s SQL=%t: read SQL=%t, status %d, got %d items, want %d", allowed, sql, read, w.Code, len(page.Items), len(want.Trash))
			}
			if strings.Contains(w.Body.String(), "inheritedTeamIds") {
				t.Error("inherited teams in delivered header")
			}
			if !sql {
				installed = w.Body.String()
			} else if installed != w.Body.String() {
				t.Error("installed and SQL pages differ")
			}
		}
	}
}
