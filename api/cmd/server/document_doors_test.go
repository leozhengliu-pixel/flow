package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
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

// Every request that changes, shares or shows a document asks for the same
// role: a grant to read opens the document to an admin outside its team as it
// does to a member, and an archived team gives nothing.
func TestDocumentRequestsAskForPresentRole(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	const (
		reads = 1 << iota
		readsDeleted
		comments
		edits
		imports
		manages
	)
	join := func(name, role string, teams ...string) (linkEditor, domain.User) {
		client, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, name, idgen.New("requests-")+"@example.test", role, teams...)
		return linkEditor{f, client, ""}, user
	}
	keyOf := func(caller linkEditor) linkEditor {
		secret := authRequest[struct{ Secret string }](t, caller.client, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Key", "scopes": []string{"read", "write", "admin"}}, f.key, http.StatusCreated).Secret
		return linkEditor{f, http.DefaultClient, secret}
	}
	outside, outsideUser := join("Admin outside", "admin", f.public)
	inside, insideUser := join("Admin inside", "admin", f.public, f.private)
	former, formerUser := join("Archived member", "member", f.public)
	admin := linkEditor{f, f.admin, ""}

	teams := f.host.URL + "/api/workspaces/" + f.key + "/teams"
	archived := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Archived", "key": "ARC", "private": true}, "", http.StatusCreated).ID
	if err := f.peers.stores[0].SetTeamMembership(t.Context(), f.data.Workspace.ID, archived, formerUser.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	create := func(t *testing.T, team, subject, subjectID, role string) string {
		t.Helper()
		id := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Title of the team", "content": "First text", "teamIds": []string{team}}, f.key, http.StatusCreated).ID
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
		{"reads the history of the deleted document", readsDeleted, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			own(admin, id, "")(http.MethodDelete, nil)
			return own(caller, id, "/history")(http.MethodGet, nil)
		}},
		{"reads the document", reads, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return own(caller, id, "")(http.MethodGet, nil)
		}},
		{"publishes a draft", edits, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			status, body := own(caller, id, "/drafts")(http.MethodPost, map[string]any{"content": "Changed text"})
			var draft domain.DocumentContentDraft
			if status != http.StatusCreated || json.Unmarshal([]byte(body), &draft) != nil {
				return status, body
			}
			return own(caller, id, "/drafts/"+draft.ID+"/publish")(http.MethodPost, nil)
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
		{"replaces the grants", manages, func(t *testing.T, caller linkEditor, user domain.User, id string) (int, string) {
			return own(caller, id, "/permissions")(http.MethodPut, map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": "editor"}}})
		}},
		{"changes the access", manages, func(t *testing.T, caller linkEditor, user domain.User, id string) (int, string) {
			return own(caller, id, "/access")(http.MethodPatch, map[string]any{"grants": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": "editor"}}})
		}},
		{"deletes the document", manages, func(t *testing.T, caller linkEditor, _ domain.User, id string) (int, string) {
			return own(caller, id, "")(http.MethodDelete, nil)
		}},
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
		{"the key of an admin outside the team", keyOf(outside), outsideUser, 0, f.private, "", "", ""},
		{"an admin outside the team with a grant to read", outside, outsideUser, reads | readsDeleted, f.private, "user", outsideUser.ID, "viewer"},
		{"the key of an admin outside the team with a grant to read", keyOf(outside), outsideUser, reads | readsDeleted, f.private, "user", outsideUser.ID, "viewer"},
		{"a member with a grant for an archived team", former, formerUser, reads, f.public, "team", archived, "editor"},
		{"the key of a member with a grant for an archived team", keyOf(former), formerUser, reads, f.public, "team", archived, "editor"},
		{"an admin outside the team with a grant to edit", outside, outsideUser, all &^ manages, f.private, "user", outsideUser.ID, "editor"},
		{"an admin in the team", inside, insideUser, all, f.private, "", "", ""},
		{"an admin and an open team", outside, outsideUser, all, f.public, "", "", ""},
	}
	ids := make([][]string, len(callers))
	for index, test := range callers {
		for range doors {
			ids[index] = append(ids[index], create(t, test.team, test.subject, test.subjectID, test.role))
		}
	}
	authRequest[any](t, f.admin, http.MethodDelete, teams+"/"+archived, nil, "", http.StatusNoContent)
	for index, test := range callers {
		for number, door := range doors {
			if door.name == "edits in the editor" && test.caller.token != "" {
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
				if status != http.StatusForbidden && status != http.StatusNotFound {
					t.Errorf("answers %d, want a refusal: %.200s", status, body)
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
		if status, body := own(leaving, id, "/restore")(http.MethodPost, nil); status != http.StatusForbidden || strings.Contains(body, "of the team") {
			t.Errorf("restores: %d %.200s", status, body)
		}
		if status, body := own(inside, id, "/restore")(http.MethodPost, nil); status != http.StatusOK {
			t.Errorf("an admin in the team does not restore: %d %.200s", status, body)
		}
	})
	// A key for one team keeps reading a document of that team that also
	// belongs to a project of another team.
	t.Run("the key of an admin for one of the teams", func(t *testing.T) {
		project := f.project(t, "Project of another team", authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Other", "key": "OTH"}, "", http.StatusCreated).ID)
		id := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Two teams", "teamIds": []string{f.public}, "projectIds": []string{project}}, f.key, http.StatusCreated).ID
		key := linkEditor{f, http.DefaultClient, scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public})}
		for _, path := range []string{"", "/history", "/comments", "/permissions", "/access", "/subscribers"} {
			if status, body := own(key, id, path)(http.MethodGet, nil); status != http.StatusOK {
				t.Errorf("GET %s: %d %.200s", path, status, body)
			}
		}
		if status, body := key.send(t, http.MethodGet, "/api/documents", nil); status != http.StatusOK || !strings.Contains(body, id) {
			t.Errorf("the list has no such document: %d %.200s", status, body)
		}
		if status, body := own(key, id, "")(http.MethodPatch, map[string]any{"title": "Changed"}); status != http.StatusOK {
			t.Errorf("does not edit: %d %.200s", status, body)
		}
	})
}

// The role costs no statement: the rows it needs come with the document.
func TestDocumentRequestsStatementCount(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	handler := newTestHandler(t, f.peers.servers[0])
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path, contentType, body string) (int64, *httptest.ResponseRecorder) {
		var statements atomic.Int64
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r = r.WithContext(store.WithSQLStatementObserver(t.Context(), func(string) { statements.Add(1) }))
		r.Header.Set("X-Workspace-Key", f.key)
		r.Header.Set("Content-Type", contentType)
		for _, cookie := range f.admin.Jar.Cookies(origin) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return statements.Load(), w
	}
	form := "--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"note.txt\"\r\nContent-Type: text/plain\r\n\r\nnote\r\n--b--\r\n"
	counts := map[string][]int64{}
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
			count, w := send(step.method, step.path, step.contentType, step.body)
			if w.Code < 200 || w.Code > 299 {
				t.Fatalf("%s: %d %.200s", step.name, w.Code, w.Body)
			}
			counts[step.name] = append(counts[step.name], count)
		}
	}
	t.Logf("MEASURED %v", counts)
}
