package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestResourceWindowDocumentSelection(t *testing.T) {
	enableConnectorSecrets(t)
	repo := scaleServerStore(t)
	f := resourceAccessScaleFixture(t, repo)
	ws, public := f.data.Workspace.URLKey, f.data.Teams[0].ID
	private := setupCreate[domain.Team](t, f.admin, f.host.URL+"/api/workspaces/"+ws+"/teams",
		map[string]any{"name": "Private", "key": "PVT", "private": true}, "").ID
	join := func(name string) domain.User {
		_, user := resourceAccessScaleJoin(t, f, name, idgen.New("reader-")+"@example.test", "member", public)
		return user
	}
	member, denied := join("Reader"), join("Other")
	owner := f.data.Viewer
	prefix := idgen.New("links-")
	var projects []domain.Project
	var ids, visible []string
	for i := range 50 {
		team, name := public, "Shared"
		if i%2 == 1 {
			team, name = private, "Private plan"
		}
		id := fmt.Sprintf("%s-%d", prefix, i)
		projects = append(projects, domain.Project{ID: id, Name: name, TeamIDs: []string{team}})
		ids = append(ids, id)
		if team == public {
			visible = append(visible, id)
		}
	}
	var documents []domain.Document
	var trash []domain.TrashEntry
	deleted := func(ref string, actor domain.User, doc domain.Document) {
		doc.PreviousSlugIDs = []string{ref}
		entry := trashWindowDocument(doc.ID, doc.Title, public, actor, time.Now().UTC())
		entry.Payload, _ = json.Marshal(doc)
		trash = append(trash, entry)
	}
	for _, n := range []int{49, 50, 47, 48} {
		id := fmt.Sprintf("%s-live-%d", prefix, n)
		doc := domain.Document{ID: id, Creator: owner, Title: "Document", Content: "Current", Restricted: true, ProjectIDs: ids[:n:n], InheritedTeamIDs: []string{public, private},
			Permissions: []domain.DocumentPermission{{ID: id + "-reader", SubjectType: "user", SubjectID: member.ID, Role: "viewer"}},
			Revisions:   []domain.DocumentRevision{{ID: id + "-version", DocumentID: id, Title: "Earlier", Content: "Previous", Author: owner}}}
		documents = append(documents, doc)
		if n <= 48 {
			// One project links back on its own, and one deleted record shares the reference.
			projects[49].Resources = append(projects[49].Resources, domain.ProjectResource{ID: id, Type: "document", ProjectID: ids[49]})
			deleted(id, owner, domain.Document{ID: id + "-deleted", Creator: owner, Restricted: true})
		}
	}
	for _, n := range []int{50, 51} {
		ref := fmt.Sprintf("%s-former-%d", prefix, n)
		for i := range n {
			doc := domain.Document{ID: fmt.Sprintf("%s-%d", ref, i), Title: "Earlier entry", Creator: owner, Restricted: true}
			actor := owner
			if i >= n-2 {
				actor = member
			}
			if i == n-1 {
				doc.Creator, doc.Title, doc.Content = member, "Selected", "Deleted body"
				if n == 51 {
					doc.ProjectIDs = ids
					doc.InheritedTeamIDs = []string{public, private}
				}
			}
			deleted(ref, actor, doc)
		}
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.document_links", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, projects...)
		data.Documents = append(data.Documents, documents...)
		data.Trash = append(data.Trash, trash...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Dispatch without a pinned browser snapshot so history uses the resource window reader.
	service := &server{store: repo}
	mux := http.NewServeMux()
	service.registerSyncRoutes(mux)
	service.registerScaleRoutes(mux)
	mux.HandleFunc("GET /api/documents/{id}/history", service.documentContentHistory)
	call := func(t *testing.T, viewer domain.User, path, body string, status int) []byte {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		ctx := context.WithValue(t.Context(), authUserContextKey{}, viewer)
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		r.Header.Set("X-Workspace-Key", ws)
		r, closeRead := beginRequestResourceReads(r)
		defer closeRead()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Errorf("%s returned %d, want %d", path, w.Code, status)
		}
		if status == http.StatusNotFound && strings.TrimSpace(w.Body.String()) != `{"error":"document not found"}` {
			t.Errorf("unexpected missing document response for %s", path)
		}
		if viewer.ID != owner.ID && (strings.Contains(w.Body.String(), "Private plan") || strings.Contains(w.Body.String(), `"`+ids[49]+`"`)) {
			t.Errorf("unexpected private project in %s", path)
		}
		return w.Body.Bytes()
	}
	for _, doc := range documents {
		n := len(doc.ProjectIDs)
		t.Run(fmt.Sprintf("projects-%d", n), func(t *testing.T) {
			history := "/api/documents/" + doc.ID + "/history"
			version := doc.Revisions[0]
			var page struct {
				Nodes []scaleRevisionHeader
				Total int
			}
			if json.Unmarshal(call(t, member, history+"?projection=summary", "", 200), &page) != nil || page.Total != 1 || len(page.Nodes) != 1 || page.Nodes[0].ID != version.ID || !page.Nodes[0].BodyOmitted {
				t.Error("wrong revision summary")
			}
			var revision domain.DocumentRevision
			if json.Unmarshal(call(t, member, history+"/"+version.ID, "", 200), &revision) != nil || revision.ID != version.ID || revision.Content != version.Content {
				t.Error("wrong revision body")
			}
			call(t, denied, history+"?projection=summary", "", 404)
			call(t, denied, history+"/"+version.ID, "", 404)
			for _, viewer := range []domain.User{owner, member, denied} {
				var batch store.RecordBatch
				body := fmt.Sprintf(`{"keys":[{"kind":"documents","id":%q}],"projection":"detail"}`, doc.ID)
				raw := call(t, viewer, "/api/sync/batch?surface=resource-window", body, 200)
				if json.Unmarshal(raw, &batch) != nil || len(batch.Items) != 1 {
					t.Error("expected one result")
					continue
				}
				item := batch.Items[0]
				if viewer.ID == denied.ID {
					if !item.Missing || len(item.Data) != 0 {
						t.Error("expected anonymous missing result")
					}
					continue
				}
				want := doc.ProjectIDs
				if viewer.ID == member.ID {
					want = visible[:(n+1)/2]
				}
				var got domain.Document
				if json.Unmarshal(item.Data, &got) != nil || got.ID != doc.ID || got.Content != doc.Content || !slices.Equal(got.ProjectIDs, want) {
					t.Errorf("got %d project links, want %d in document order", len(got.ProjectIDs), len(want))
				}
				if viewer.ID == member.ID && (n == 50 || n == 48) && slices.Contains(got.InheritedTeamIDs, private) {
					t.Error("unexpected private team on shared document")
				}
			}
		})
	}
	for _, n := range []int{50, 51} {
		t.Run(fmt.Sprintf("trash-%d", n), func(t *testing.T) {
			ref := fmt.Sprintf("%s-former-%d", prefix, n)
			path := "/api/resource-windows/trash?resourceId=" + ref
			var entry domain.TrashEntry
			var got domain.Document
			if json.Unmarshal(call(t, member, path, "", 200), &entry) != nil || json.Unmarshal(entry.Payload, &got) != nil ||
				got.ID != fmt.Sprintf("%s-%d", ref, n-1) || got.Content != "Deleted body" || got.DeletedAt == nil || entry.Links != nil {
				t.Error("expected the first readable deleted document")
			}
			if n == 51 && (!slices.Equal(got.ProjectIDs, visible) || slices.Contains(got.InheritedTeamIDs, private)) {
				t.Error("wrong deleted document project links")
			}
			call(t, denied, path, "", 404)
		})
	}
}
