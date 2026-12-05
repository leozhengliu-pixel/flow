package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

func TestDocumentPointAuthorizationRechecksAPIKey(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "on")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := newCheckpointHTTPFixture(t)
	doc := f.create(t, "Point authorization retry")
	service := &server{store: f.db.repo}
	for _, change := range []string{"usage", "scope", "revocation"} {
		t.Run(change, func(t *testing.T) {
			created := authRequest[struct {
				Secret string `json:"secret"`
			}](t, f.owner, http.MethodPost, f.address+"/api/api-keys", map[string]any{
				"name": "Point read " + change, "scopes": []string{"read", "write"},
			}, f.db.key, http.StatusCreated)
			path := "/api/documents/" + doc.ID + "/access"
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, path, strings.NewReader(`{"level":"workspace"}`))
			r.Header.Set("X-Workspace-Key", f.db.key)
			r.Header.Set("Authorization", "Bearer "+created.Secret)
			viewer, key, workspace, err := service.apiKeyForRequest(r)
			if err != nil || workspace != f.db.key || key == nil {
				t.Fatalf("authenticate fixture key for document: %s, %v", workspace, err)
			}
			// As in an internal tool call, the route receives the authenticated
			// key in context without the original Authorization header.
			r.Header.Del("Authorization")
			ctx := context.WithValue(r.Context(), apiKeyContextKey{}, *key)
			checks := 0
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				if !strings.Contains(query, "FROM workspace_states CROSS JOIN record_journal_mode") {
					return
				}
				checks++
				if checks != 2 {
					return
				}
				err := service.store.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "api_key.updated", key.ID, nil, func(data *domain.Bootstrap) error {
					i := slices.IndexFunc(data.APIKeys, func(candidate domain.APIKey) bool { return candidate.ID == key.ID })
					if i < 0 {
						return store.ErrAuthForbidden
					}
					switch change {
					case "usage":
						data.APIKeys[i].LastUsedAt = new(time.Now().UTC())
					case "scope":
						data.APIKeys[i].Scopes = []string{"read"}
					case "revocation":
						data.APIKeys[i].RevokedAt = new(time.Now().UTC())
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			})
			r, closeReads := beginRequestResourceReads(r.WithContext(ctx))
			defer closeReads()
			data, err, handled := service.documentAuthorizationMetadata(r, workspace, viewer.ID, false)
			if !handled {
				t.Fatalf("point authorization did not handle request: %v", err)
			}
			if change == "usage" {
				// One attempt reads the snapshot and then checks live authority.
				if checks != 2 {
					t.Fatalf("usage update: got %d authority reads, want 2: %v", checks, err)
				}
				if err != nil || len(data.Documents) != 1 || data.Documents[0].ID != doc.ID {
					t.Fatalf("unchanged scope failed point authorization: %v", err)
				}
				return
			}
			if checks < 3 {
				t.Fatalf("point authorization did not retry: checks=%d, error=%v", checks, err)
			}
			if !errors.Is(err, store.ErrAuthForbidden) || errors.Is(err, store.ErrResourceAccessChanged) || len(data.Documents) != 0 {
				t.Fatalf("changed key did not deny point authorization: %v", err)
			}
		})
	}
}

func TestScaleDocumentPageLastEditor(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "on")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := newCheckpointHTTPFixture(t)
	owner, member := f.db.users[0], f.db.users[1]
	doc := f.create(t, "Editor attribution")
	assertEditor := func(saved domain.Document, actor domain.User) {
		t.Helper()
		if saved.UpdatedBy == nil || saved.UpdatedBy.ID != actor.ID || saved.UpdatedBy.Name != actor.Name || saved.UpdatedAt.IsZero() {
			t.Fatalf("document %s has editor %+v at %s, want %s", saved.ID, saved.UpdatedBy, saved.UpdatedAt, actor.ID)
		}
	}
	assertEditor(doc, owner)
	doc = f.grant(t, doc, "editor")
	path := f.path(doc.ID)
	patch := func(client *http.Client, icon string) domain.Document {
		t.Helper()
		return authRequest[domain.Document](t, client, http.MethodPatch, path, map[string]string{"icon": icon}, f.db.key, http.StatusOK)
	}
	memberEdit := patch(f.viewer, "heart")
	assertEditor(memberEdit, member)
	doc = patch(f.owner, "rocket")
	assertEditor(doc, owner)
	noop := patch(f.viewer, "rocket")
	assertEditor(noop, owner)
	if !noop.UpdatedAt.Equal(doc.UpdatedAt) {
		t.Fatal("no-op advanced the edit time")
	}
	f.patch(t, f.owner, doc, f.first, http.StatusAccepted)
	doc = authRequest[domain.Document](t, f.owner, http.MethodGet, path, nil, f.db.key, http.StatusOK)
	assertEditor(doc, owner)
	f.patch(t, f.viewer, doc, f.second, http.StatusAccepted)
	pending := authRequest[domain.Document](t, f.viewer, http.MethodGet, path+"?history=summary&checkpoint=latest", nil, f.db.key, http.StatusOK)
	assertEditor(pending, member)
	folded := authRequest[domain.Document](t, f.owner, http.MethodGet, path, nil, f.db.key, http.StatusOK)
	assertEditor(folded, member)
	if folded.Content != checkpointHTTPBase+" first second" || !folded.UpdatedAt.Equal(pending.UpdatedAt) {
		t.Fatal("fold changed the accepted snapshot or edit time")
	}
	list := authRequest[[]domain.Document](t, f.owner, http.MethodGet, f.address+"/api/documents", nil, f.db.key, http.StatusOK)
	index := slices.IndexFunc(list, func(item domain.Document) bool { return item.ID == doc.ID })
	if index < 0 {
		t.Fatal("document missing from list")
	}
	assertEditor(list[index], member)
	service := &server{store: f.db.repo, realtime: newRealtimeHub()}
	r := httptest.NewRequest(http.MethodGet, "/api/realtime/events?workspace="+f.db.key, nil)
	r = r.WithContext(context.WithValue(r.Context(), authUserContextKey{}, owner))
	event, visible, err := service.pagedRealtimeEvent(r, domain.RealtimeEvent{ID: "last-editor-checkpoint", Type: "document.updated", AggregateID: doc.ID, ActorID: member.ID})
	if err != nil || !visible {
		t.Fatalf("collaborative save event visible=%v: %v", visible, err)
	}
	var payload struct{ Entity domain.Document }
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	assertEditor(payload.Entity, member)
	actor := mcpActor{User: owner, WorkspaceKey: f.db.key}
	result, err := service.runFlowTool(t.Context(), actor, "save_document", map[string]any{"id": doc.ID, "title": "Renamed from MCP"})
	if err != nil {
		t.Fatal(err)
	}
	var receipt domain.Document
	if err := jsonClone(result, &receipt); err != nil {
		t.Fatal(err)
	}
	assertEditor(receipt, owner)
	if len(folded.Revisions) < 2 {
		t.Fatal("collaborative edit did not retain the original version")
	}
	restored := authRequest[domain.Document](t, f.viewer, http.MethodPost, path+"/restore/"+folded.Revisions[1].ID, nil, f.db.key, http.StatusOK)
	assertEditor(restored, member)
	authRequest[any](t, f.owner, http.MethodDelete, path, nil, f.db.key, http.StatusNoContent)
	assertEditor(authRequest[domain.Document](t, f.owner, http.MethodPost, path+"/restore", nil, f.db.key, http.StatusOK), owner)
}

func TestScaleDocumentShareMatrix(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	for _, mode := range []string{"legacy", "bounded"} {
		t.Run(mode, func(t *testing.T) {
			for _, repo := range scaleServerTestStores(t) {
				f, tokens := templateReachSetup(t, repo)
				workspace := f.data.Workspace.URLKey
				reader := repo
				if mode == "bounded" {
					reader = f.probe
				}
				service := &server{store: reader, uploadPath: t.TempDir(), realtime: newRealtimeHub(), documentTeamRestrictions: true}
				handler := newTestHandler(t, service)
				users := map[string]domain.User{}
				for _, principal := range f.principals {
					users[principal.name] = principal.user
				}
				outsideEmail := workspace + "-outside@example.test"
				const outsidePassword = "document-share-test-password"
				outside, verification, err := repo.Register(t.Context(), "Outside user", outsideEmail, outsidePassword)
				if err != nil {
					t.Fatal(err)
				}
				f.resources.users = append(f.resources.users, outside)
				if err := repo.VerifyEmail(t.Context(), verification); err != nil {
					t.Fatal(err)
				}
				_, tokens["outside-workspace"], err = repo.Login(t.Context(), outsideEmail, outsidePassword)
				if err != nil {
					t.Fatal(err)
				}
				const owner, admin, member, guest, outsider = "admin-private-outsider", "admin", "member-private-outsider", "guest-explicit", "sub-team-inheritance"
				keys := map[string]string{}
				call := func(principal, method, path string, input any) *httptest.ResponseRecorder {
					t.Helper()
					var body []byte
					if input != nil {
						body, _ = json.Marshal(input)
					}
					r := httptest.NewRequest(method, path, bytes.NewReader(body))
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("X-Workspace-Key", workspace)
					if key := keys[principal]; key != "" {
						r.Header.Set("Authorization", "Bearer "+key)
					} else if token := tokens[principal]; token != "" {
						r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
					}
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					return w
				}
				decode := func(w *httptest.ResponseRecorder, status int, out any) {
					t.Helper()
					if w.Code != status {
						t.Fatalf("status %d, want %d: %.240s", w.Code, status, w.Body.String())
					}
					if out != nil && json.Unmarshal(w.Body.Bytes(), out) != nil {
						t.Fatal("could not decode response")
					}
				}
				for _, spec := range []struct {
					name, restriction string
					scopes, teams     []string
				}{
					{"all", "all", []string{"read", "write"}, nil},
					{"read-only", "all", []string{"read"}, nil},
					{"selected", "selected", []string{"read", "write"}, []string{f.public}},
				} {
					var key struct{ Secret string }
					decode(call(owner, http.MethodPost, "/api/api-keys", map[string]any{"name": spec.name, "scopes": spec.scopes, "teamRestriction": spec.restriction, "teamIds": spec.teams}), http.StatusCreated, &key)
					if key.Secret == "" {
						t.Fatal("API key was not created")
					}
					keys[spec.name] = key.Secret
				}
				create := func(principal, title string, teams ...string) domain.Document {
					t.Helper()
					var doc domain.Document
					decode(call(principal, http.MethodPost, "/api/documents", map[string]any{"title": title, "teamIds": teams}), http.StatusCreated, &doc)
					return doc
				}
				doc := create(owner, "Share matrix")
				path := "/api/documents/" + doc.ID
				input := publicapi.DocumentAccessUpdateInput{Level: new("restricted"), Grants: []publicapi.DocumentAccessGrantInput{
					{SubjectType: "user", SubjectID: users[member].ID, Role: "editor"},
					{SubjectType: "user", SubjectID: users[guest].ID, Role: "viewer"},
				}}
				var state publicapi.DocumentAccess
				decode(call(owner, http.MethodPatch, path+"/access", input), http.StatusOK, &state)
				if state.Level != "restricted" || state.Role != "" || !state.CanManage || !state.CanRestrict || state.Path != "/"+workspace+"/document/"+doc.SlugID || len(state.Permissions) != 3 {
					t.Fatalf("unexpected share state: %+v", state)
				}
				invalid := publicapi.DocumentAccessUpdateInput{Level: new("workspace"), Grants: []publicapi.DocumentAccessGrantInput{{SubjectType: "user", SubjectID: outside.ID, Role: "viewer"}}}
				decode(call(owner, http.MethodPatch, path+"/access", invalid), http.StatusBadRequest, nil)
				var afterDenied publicapi.DocumentAccess
				decode(call(owner, http.MethodGet, path+"/access", nil), http.StatusOK, &afterDenied)
				if afterDenied.Level != state.Level || !slices.Equal(afterDenied.Permissions, state.Permissions) {
					t.Fatal("an invalid grant changed general access or other grants")
				}
				for _, test := range []struct {
					principal, role string
					manage          bool
				}{
					{owner, "owner", true}, {admin, "owner", true}, {member, "editor", false}, {guest, "viewer", false},
					{outsider, "", false}, {"outside-workspace", "", false},
					{"all", "owner", true}, {"read-only", "owner", false}, {"selected", "", false},
				} {
					t.Run(test.principal, func(t *testing.T) {
						read := call(test.principal, http.MethodGet, path+"/access", nil)
						detail := call(test.principal, http.MethodGet, path, nil)
						if (read.Code == http.StatusOK) != (detail.Code == http.StatusOK) || (read.Code == http.StatusOK) != (test.role != "") {
							t.Fatalf("detail returned %d, access returned %d: %.240s", detail.Code, read.Code, read.Body.String())
						}
						if test.role != "" {
							var view publicapi.DocumentAccess
							if err := json.Unmarshal(read.Body.Bytes(), &view); err != nil {
								t.Fatal(err)
							}
							if view.ViewerRole != test.role || view.CanManage != test.manage || view.CanRestrict != test.manage {
								t.Fatalf("unexpected capabilities: %+v", view)
							}
						}
						write := call(test.principal, http.MethodPatch, path+"/access", map[string]string{"level": "restricted"})
						switch {
						case test.manage:
							decode(write, http.StatusOK, nil)
						case test.principal == "read-only":
							decode(write, http.StatusUnauthorized, nil)
						case write.Code != http.StatusForbidden && write.Code != http.StatusNotFound:
							t.Fatalf("share write returned %d: %.240s", write.Code, write.Body.String())
						}
					})
				}
				private := create(admin, "Private team", f.teams["priv"])
				privateAccess := "/api/documents/" + private.ID + "/access"
				decode(call(owner, http.MethodGet, privateAccess, nil), http.StatusForbidden, nil)
				decode(call(member, http.MethodPatch, privateAccess, map[string]string{"level": "workspace"}), http.StatusForbidden, nil)
				decode(call(admin, http.MethodPatch, privateAccess, publicapi.DocumentAccessUpdateInput{Grants: []publicapi.DocumentAccessGrantInput{{SubjectType: "user", SubjectID: users[guest].ID, Role: "viewer"}}}), http.StatusOK, nil)
				state = publicapi.DocumentAccess{}
				decode(call(guest, http.MethodGet, privateAccess, nil), http.StatusOK, &state)
				if state.Level != "team" || len(state.TeamIDs) != 0 || state.CanManage {
					t.Fatalf("unexpected access with a hidden filing team: %+v", state)
				}
				filed := create(owner, "Public team", f.public)
				filedAccess := "/api/documents/" + filed.ID + "/access"
				state = publicapi.DocumentAccess{}
				decode(call("selected", http.MethodPatch, filedAccess, map[string]string{"level": "team", "role": "commenter"}), http.StatusOK, &state)
				if state.Level != "team" || state.Role != "commenter" || state.CanRestrict != store.TeamDocumentRestrictionsAvailable {
					t.Fatalf("unexpected team access: %+v", state)
				}
				decode(call("selected", http.MethodPatch, filedAccess, publicapi.DocumentAccessUpdateInput{Grants: []publicapi.DocumentAccessGrantInput{{SubjectType: "team", SubjectID: f.teams["priv"], Role: "viewer"}}}), http.StatusForbidden, nil)
				decode(call("unauthenticated", http.MethodGet, path+"/access", nil), http.StatusUnauthorized, nil)
				restrict := map[string]string{"level": "restricted"}
				if store.TeamDocumentRestrictionsAvailable {
					decode(call(member, http.MethodGet, filedAccess, nil), http.StatusOK, nil)
					decode(call(owner, http.MethodPatch, filedAccess, restrict), http.StatusOK, nil)
					if got := call(member, http.MethodGet, filedAccess, nil).Code; got != http.StatusForbidden && got != http.StatusNotFound {
						t.Fatalf("filing team retained access to a restricted document: %d", got)
					}
					decode(call("selected", http.MethodGet, filedAccess, nil), http.StatusOK, nil)
				} else {
					decode(call(owner, http.MethodPatch, filedAccess, restrict), http.StatusBadRequest, nil)
				}
				decode(call(owner, http.MethodPatch, path+"/access", publicapi.DocumentAccessUpdateInput{Grants: []publicapi.DocumentAccessGrantInput{{SubjectType: "team", SubjectID: f.public, Role: "commenter"}}}), http.StatusOK, nil)
				decode(call(member, http.MethodGet, path+"/access", nil), http.StatusOK, nil)
				state = publicapi.DocumentAccess{}
				decode(call(owner, http.MethodPatch, path+"/access", map[string]string{"level": "workspace", "role": "viewer"}), http.StatusOK, &state)
				if state.Level != "workspace" || state.Role != "viewer" || len(state.Permissions) != 5 {
					t.Fatalf("workspace access did not preserve direct grants: %+v", state)
				}
				decode(call(outsider, http.MethodGet, path+"/access", nil), http.StatusOK, nil)
				decode(call(owner, http.MethodPatch, path+"/access", restrict), http.StatusOK, nil)

				r := httptest.NewRequest(http.MethodGet, "/api/realtime/events?workspace="+workspace, nil)
				r = r.WithContext(context.WithValue(r.Context(), authUserContextKey{}, users[outsider]))
				event, visible, err := service.pagedRealtimeEvent(r, domain.RealtimeEvent{ID: "document-access-revocation", Type: "document.permissions_updated", AggregateID: doc.ID, ActorID: users[owner].ID, Payload: json.RawMessage(`{"level":"restricted"}`)})
				if err != nil || !visible || event.AggregateID != "" || event.ActorID != "" || len(event.Payload) != 0 {
					t.Fatalf("access change did not produce an anonymous invalidation: visible=%v err=%v", visible, err)
				}
			}
		})
	}
}

func TestScaleDocumentPageTemplates(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	for _, mode := range []string{"legacy", "bounded"} {
		t.Run(mode, func(t *testing.T) {
			for _, repo := range scaleServerTestStores(t) {
				f, tokens := templateReachSetup(t, repo)
				handler := f.host.Config.Handler
				if mode == "bounded" {
					handler = newTestHandler(t, &server{store: f.probe, uploadPath: t.TempDir()})
				}
				workspace := f.data.Workspace.URLKey
				call := func(principal, method, path string, body any, status int) string {
					t.Helper()
					code, raw := templateReachCall(t, handler, workspace, tokens[principal], method, path, body)
					if code != status {
						t.Fatalf("%s %s %s returned %d, want %d: %.240s", principal, method, path, code, status, raw)
					}
					return raw
				}
				member, admin := "member-private-outsider", "admin-private-outsider"
				picker := "/api/document-templates"
				for _, scope := range []struct {
					query string
					count int
				}{{"", 1}, {"?teamId=" + f.public, 2}} {
					raw := call(member, http.MethodGet, picker+scope.query, nil, http.StatusOK)
					var items []publicapi.DocumentTemplateOption
					if err := json.Unmarshal([]byte(raw), &items); err != nil || len(items) != scope.count || strings.Contains(raw, "secret") || strings.Contains(raw, "tsc-doctpl-priv") {
						t.Fatalf("unexpected picker results: %s", raw)
					}
				}
				call(admin, http.MethodGet, picker+"?teamId="+f.teams["priv"], nil, http.StatusForbidden)
				before := call(admin, http.MethodGet, "/api/documents", nil, http.StatusOK)
				call(admin, http.MethodPost, "/api/documents", map[string]any{"templateId": "tsc-doctpl-priv", "teamIds": []string{f.public}}, http.StatusForbidden)
				call(admin, http.MethodPost, "/api/documents", map[string]any{"templateId": "tsc-doctpl-pub", "projectIds": []string{"missing"}}, http.StatusForbidden)
				if after := call(admin, http.MethodGet, "/api/documents", nil, http.StatusOK); before != after {
					t.Fatal("denied create changed the document list")
				}
				var doc domain.Document
				raw := call(member, http.MethodPost, "/api/documents", map[string]string{"templateId": "tsc-doctpl-pub"}, http.StatusCreated)
				if err := json.Unmarshal([]byte(raw), &doc); err != nil || doc.ID == "" || doc.Content != "secret pub" || doc.ContentData != nil || !slices.Equal(doc.TeamIDs, []string{f.public}) {
					t.Fatalf("created document did not carry the Markdown template: %v", err)
				}
				var saved domain.Document
				if err := json.Unmarshal([]byte(call(member, http.MethodGet, "/api/documents/"+doc.ID, nil, http.StatusOK)), &saved); err != nil || saved.Content != doc.Content {
					t.Fatalf("stored document lost its copied body: %v", err)
				}
				body := checkpointHTTPRich("rich template")
				var template domain.DocumentTemplate
				raw = call(admin, http.MethodPost, picker, map[string]any{"name": "Rich template", "content": "rich template", "contentData": body}, http.StatusCreated)
				if err := json.Unmarshal([]byte(raw), &template); err != nil || template.ID == "" {
					t.Fatalf("template creation failed: %v", err)
				}
				doc = domain.Document{}
				raw = call(member, http.MethodPost, "/api/documents", map[string]any{"templateId": template.ID, "teamIds": []string{f.public}}, http.StatusCreated)
				if err := json.Unmarshal([]byte(raw), &doc); err != nil || !jsonEqual(doc.ContentData, body) || doc.Content != "rich template" {
					t.Fatalf("created document lost rich template content: %v", err)
				}
			}
		})
	}
}
