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
	scaleWarmCredential(t, repo, ws, key)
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
			for i, title := range []string{"first", strings.Repeat("t", size), "last"} {
				data.Trash = append(data.Trash, trashWindowDocument(fmt.Sprint(i), title, f.data.Teams[0].ID, f.data.Viewer, time.Now().UTC()))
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
	seed(160 << 10)
	peer, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.WithdrawInstalledWorkspaceForTesting(ws); err != nil {
		t.Fatal(err)
	}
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
