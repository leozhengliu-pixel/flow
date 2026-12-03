package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

type teamDocumentReader struct {
	name   string
	user   domain.User
	client *http.Client
	secret string
	key    domain.APIKey
	role   string
}

func TestScaleTeamDocumentRestrictions(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for driver, repo := range scaleServerTestStores(t) {
		for _, mode := range []string{"legacy", "bounded"} {
			t.Run(driver+"/"+mode, func(t *testing.T) { checkTeamDocumentRestrictions(t, repo, mode == "bounded") })
		}
	}
}

func checkTeamDocumentRestrictions(t *testing.T, repo *store.SQLiteStore, bounded bool) {
	t.Helper()
	f := resourceAccessScaleFixture(t, repo)
	workspace := f.data.Workspace.URLKey
	filing, sharing := idgen.New("filing-"), idgen.New("sharing-")
	projectID := idgen.New("project-")
	if err := repo.MutateWorkspace(t.Context(), workspace, "test.team_restrictions", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: filing, Key: "FILE", Name: "Filing", Private: true}, domain.Team{ID: sharing, Key: "SHARE", Name: "Sharing"})
		data.TeamSettings[filing] = domain.TeamSettings{TeamID: filing, Access: "private"}
		data.Projects = append(data.Projects, domain.Project{ID: projectID, Name: "Linked project", TeamIDs: []string{filing}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	owner := teamDocumentReader{name: "creator", user: f.data.Viewer, client: f.admin, role: "owner"}
	if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, filing, owner.user.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	join := func(name, workspaceRole, documentRole string, teams ...string) teamDocumentReader {
		t.Helper()
		client, user := resourceAccessScaleJoin(t, f, name, idgen.New("reader-")+"@example.test", workspaceRole, teams...)
		return teamDocumentReader{name: name, user: user, client: client, role: documentRole}
	}
	admin := join("admin", "admin", "owner", filing)
	closedAdmin := join("admin outside private filing team", "admin", "")
	filed := join("filing member", "member", "", filing)
	outsider := join("non-member", "member", "")
	guest := join("guest grant", "guest", "viewer", f.data.Teams[0].ID)
	direct := join("user grant", "member", "commenter", filing)
	team := join("team grant", "member", "viewer", sharing)
	keyFor := func(actor teamDocumentReader, name, scope string, teams ...string) teamDocumentReader {
		t.Helper()
		input := map[string]any{"name": name, "scopes": []string{"read", "write"}, "teamRestriction": scope, "teamIds": teams}
		key := authRequest[struct{ Secret string }](t, actor.client, http.MethodPost, f.host.URL+"/api/api-keys", input, workspace, http.StatusCreated)
		hash := secretHash(key.Secret)
		_, saved, found, err := repo.LookupAPIKey(t.Context(), hash)
		if err != nil || !found {
			t.Fatal("could not resolve test credential", err)
		}
		// Settle credential activity before opening the bounded read view.
		if err := repo.RecordAPIKeyUse(t.Context(), workspace, saved.ID, ""); err != nil {
			t.Fatal(err)
		}
		scaleWait(t, func() bool {
			data, found := repo.WorkspaceMetadataFields(workspace, "apiKeys")
			return found && slices.ContainsFunc(data.APIKeys, func(key domain.APIKey) bool { return key.ID == saved.ID && key.LastUsedAt != nil })
		})
		actor.name, actor.secret, actor.key = name, key.Secret, saved
		return actor
	}
	filedAll := keyFor(filed, "filing unrestricted key", "all")
	filedSelected := keyFor(filed, "filing selected key", "selected", filing)
	adminAll := keyFor(admin, "admin unrestricted key", "all")
	directSelected := keyFor(direct, "user grant selected key", "selected", filing)
	teamSelected := keyFor(team, "team grant out-of-scope key", "selected", sharing)
	teamSelected.role = ""
	adminOther := keyFor(admin, "admin out-of-scope key", "selected", sharing)
	adminOther.role = ""

	reader := repo
	if bounded {
		var err error
		reader, err = repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
	}
	s := &server{store: reader, uploadPath: t.TempDir(), realtime: newRealtimeHub(), documentTeamRestrictions: true}
	handler := newTestHandler(t, s)
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	call := func(t *testing.T, actor teamDocumentReader, method, path string, body any, observeSQL ...func(string)) *httptest.ResponseRecorder {
		t.Helper()
		var raw []byte
		if body != nil {
			raw, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		ctx := t.Context()
		if len(observeSQL) != 0 {
			ctx = store.WithSQLStatementObserver(ctx, observeSQL[0])
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(raw)).WithContext(ctx)
		r.Header.Set("X-Workspace-Key", workspace)
		r.Header.Set("Content-Type", "application/json")
		if actor.secret != "" {
			r.Header.Set("Authorization", "Bearer "+actor.secret)
		} else {
			for _, cookie := range actor.client.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	create := func(title string, projectIDs ...string) domain.Document {
		t.Helper()
		var doc domain.Document
		teamRestrictionResponse(t, call(t, owner, http.MethodPost, "/api/documents", map[string]any{
			"title": title, "content": "Private project notes", "teamIds": []string{filing}, "projectIds": projectIDs,
			"subscriberIds": []string{admin.user.ID, filed.user.ID, outsider.user.ID, guest.user.ID, direct.user.ID, team.user.ID},
		}), http.StatusCreated, &doc)
		return doc
	}
	control := create("Unrestricted control")
	doc := create("Team restriction visibility", projectID)
	var initiative domain.Initiative
	teamRestrictionResponse(t, call(t, owner, http.MethodPost, "/api/initiatives", map[string]any{
		"name": "Linked initiative", "leadTeamId": filing, "projectIds": []string{projectID},
	}), http.StatusCreated, &initiative)
	teamRestrictionResponse(t, call(t, owner, http.MethodPost, "/api/initiatives/"+initiative.ID+"/resources", map[string]string{
		"type": "document", "documentId": doc.ID,
	}), http.StatusCreated, nil)
	path := "/api/documents/" + doc.ID
	controlPath := "/api/documents/" + control.ID
	accessPath := path + "/access"
	var access publicapi.DocumentAccess
	teamRestrictionResponse(t, call(t, owner, http.MethodGet, accessPath, nil), http.StatusOK, &access)
	if !access.CanRestrict {
		t.Fatal("new team restriction is unavailable")
	}
	recent := map[string]string{"type": "document", "id": doc.ID}
	for _, actor := range []teamDocumentReader{filed, filedAll, filedSelected} {
		teamRestrictionResponse(t, call(t, actor, http.MethodPost, "/api/recent", recent), http.StatusNoContent, nil)
	}
	teamRestrictionResponse(t, call(t, owner, http.MethodPost, path+"/comments", map[string]string{"body": "Discussion before restriction"}), http.StatusCreated, nil)
	var priorNotifications store.NotificationPage
	teamRestrictionResponse(t, call(t, filedSelected, http.MethodGet, "/api/notifications", nil), http.StatusOK, &priorNotifications)
	if !slices.ContainsFunc(priorNotifications.Notifications, func(item domain.Notification) bool { return item.SourceID == doc.ID }) {
		t.Fatal("filing member's selected key cannot see the original notification")
	}
	controlRead := func(actor teamDocumentReader) []string {
		t.Helper()
		var bodies []string
		for _, route := range []string{controlPath, "/api/documents?q=Unrestricted%20control", "/api/documents?first=50&query=Unrestricted%20control", "/api/search?q=Unrestricted%20control&types=document"} {
			res := call(t, actor, http.MethodGet, route, nil)
			teamRestrictionResponse(t, res, http.StatusOK, nil)
			if !strings.Contains(res.Body.String(), control.ID) {
				t.Fatalf("unrestricted document missing from %s for %s", route, actor.name)
			}
			if !strings.HasPrefix(route, "/api/search") {
				// Search includes changing history. Its control above checks the hit.
				bodies = append(bodies, res.Body.String())
			}
		}
		return bodies
	}
	before := controlRead(filed)
	level := "restricted"
	access = publicapi.DocumentAccess{}
	setRestricted := publicapi.DocumentAccessUpdateInput{Level: &level, Grants: []publicapi.DocumentAccessGrantInput{
		{SubjectType: "user", SubjectID: guest.user.ID, Role: "viewer"},
		{SubjectType: "user", SubjectID: direct.user.ID, Role: "commenter"},
		{SubjectType: "team", SubjectID: sharing, Role: "viewer"},
	}}
	teamRestrictionResponse(t, call(t, owner, http.MethodPatch, accessPath, setRestricted), http.StatusOK, &access)
	if !access.CanRestrict || access.Level != "restricted" || access.Role != "" || !slices.Equal(access.TeamIDs, []string{filing}) {
		t.Fatalf("unexpected restricted share state: %+v", access)
	}
	if after := controlRead(filed); !slices.Equal(before, after) {
		t.Fatal("the unrelated restriction changed unrestricted document reads")
	}
	trashDoc := create("Restricted trash recipients")
	trashPath := "/api/documents/" + trashDoc.ID
	teamRestrictionResponse(t, call(t, owner, http.MethodPatch, trashPath+"/access", setRestricted), http.StatusOK, nil)
	var publicDoc domain.Document
	teamRestrictionResponse(t, call(t, owner, http.MethodPost, "/api/documents", map[string]any{
		"title": "Public team filing", "teamIds": []string{sharing},
	}), http.StatusCreated, &publicDoc)
	publicPath := "/api/documents/" + publicDoc.ID
	teamRestrictionResponse(t, call(t, owner, http.MethodPatch, publicPath+"/access", publicapi.DocumentAccessUpdateInput{Level: &level, Grants: []publicapi.DocumentAccessGrantInput{
		{SubjectType: "team", SubjectID: sharing, Role: "viewer"},
	}}), http.StatusOK, nil)
	for _, actor := range []teamDocumentReader{outsider, team} {
		allowed := actor.user.ID == team.user.ID
		teamRestrictionDecision(t, "public filing with team grant", call(t, actor, http.MethodGet, publicPath, nil), http.StatusOK, allowed)
		for _, route := range []string{"/api/bootstrap", "/api/documents?first=50", "/api/search?q=Public%20team%20filing&types=document"} {
			res := call(t, actor, http.MethodGet, route, nil)
			teamRestrictionResponse(t, res, http.StatusOK, nil)
			if got := strings.Contains(res.Body.String(), `"`+publicDoc.ID+`"`); got != allowed {
				t.Errorf("%s public filing visibility for %s=%v, want %v", route, actor.name, got, allowed)
			}
		}
	}
	if bounded {
		if err := reader.CompleteMetadataCatalogForTesting(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	// Exercise the same saved restriction with the setting off. No
	// reader should make a saved ACL conditional on the write gate.
	s.documentTeamRestrictions = false
	teamRestrictionResponse(t, call(t, owner, http.MethodPost, path+"/comments", map[string]string{"body": "Shared discussion"}), http.StatusCreated, nil)
	teamRestrictionResponse(t, call(t, owner, http.MethodPost, "/api/realtime/presence", map[string]string{"clientId": "owner", "documentId": doc.ID}), http.StatusOK, nil)
	if bounded {
		var catalog bool
		res := call(t, filed, http.MethodGet, "/api/search?q=restriction%20visibility&types=document", nil, func(query string) {
			catalog = catalog || strings.Contains(query, "summary AS data FROM metadata_catalog")
		})
		teamRestrictionResponse(t, res, http.StatusOK, nil)
		if !catalog || strings.Contains(res.Body.String(), doc.ID) {
			t.Fatal("search must honor the saved restriction through a complete document catalog")
		}
	}
	for _, actor := range []teamDocumentReader{owner, admin, closedAdmin, filed, outsider, guest, direct, team, filedAll, filedSelected, adminAll, directSelected, teamSelected, adminOther} {
		t.Run(actor.name, func(t *testing.T) {
			allowed := actor.role != ""
			check := func(surface string, visible bool) {
				t.Helper()
				if visible != allowed {
					t.Errorf("%s visibility=%v, want %v", surface, visible, allowed)
				}
			}
			for _, route := range []string{path, accessPath, path + "/comments", path + "/history", path + "/permissions", path + "/subscribers"} {
				res := call(t, actor, http.MethodGet, route, nil)
				teamRestrictionDecision(t, route, res, http.StatusOK, allowed)
				if allowed && route == accessPath {
					var state publicapi.DocumentAccess
					teamRestrictionResponse(t, res, http.StatusOK, &state)
					if state.Level != "restricted" || state.ViewerRole != actor.role || state.CanManage != (actor.role == "owner") {
						t.Errorf("wrong effective role or policy: %+v", state)
					}
				}
			}
			if !allowed {
				teamRestrictionDecision(t, "attachment authorization", call(t, actor, http.MethodPost, path+"/attachments", nil), http.StatusOK, false)
				teamRestrictionDecision(t, "trash authorization", call(t, actor, http.MethodDelete, trashPath, nil), http.StatusNoContent, false)
			}
			var bootstrap domain.Bootstrap
			teamRestrictionResponse(t, call(t, actor, http.MethodGet, "/api/bootstrap", nil), http.StatusOK, &bootstrap)
			check("bootstrap documents", slices.ContainsFunc(bootstrap.Documents, func(item domain.Document) bool { return item.ID == doc.ID }))
			if !allowed {
				for _, project := range bootstrap.Projects {
					check("bootstrap project link", slices.ContainsFunc(project.Resources, func(item domain.ProjectResource) bool { return item.Type == "document" && item.ID == doc.ID }))
				}
				for _, initiative := range bootstrap.Initiatives {
					check("bootstrap initiative link", slices.ContainsFunc(initiative.Resources, func(item domain.InitiativeResource) bool { return item.Type == "document" && item.DocumentID == doc.ID }))
				}
			}
			for _, route := range []string{"/api/documents", "/api/documents?first=50", "/api/search?q=restriction%20visibility&types=document"} {
				res := call(t, actor, http.MethodGet, route, nil)
				teamRestrictionResponse(t, res, http.StatusOK, nil)
				check(route, strings.Contains(res.Body.String(), `"`+doc.ID+`"`))
			}
			if slices.Contains([]string{owner.name, admin.name, filed.name, direct.name, filedSelected.name, directSelected.name}, actor.name) {
				for _, route := range []string{"/api/projects/" + projectID, "/api/initiatives/" + initiative.ID, "/api/projects?first=50", "/api/initiatives?first=50"} {
					res := call(t, actor, http.MethodGet, route, nil)
					teamRestrictionResponse(t, res, http.StatusOK, nil)
					check(route+" linked document", strings.Contains(res.Body.String(), `"`+doc.ID+`"`))
				}
			}
			teamRestrictionDecision(t, "recent visit", call(t, actor, http.MethodPost, "/api/recent", recent), http.StatusNoContent, allowed)
			var search domain.SearchResponse
			teamRestrictionResponse(t, call(t, actor, http.MethodGet, "/api/search?types=document", nil), http.StatusOK, &search)
			check("recent results", slices.ContainsFunc(search.Recent, func(item domain.RecentResource) bool { return item.ResourceID == doc.ID }))
			teamRestrictionDecision(t, "presence heartbeat", call(t, actor, http.MethodPost, "/api/realtime/presence", map[string]string{"clientId": actor.name, "documentId": doc.ID}), http.StatusOK, allowed)
			var roster []domain.Presence
			teamRestrictionResponse(t, call(t, actor, http.MethodPost, "/api/realtime/presence", map[string]string{"clientId": actor.name + " idle"}), http.StatusOK, &roster)
			check("presence roster", slices.ContainsFunc(roster, func(item domain.Presence) bool { return item.DocumentID == doc.ID }))

			var notifications store.NotificationPage
			teamRestrictionResponse(t, call(t, actor, http.MethodGet, "/api/notifications", nil), http.StatusOK, &notifications)
			// The recipient still owns the historical notice. A selected key
			// must also pass the current document ACL to see it.
			historicalNotice := actor.name == filed.name || actor.name == filedAll.name
			wantNotice := allowed && actor.user.ID != owner.user.ID || historicalNotice
			if got := slices.ContainsFunc(notifications.Notifications, func(item domain.Notification) bool { return item.SourceID == doc.ID }); got != wantNotice {
				t.Errorf("notification delivery=%v, want %v", got, wantNotice)
			}
			if historicalNotice {
				for _, item := range notifications.Notifications {
					if item.SourceID == doc.ID && (item.Type != notificationDocumentNewComment || item.OccurrenceCount != 1) {
						t.Error("the former reader received another notification after restriction")
					}
				}
			}

			mcp := mcpActor{WorkspaceKey: workspace, User: actor.user, APIKey: actor.key}
			for _, tool := range []string{"get_document", "get_document_permissions"} {
				_, err := s.runFlowTool(t.Context(), mcp, tool, map[string]any{"id": doc.ID})
				if err != nil && !strings.Contains(err.Error(), "not found") {
					t.Errorf("%s: %v", tool, err)
				}
				check(tool, err == nil)
			}
			result, err := s.runFlowTool(t.Context(), mcp, "list_documents", map[string]any{})
			if err != nil {
				t.Fatal(err)
			}
			var listing struct{ Items []domain.Document }
			if err := jsonClone(result, &listing); err != nil {
				t.Fatal(err)
			}
			check("list_documents", slices.ContainsFunc(listing.Items, func(item domain.Document) bool { return item.ID == doc.ID }))

			r := httptest.NewRequest(http.MethodGet, "/api/realtime/events?workspace="+workspace, nil)
			ctx := context.WithValue(t.Context(), authUserContextKey{}, actor.user)
			if actor.secret != "" {
				ctx = context.WithValue(ctx, apiKeyContextKey{}, actor.key)
			}
			r = r.WithContext(ctx)
			role, conflict, err := s.socketDocumentRole(r, workspace, firstNonEmpty(doc.CollaborationID, doc.ID))
			if err != nil && !errors.Is(err, errNotFound) || conflict {
				t.Errorf("collaboration authorization: role=%q conflict=%v error=%v", role, conflict, err)
			}
			check("collaboration authorization", err == nil && role != "none")
			for _, kind := range []string{"document.updated", "document.permissions_updated"} {
				event := domain.RealtimeEvent{ID: idgen.New("event-"), Type: kind, AggregateID: doc.ID, ActorID: owner.user.ID}
				projected, visible, err := s.pagedRealtimeEvent(r, event)
				if err != nil {
					t.Fatal(err)
				}
				check(kind, visible && projected.AggregateID == doc.ID)
				if !allowed && kind == "document.permissions_updated" && (!visible || projected.AggregateID != "" || projected.ActorID != "" || len(projected.Payload) != 0) {
					t.Error("revocation must deliver only an anonymous invalidation")
				} else if !allowed && kind == "document.updated" && visible {
					t.Error("unauthorized content event was delivered")
				}
			}
		})
	}
	teamRestrictionResponse(t, call(t, owner, http.MethodDelete, trashPath, nil), http.StatusNoContent, nil)
	for _, actor := range []teamDocumentReader{admin, closedAdmin, filed, outsider, guest, direct, team} {
		var notifications store.NotificationPage
		teamRestrictionResponse(t, call(t, actor, http.MethodGet, "/api/notifications", nil), http.StatusOK, &notifications)
		wantNotice := actor.role != ""
		if got := slices.ContainsFunc(notifications.Notifications, func(item domain.Notification) bool {
			return item.SourceID == trashDoc.ID && item.Type == notificationDocumentDeleted
		}); got != wantNotice {
			t.Errorf("%s received trash notification=%v, want %v", actor.name, got, wantNotice)
		}
	}
	teamRestrictionResponse(t, call(t, owner, http.MethodPatch, accessPath, map[string]string{"level": "team"}), http.StatusOK, nil)
	teamRestrictionResponse(t, call(t, filed, http.MethodGet, path, nil), http.StatusOK, nil)
	teamRestrictionResponse(t, call(t, owner, http.MethodGet, accessPath, nil), http.StatusOK, &access)
	if access.CanRestrict {
		t.Fatal("opt-out left new team restrictions available")
	}
	teamRestrictionResponse(t, call(t, owner, http.MethodPatch, accessPath, map[string]string{"level": "restricted"}), http.StatusBadRequest, nil)
}

func teamRestrictionResponse(t *testing.T, res *httptest.ResponseRecorder, status int, out any) {
	t.Helper()
	if res.Code != status {
		t.Fatalf("status %d, want %d: %.240s", res.Code, status, res.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(res.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
}

func teamRestrictionDecision(t *testing.T, route string, res *httptest.ResponseRecorder, status int, allowed bool) {
	t.Helper()
	if allowed && res.Code == status || !allowed && (res.Code == http.StatusForbidden || res.Code == http.StatusNotFound) {
		return
	}
	t.Errorf("%s status=%d for allowed=%v: %.240s", route, res.Code, allowed, res.Body.String())
}
