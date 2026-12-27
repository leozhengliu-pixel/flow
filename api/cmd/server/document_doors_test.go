package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func (e linkEditor) attach(t *testing.T, path string) (int, string) {
	t.Helper()
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	part, err := writer.CreateFormFile("file", "note.txt")
	if err == nil {
		_, err = part.Write([]byte("note"))
	}
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.host.URL+path, &form)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", writer.FormDataContentType())
	r.Header.Set("X-Workspace-Key", e.key)
	if e.token != "" {
		r.Header.Set("Authorization", "Bearer "+e.token)
	}
	response, err := e.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(raw)
}

// tool calls a tool with the caller's key. A refused call counts as forbidden.
func (e linkEditor) tool(t *testing.T, name string, args map[string]any) (int, string) {
	t.Helper()
	status, body := e.send(t, http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	var answer struct {
		Error  *struct{ Message string }
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil || status != http.StatusOK {
		t.Fatalf("%s: %d %.200s", name, status, body)
	}
	if answer.Error != nil || answer.Result.IsError {
		return http.StatusForbidden, body
	}
	return status, body
}

type documentRequest struct {
	method, path string
	input        map[string]any
}

// each sends the requests one after the other, up to the first that fails.
// {id} stands for the record that the first one made.
func (e linkEditor) each(t *testing.T, document string, requests ...documentRequest) (status int, body string) {
	t.Helper()
	made := struct{ ID string }{}
	for index, request := range requests {
		status, body = e.send(t, request.method, "/api/documents/"+document+strings.ReplaceAll(request.path, "{id}", made.ID), request.input)
		if status < 200 || status > 299 {
			return status, request.method + " " + request.path + ": " + body
		}
		if index == 0 && (json.Unmarshal([]byte(body), &made) != nil || made.ID == "") && len(requests) > 1 {
			t.Fatalf("%s %s names no record: %.200s", request.method, request.path, body)
		}
	}
	return status, body
}

// Every request that changes, shares or shows a document asks for the same
// role: a grant to read opens the document to an admin outside its team as it
// does to a member, and an archived team gives nothing.
func TestDocumentRequestsAskForPresentRole(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	const (
		reads = 1 << iota
		readsDeleted
		readsDeletedHistory
		comments
		edits
		imports
		manages
	)
	join := func(name, role string, teams ...string) (linkEditor, domain.User) {
		client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, name, idgen.New("requests-")+"@example.test", role, teams...)
		return linkEditor{f, client, ""}, user
	}
	keyOf := func(caller linkEditor, admin bool) linkEditor {
		scopes := []string{"read", "write"}
		if admin {
			scopes = append(scopes, "admin")
		}
		secret := authRequest[struct{ Secret string }](t, caller.client, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": idgen.New("Key "), "scopes": scopes}, f.key, http.StatusCreated).Secret
		return linkEditor{f, http.DefaultClient, secret}
	}
	outside, outsideUser := join("Admin outside", "admin", f.public)
	inside, insideUser := join("Admin inside", "admin", f.public, f.private)
	former, formerUser := join("Archived member", "member", f.public)
	_, memberUser := join("Member", "member", f.public)
	admin := linkEditor{f, f.admin, ""}

	teams := f.host.URL + "/api/workspaces/" + f.key + "/teams"
	archived := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Archived", "key": "ARC", "private": true}, "", http.StatusCreated).ID
	if err := f.peers.stores[0].SetTeamMembership(t.Context(), f.data.Workspace.ID, archived, formerUser.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	titles := map[string]string{}
	create := func(t *testing.T, team, subject, subjectID, role string) string {
		t.Helper()
		title := idgen.New("Team document ")
		id := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": title, "content": "First text", "teamIds": []string{team}}, f.key, http.StatusCreated).ID
		titles[id] = title
		f.patch(t, "/api/documents/"+id, map[string]any{"content": "Text of the team"})
		if role != "" {
			authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+id+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": subject, "subjectId": subjectID, "role": role}}}, f.key, http.StatusOK)
		}
		return id
	}
	own := func(caller linkEditor, id, path string) func(string, map[string]any) (int, string) {
		return func(method string, input map[string]any) (int, string) {
			return caller.send(t, method, "/api/documents/"+id+path, input)
		}
	}
	doors := []struct {
		name  string
		needs int
		open  func(t *testing.T, caller linkEditor, user domain.User, id string) (int, string)
	}{
		{"imports a version", imports, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.send(t, http.MethodPost, "/api/workspace/documents/"+id+"/revisions/import", map[string]any{"content": "Changed text", "createdAt": "2020-01-02T03:04:05Z"})
		}},
		{"reads the deleted document", readsDeleted, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			own(admin, id, "")(http.MethodDelete, nil)
			return own(caller, id, "")(http.MethodGet, nil)
		}},
		// History requires a live document even when the caller can read its trash entry.
		{"reads the history of the deleted document", readsDeletedHistory, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return own(caller, id, "/history")(http.MethodGet, nil)
		}},
		{"reads the document", reads, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return own(caller, id, "")(http.MethodGet, nil)
		}},
		{"follows the document", reads, func(t *testing.T, caller linkEditor, user domain.User, id string) (int, string) {
			return own(caller, id, "/subscribers")(http.MethodPost, map[string]any{"userIds": []string{user.ID}})
		}},
		{"subscribes through preferences", comments, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.send(t, http.MethodPut, "/api/subscriptions/document/"+id, map[string]any{})
		}},
		{"unsubscribes through preferences", comments, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.send(t, http.MethodDelete, "/api/subscriptions/document/"+id, nil)
		}},
		{"adds the document to the favorites", reads, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.send(t, http.MethodPut, "/api/favorites/document/"+id, nil)
		}},
		{"saves the title", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return own(caller, id, "")(http.MethodPatch, map[string]any{"title": titles[id] + " changed"})
		}},
		{"publishes a draft", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.each(t, id,
				documentRequest{http.MethodPost, "/drafts", map[string]any{"content": "Changed text"}},
				documentRequest{http.MethodPost, "/drafts/{id}/publish", nil})
		}},
		{"changes and discards a draft", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.each(t, id,
				documentRequest{http.MethodPost, "/drafts", map[string]any{"content": "Changed text"}},
				documentRequest{http.MethodPatch, "/drafts/{id}", map[string]any{"content": "Changed again"}},
				documentRequest{http.MethodDelete, "/drafts/{id}", nil})
		}},
		{"saves the document with a tool", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.tool(t, "save_document", map[string]any{"id": id, "title": titles[id] + " changed"})
		}},
		{"saves the same title with a tool", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.tool(t, "save_document", map[string]any{"id": id, "title": titles[id]})
		}},
		{"attaches a link with a tool", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.tool(t, "save_attachment", map[string]any{"document": id, "url": "https://example.test/link"})
		}},
		{"restores a version", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			history := authRequest[struct{ Nodes []domain.DocumentRevision }](t, f.admin, http.MethodGet, f.host.URL+"/api/documents/"+id+"/history", nil, f.key, http.StatusOK)
			if len(history.Nodes) == 0 {
				t.Fatal("the document has no version")
			}
			return own(caller, id, "/restore/"+history.Nodes[len(history.Nodes)-1].ID)(http.MethodPost, nil)
		}},
		{"attaches a file", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.attach(t, "/api/documents/"+id+"/attachments")
		}},
		{"edits in the editor", edits, func(t *testing.T, _ linkEditor, user domain.User, id string) (int, string) {
			r := httptest.NewRequest(http.MethodGet, "/api/realtime/ws", nil)
			role, _, err := f.peers.servers[0].socketDocumentRole(r.WithContext(context.WithValue(t.Context(), authUserContextKey{}, user)), f.key, id)
			if err != nil || !canEditDocument(role) {
				return http.StatusForbidden, role
			}
			return http.StatusOK, role
		}},
		{"comments", comments, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return own(caller, id, "/comments")(http.MethodPost, map[string]any{"body": "Comment"})
		}},
		{"changes a comment", comments, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return caller.each(t, id,
				documentRequest{http.MethodPost, "/comments", map[string]any{"body": "Comment"}},
				documentRequest{http.MethodPatch, "/comments/{id}", map[string]any{"body": "Changed"}},
				documentRequest{http.MethodPost, "/comments/{id}/reactions", map[string]any{"emoji": "+1"}},
				documentRequest{http.MethodPut, "/comments/{id}/subscription", map[string]any{"state": "muted"}},
				documentRequest{http.MethodPatch, "/comments/{id}", map[string]any{"resolved": true}},
				documentRequest{http.MethodDelete, "/comments/{id}", nil})
		}},
		{"replaces the grants", manages, func(t *testing.T, caller linkEditor, user domain.User, id string) (int, string) {
			return own(caller, id, "/permissions")(http.MethodPut, map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": "editor"}}})
		}},
		{"changes the access", manages, func(t *testing.T, caller linkEditor, user domain.User, id string) (int, string) {
			return own(caller, id, "/access")(http.MethodPatch, map[string]any{"grants": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": "editor"}}})
		}},
		{"changes and removes a grant", manages, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			grants := authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodGet, f.host.URL+"/api/documents/"+id+"/permissions", nil, f.key, http.StatusOK)
			index := slices.IndexFunc(grants, func(grant domain.DocumentPermission) bool { return grant.SubjectID == memberUser.ID })
			if index < 0 {
				t.Fatal("the grant is not stored")
			}
			path := "/permissions/" + grants[index].ID
			changed, body := own(caller, id, path)(http.MethodPatch, map[string]any{"role": "commenter"})
			removed, answer := own(caller, id, path)(http.MethodDelete, nil)
			if (changed < 300) != (removed < 300) {
				t.Errorf("changing answers %d and removing %d", changed, removed)
			}
			return removed, body + answer
		}},
		{"restores the deleted document", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return own(caller, id, "/restore")(http.MethodPost, nil)
		}},
		{"deletes the document", manages, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return own(caller, id, "")(http.MethodDelete, nil)
		}},
	}
	// What an admin of the team does before the caller's request.
	deleteDocument := func(t *testing.T, id string) {
		t.Helper()
		authRequest[any](t, f.admin, http.MethodDelete, f.host.URL+"/api/documents/"+id, nil, f.key, http.StatusNoContent)
	}
	prepare := map[string]func(t *testing.T, id string){
		"changes and removes a grant": func(t *testing.T, id string) {
			grants := authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodGet, f.host.URL+"/api/documents/"+id+"/permissions", nil, f.key, http.StatusOK)
			grants = append(grants, domain.DocumentPermission{SubjectType: "user", SubjectID: memberUser.ID, Role: "editor"})
			authRequest[any](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+id+"/permissions", map[string]any{"permissions": grants}, f.key, http.StatusOK)
		},
		"restores the deleted document":             deleteDocument,
		"reads the history of the deleted document": deleteDocument,
	}
	const all = reads | readsDeleted | comments | edits | imports | manages
	callers := []struct {
		name          string
		caller        linkEditor
		user          domain.User
		may           int
		team, subject string
		subjectID     string
		role          string
	}{
		{"an admin outside the team", outside, outsideUser, 0, f.private, "", "", ""},
		{"the key of an admin outside the team", keyOf(outside, true), outsideUser, 0, f.private, "", "", ""},
		{"an admin outside the team with a grant to read", outside, outsideUser, reads | readsDeleted, f.private, "user", outsideUser.ID, "viewer"},
		{"the key of an admin outside the team with a grant to read", keyOf(outside, true), outsideUser, reads | readsDeleted, f.private, "user", outsideUser.ID, "viewer"},
		{"a member with a grant for an archived team", former, formerUser, reads, f.public, "team", archived, "editor"},
		{"the key of a member with a grant for an archived team", keyOf(former, false), formerUser, reads, f.public, "team", archived, "editor"},
		{"an admin outside the team with a grant to edit", outside, outsideUser, all &^ manages, f.private, "user", outsideUser.ID, "editor"},
		{"an admin in the team", inside, insideUser, all, f.private, "", "", ""},
		{"the key of an admin in the team", keyOf(inside, true), insideUser, all, f.private, "", "", ""},
		{"an admin and an open team", outside, outsideUser, all, f.public, "", "", ""},
	}
	// The editor's connection takes a session, a tool takes a key.
	skipped := func(door string, caller linkEditor) bool {
		return door == "edits in the editor" && caller.token != "" || strings.HasSuffix(door, " with a tool") && caller.token == ""
	}
	ids := make([][]string, len(callers))
	for index, test := range callers {
		ids[index] = make([]string, len(doors))
		for number, door := range doors {
			if !skipped(door.name, test.caller) {
				ids[index][number] = create(t, test.team, test.subject, test.subjectID, test.role)
				if before := prepare[door.name]; before != nil {
					before(t, ids[index][number])
				}
			}
		}
	}
	authRequest[any](t, f.admin, http.MethodDelete, teams+"/"+archived, nil, "", http.StatusNoContent)
	for index, test := range callers {
		for number, door := range doors {
			if skipped(door.name, test.caller) {
				continue
			}
			t.Run(test.name+"/"+door.name, func(t *testing.T) {
				id := ids[index][number]
				stored := func() (int, string) { return own(admin, id, "")(http.MethodGet, nil) }
				_, before := stored()
				status, body := door.open(t, test.caller, test.user, id)
				if test.may&door.needs != 0 {
					if status < 200 || status > 299 {
						t.Errorf("answers %d: %.200s", status, body)
					}
					return
				}
				if door.needs == readsDeletedHistory {
					if status != http.StatusForbidden {
						t.Errorf("deleted history returned %d, want 403", status)
					}
				} else if door.needs == imports && test.user.ID == formerUser.ID && test.caller.token != "" {
					// Admin-only routes reject a member's key at authentication.
					if status != http.StatusUnauthorized || !strings.Contains(body, "AUTHENTICATION_ERROR") {
						t.Errorf("import with a non-admin key: %d %.200s", status, body)
					}
				} else if status != http.StatusForbidden && status != http.StatusNotFound {
					t.Errorf("answers %d, want a refusal: %.200s", status, body)
				}
				// A tool may suggest other documents or name a read-only target.
				// Check each title with this caller's own credential.
				for other, title := range titles {
					if strings.Contains(body, title) {
						code, raw := own(test.caller, other, "")(http.MethodGet, nil)
						var visible domain.Document
						if code != http.StatusOK || json.Unmarshal([]byte(raw), &visible) != nil || !strings.Contains(body, visible.Title) || visible.ID != other {
							t.Errorf("refusal names %q, GET %s returned %d", title, other, code)
						}
					}
				}
				if strings.Contains(body, "of the team") || strings.Contains(body, "First text") {
					t.Errorf("the refusal shows the document: %.200s", body)
				}
				if _, after := stored(); door.needs != readsDeleted && after != before {
					t.Errorf("the refused request changed the document: %.300s, was %.300s", after, before)
				}
			})
		}
	}
	t.Run("live references for related reads", func(t *testing.T) {
		base := f.host.URL + "/api/documents"
		first := authRequest[domain.Document](t, f.admin, http.MethodPost, base, map[string]any{"title": "Before rename", "teamIds": []string{f.public}}, f.key, http.StatusCreated)
		current := authRequest[domain.Document](t, f.admin, http.MethodPatch, base+"/"+first.ID, map[string]any{"title": "After rename"}, f.key, http.StatusOK)
		if !slices.Contains(current.PreviousSlugIDs, first.SlugID) {
			t.Fatal("missing previous slug")
		}
		private := create(t, f.private, "", "", "")
		check := func(ref string, want int) {
			t.Helper()
			for _, suffix := range []string{"/history", "/comments", "/access", "/permissions", "/subscribers"} {
				if status, _ := own(outside, ref, suffix)(http.MethodGet, nil); status != want {
					t.Errorf("GET %s%s returned %d, want %d", ref, suffix, status, want)
				}
			}
		}
		check(first.ID, http.StatusOK)
		check(current.SlugID, http.StatusOK)
		check(first.SlugID, http.StatusForbidden)
		check(private, http.StatusForbidden)
		list := func(live bool) {
			t.Helper()
			status, body := outside.send(t, http.MethodGet, "/api/documents", nil)
			if status != http.StatusOK || strings.Contains(body, first.ID) != live || strings.Contains(body, private) {
				t.Errorf("list returned %d, public listed %t, private listed %t", status, strings.Contains(body, first.ID), strings.Contains(body, private))
			}
		}
		list(true)
		deleteDocument(t, first.ID)
		check(first.ID, http.StatusForbidden)
		list(false)
	})
	// Whoever deleted a document brings it back only while they have access.
	t.Run("an admin who deleted the document and left the team", func(t *testing.T) {
		leaving, user := join("Leaving admin", "admin", f.public, f.private)
		id := create(t, f.private, "", "", "")
		if status, body := own(leaving, id, "")(http.MethodDelete, nil); status != http.StatusNoContent {
			t.Fatalf("deletes: %d %.200s", status, body)
		}
		if err := f.peers.stores[0].SetTeamMembership(t.Context(), f.data.Workspace.ID, f.private, user.ID, "member", false); err != nil {
			t.Fatal(err)
		}
		if status, body := own(leaving, id, "")(http.MethodGet, nil); status != http.StatusNotFound {
			t.Errorf("reads: %d %.200s", status, body)
		}
		if status, body := own(leaving, id, "/restore")(http.MethodPost, nil); status != http.StatusForbidden || strings.Contains(body, titles[id]) || strings.Contains(body, "of the team") {
			t.Errorf("restores: %d %.200s", status, body)
		}
		entry := ""
		for _, item := range f.bootstrap(t).Trash {
			if item.ResourceID == id {
				entry = item.ID
				break
			}
		}
		if entry == "" {
			t.Fatal("missing deleted document")
		}
		if status, body := leaving.send(t, http.MethodDelete, "/api/trash/"+entry, nil); status != http.StatusForbidden {
			t.Errorf("permanently deletes: %d %.200s", status, body)
		}
		if status, body := own(inside, id, "/restore")(http.MethodPost, nil); status != http.StatusOK {
			t.Errorf("an admin in the team does not restore: %d %.200s", status, body)
		}
	})
	t.Run("workspace grants with a selected team key", func(t *testing.T) {
		_, member := join("Project member", "member", f.public, f.private)
		paged := func(ctx context.Context, workspace, userID string) (domain.Bootstrap, error) {
			data, err := f.repository.PagedWorkspaceMetadata(ctx, workspace, userID)
			// Model older rows without a creator grant.
			outside := domain.DocumentPermission{SubjectType: "team", SubjectID: f.private, Role: "editor"}
			inside := domain.DocumentPermission{SubjectType: "team", SubjectID: f.public, Role: "commenter"}
			data.Documents = []domain.Document{
				{ID: "outside", Title: "Shared", Creator: memberUser, Permissions: []domain.DocumentPermission{outside}},
				{ID: "owned", Title: "Created", Creator: member, Permissions: []domain.DocumentPermission{outside}},
				{ID: "mixed", Permissions: []domain.DocumentPermission{outside, inside}},
				{ID: "legacy"},
			}
			return data, err
		}
		check := func(user domain.User, scopes []string, roles map[string]string) {
			t.Helper()
			key := domain.APIKey{CreatorID: user.ID, Scopes: scopes, TeamRestriction: "selected", TeamIDs: []string{f.public}}
			actor := mcpActor{WorkspaceKey: f.key, User: user, APIKey: key}
			ctx := workspaceFixtureContext(t.Context())
			if err := f.service.ensureCurrentWorkspace(ctx, actor.WorkspaceKey); err != nil {
				t.Fatal(err)
			}
			view, err := f.service.mcpWorkspaceDataFrom(ctx, actor, paged)
			if err != nil {
				t.Fatal(err)
			}
			for id, want := range roles {
				doc, err := documentByID(&view, id)
				if err != nil || doc.ProjectedRole != want {
					t.Fatalf("%s: expected projected role %q, got %+v (%v)", id, want, doc, err)
				}
				if want == "owner" {
					result, err := f.service.saveMCPDocument(ctx, actor, view, map[string]any{"id": id, "title": doc.Title})
					receipt, _ := result.(map[string]any)
					if err != nil || receipt["unchanged"] != true {
						t.Errorf("%s: expected unchanged receipt, err %v", id, err)
					}
				}
			}
		}
		check(member, []string{"read"}, map[string]string{"outside": "none", "mixed": "commenter", "legacy": "viewer"})
		check(member, []string{"read", "write"}, map[string]string{"owned": "owner"})
		check(insideUser, []string{"read", "write"}, map[string]string{"outside": "owner"})
	})
	// A key for one team keeps reading and changing a document of that team
	// that also belongs to a project of another team.
	t.Run("the key of an admin for one of the teams", func(t *testing.T) {
		project := f.project(t, "Project of another team", authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Other", "key": "OTH"}, "", http.StatusCreated).ID)
		id := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Two teams", "teamIds": []string{f.public}, "projectIds": []string{project}}, f.key, http.StatusCreated).ID
		key := linkEditor{f, http.DefaultClient, scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})}
		workspace := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Already saved", "content": "Same"}, f.key, http.StatusCreated)
		save := func(title string) (int, string) {
			return key.tool(t, "save_document", map[string]any{"id": workspace.ID, "title": title})
		}
		if status, body := save(workspace.Title); status != http.StatusOK || !strings.Contains(body, "unchanged") {
			t.Errorf("unchanged workspace document returned %d without a receipt", status)
		}
		if status, _ := save("New title"); status != http.StatusForbidden {
			t.Errorf("workspace document edit returned %d", status)
		}
		for _, path := range []string{"", "/history", "/comments", "/permissions", "/access", "/subscribers"} {
			if status, body := own(key, id, path)(http.MethodGet, nil); status != http.StatusOK {
				t.Errorf("GET %s: %d %.200s", path, status, body)
			}
		}
		if _, body := own(key, id, "/access")(http.MethodGet, nil); !strings.Contains(body, `"viewerRole":"owner"`) {
			t.Errorf("the access names another role: %.200s", body)
		}
		if status, body := key.send(t, http.MethodGet, "/api/documents", nil); status != http.StatusOK || !strings.Contains(body, id) {
			t.Errorf("the list has no such document: %d %.200s", status, body)
		}
		if status, body := own(key, id, "")(http.MethodPatch, map[string]any{"title": "Changed"}); status != http.StatusOK {
			t.Errorf("does not edit: %d %.200s", status, body)
		}
		if status, body := own(key, id, "/comments")(http.MethodPost, map[string]any{"body": "Comment"}); status != http.StatusCreated {
			t.Errorf("does not comment: %d %.200s", status, body)
		}
		if status, body := key.attach(t, "/api/documents/"+id+"/attachments"); status != http.StatusCreated {
			t.Errorf("does not attach a file: %d %.200s", status, body)
		}
		if status, body := own(key, id, "/access")(http.MethodPatch, map[string]any{"grants": []map[string]string{{"subjectType": "user", "subjectId": insideUser.ID, "role": "editor"}}}); status != http.StatusOK {
			t.Errorf("does not share: %d %.200s", status, body)
		}
		for _, title := range []string{"Changed again", "Changed again"} {
			if status, body := key.tool(t, "save_document", map[string]any{"id": id, "title": title}); status != http.StatusOK {
				t.Errorf("does not save with the tool: %.200s", body)
			}
		}
		if status, body := key.tool(t, "save_attachment", map[string]any{"document": id, "url": "https://example.test/link"}); status != http.StatusOK {
			t.Errorf("does not attach a link with the tool: %.200s", body)
		}
	})
}

// The editor's checkpoint asks for the same role as a save.
func TestDocumentCheckpointAsksForPresentRole(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	f := newCheckpointHTTPFixture(t)
	team := authRequest[domain.Team](t, f.owner, http.MethodPost, f.address+"/api/workspaces/"+f.db.key+"/teams", map[string]any{"name": "Private", "key": "PRV", "private": true}, "", http.StatusCreated).ID
	open := authRequest[domain.Team](t, f.owner, http.MethodPost, f.address+"/api/workspaces/"+f.db.key+"/teams", map[string]any{"name": "Open", "key": "OPN"}, "", http.StatusCreated).ID
	outside, outsideUser := f.db.join(t, f.address, f.owner, "Admin outside", "admin", open)
	inside, _ := f.db.join(t, f.address, f.owner, "Admin inside", "admin", open, team)
	for _, test := range []struct {
		name, role string
		client     *http.Client
		saves      bool
	}{
		{"an admin outside the team", "", outside, false},
		{"an admin outside the team with a grant to read", "viewer", outside, false},
		{"an admin outside the team with a grant to edit", "editor", outside, true},
		{"an admin in the team", "", inside, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			// A teamless document starts with a workspace editor grant.
			document := authRequest[domain.Document](t, f.owner, http.MethodPost, f.address+"/api/documents", map[string]any{
				"title": "Title of the team", "teamIds": []string{team},
				"content": checkpointHTTPBase, "contentData": checkpointHTTPRich(checkpointHTTPBase), "contentState": f.state,
			}, f.db.key, http.StatusCreated)
			if test.role != "" {
				authRequest[any](t, f.owner, http.MethodPut, f.path(document.ID)+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": outsideUser.ID, "role": test.role}}}, f.db.key, http.StatusOK)
			}
			document = authRequest[domain.Document](t, f.owner, http.MethodGet, f.path(document.ID), nil, f.db.key, http.StatusOK)
			if test.saves {
				f.patch(t, test.client, document, f.first, http.StatusAccepted)
				return
			}
			raw, err := json.Marshal(documentInput{ExpectedVersion: &document.Version, ExpectedContentVersion: &document.ContentVersion, SnapshotDelta: &f.first})
			if err != nil {
				t.Fatal(err)
			}
			r, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, f.path(document.ID)+"/checkpoint", bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("X-Workspace-Key", f.db.key)
			r.Header.Set("Content-Type", "application/json")
			response, err := test.client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusNotFound {
				t.Errorf("answers %d, want a refusal", response.StatusCode)
			}
			if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, document.ID); err != nil || head.Receipt != "" {
				t.Errorf("a refused checkpoint is stored: %+v, %v", head, err)
			}
		})
	}
}

// Group statements by source and caller without recording SQL or arguments.
type requestStatementCounts struct {
	mu    sync.Mutex
	total int64
	sites map[string]int
}

func (c *requestStatementCounts) observe(string) {
	var pcs [24]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	var sites []string
	for {
		frame, more := frames.Next()
		file := filepath.Base(frame.File)
		if strings.HasPrefix(frame.Function, "flow/api/") && file != "database.go" && file != "statement_observer.go" {
			sites = append(sites, fmt.Sprintf("%s:%d", file, frame.Line))
		}
		if !more || len(sites) == 2 {
			break
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sites == nil {
		c.sites = make(map[string]int)
	}
	c.total++
	c.sites[strings.Join(sites, "<-")]++
}

func (c *requestStatementCounts) snapshot() (int64, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total, fmt.Sprint(c.sites)
}

// The role costs no statement: the rows it needs come with the document.
func TestDocumentRequestsStatementCount(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	handler := newTestHandler(t, f.peers.servers[0])
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path, contentType, body string) (int64, string, *httptest.ResponseRecorder) {
		var statements requestStatementCounts
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r = r.WithContext(store.WithSQLStatementObserver(t.Context(), statements.observe))
		r.Header.Set("X-Workspace-Key", f.key)
		r.Header.Set("Content-Type", contentType)
		for _, cookie := range f.admin.Jar.Cookies(origin) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		n, sites := statements.snapshot()
		return n, sites, w
	}
	form := "--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"note.txt\"\r\nContent-Type: text/plain\r\n\r\nnote\r\n--b--\r\n"
	counts := map[string][]int64{}
	peak := map[string]string{}
	for range 3 {
		id := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Counted", "content": "Text", "teamIds": []string{f.private}}, f.key, http.StatusCreated).ID
		path := "/api/documents/" + id
		for _, step := range []struct{ name, method, path, contentType, body string }{
			{"read", http.MethodGet, path, "application/json", ""},
			{"save", http.MethodPatch, path, "application/json", `{"title":"Changed"}`},
			{"share", http.MethodPut, path + "/permissions", "application/json", `{"permissions":[]}`},
			{"comment", http.MethodPost, path + "/comments", "application/json", `{"body":"Comment"}`},
			{"attach", http.MethodPost, path + "/attachments", "multipart/form-data; boundary=b", form},
			{"delete", http.MethodDelete, path, "application/json", ""},
			{"read deleted", http.MethodGet, path, "application/json", ""},
			{"restore", http.MethodPost, path + "/restore", "application/json", ""},
		} {
			count, sites, w := send(step.method, step.path, step.contentType, step.body)
			if w.Code < 200 || w.Code > 299 {
				t.Fatalf("%s: %d %.200s", step.name, w.Code, w.Body)
			}
			if prior := counts[step.name]; len(prior) == 0 || count > slices.Max(prior) {
				peak[step.name] = sites
			}
			counts[step.name] = append(counts[step.name], count)
		}
	}
	t.Logf("statements: %v", counts)
	for name, sites := range peak {
		t.Logf("%s peak SQL sites %s", name, sites)
	}
	if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "sqlite" {
		return // The other databases send other numbers.
	}
	// Restoring also resumes the document's parked edit receipts.
	for name, limit := range map[string]int64{"read": 12, "save": 41, "share": 78, "comment": 35, "attach": 26, "delete": 47, "read deleted": 11, "restore": 84} {
		if count := slices.Max(counts[name]); count > limit {
			t.Errorf("%s: %d statements, at most %d", name, count, limit)
		}
	}
}
