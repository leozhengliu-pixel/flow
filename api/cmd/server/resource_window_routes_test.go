package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type resourceWindowRoutesWriter struct {
	*httptest.ResponseRecorder
	t       *testing.T
	source  *store.SQLiteStore
	held    int
	headers int
	writes  int
	started time.Time
	ended   time.Time
}

func (w *resourceWindowRoutesWriter) sample(code int) {
	work := w.source.MetadataWorkUsedForTesting()
	w.held = max(w.held, work)
	if w.source.BoundedMetadataEnabled() && code == http.StatusOK && work == 0 {
		w.t.Fatal("resource-window output lost its owner before encoding completed")
	}
}

func (w *resourceWindowRoutesWriter) WriteHeader(code int) {
	w.sample(code)
	w.headers++
	w.ResponseRecorder.WriteHeader(code)
}

func (w *resourceWindowRoutesWriter) Write(raw []byte) (int, error) {
	w.sample(w.Code)
	w.writes++
	return w.ResponseRecorder.Write(raw)
}

func resourceWindowRoutesKey(prefix string, user domain.User, key *domain.APIKey) *domain.APIKey {
	value := storedKey(prefix, user, key)
	if value != nil {
		value.SecretHash = secretHash("sw124-" + value.ID)
	}
	return value
}

func resourceWindowRoutesResponse(t *testing.T, writer *resourceWindowRoutesWriter, path string, development bool, viewerID string, settingsAt time.Time) []byte {
	t.Helper()
	core := strings.HasPrefix(path, "/api/sync/manifest?surface=resource-window")
	materialized := development && strings.HasPrefix(path, "/api/resource-windows/members?collection=members")
	if writer.Code != http.StatusOK || !core && !materialized {
		return writer.Body.Bytes()
	}
	decoder := json.NewDecoder(bytes.NewReader(writer.Body.Bytes()))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		t.Fatal(err)
	}
	clock := func(record map[string]any, field string) {
		t.Helper()
		raw, ok := record[field].(string)
		if !ok {
			t.Fatal("generated resource-window clock missing", field)
		}
		stamp, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil || stamp.Before(writer.started.Add(-time.Millisecond)) || stamp.After(writer.ended.Add(time.Millisecond)) {
			t.Fatal("generated resource-window clock escaped its handler execution", field, raw, err)
		}
		record[field] = "<read-clock>"
	}
	if core {
		data, ok := value["core"].(map[string]any)
		if !ok || value["schema"] != json.Number("2") || value["viewerId"] != viewerID || value["workspaceId"] == "" || value["authzEpoch"] == "" || value["head"] == "" {
			t.Fatal("resource-window manifest identity, epoch, or head changed")
		}
		for _, field := range []string{"customerStatuses", "documents", "projects", "trash"} {
			if _, ok := data[field]; ok {
				t.Fatal("resource-window manifest included an unselected field", field)
			}
		}
		preferences, _ := data["notificationPreferences"].(map[string]any)
		for id, raw := range preferences {
			if development || id != viewerID {
				t.Fatal("resource-window manifest exposed unrelated preferences", id)
			}
			clock(raw.(map[string]any), "updatedAt")
		}
		settings, _ := data["userSettings"].(map[string]any)
		viewerSettings, _ := settings[viewerID].(map[string]any)
		if len(settings) != 1 || viewerSettings["userId"] != viewerID || viewerSettings["updatedAt"] != settingsAt.Format(time.RFC3339Nano) {
			t.Fatalf("resource-window manifest settings count=%d user=%v updatedAt=%v", len(settings), viewerSettings["userId"], viewerSettings["updatedAt"])
		}
		collections, ok := value["collections"].(map[string]any)
		if !ok || len(collections) != 10 {
			t.Fatal("resource-window manifest collections changed")
		}
		for kind, raw := range collections {
			collection, ok := raw.(map[string]any)
			if !ok || collection["complete"] != false || collection["revision"] == "" {
				t.Fatal("resource-window continuation changed", kind)
			}
		}
	}
	if materialized {
		items, ok := value["items"].([]any)
		if !ok {
			t.Fatal("development member page missing")
		}
		found := 0
		for _, raw := range items {
			member := raw.(map[string]any)["data"].(map[string]any)
			user := member["user"].(map[string]any)
			if user["id"] == viewerID {
				clock(member, "lastSeenAt")
				found++
			}
		}
		if found != 1 {
			t.Fatal("development viewer member missing or duplicated")
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestResourceWindowDeliveryRechecksCredential(t *testing.T) {
	db := newScaleDatabase(t)
	data, ok := db.repo.BootstrapFor(db.key)
	if !ok {
		t.Fatal("workspace fixture missing")
	}
	viewer := data.Viewer
	const docID, body = "window-delivery-doc", "window-delivery-body"
	doc := domain.Document{ID: docID, Title: "Window delivery", Content: body, Creator: viewer,
		Permissions: []domain.DocumentPermission{{ID: docID + "-owner", SubjectType: "user", SubjectID: viewer.ID, Role: "owner"}},
		Revisions:   []domain.DocumentRevision{{ID: "revision", DocumentID: docID, Content: body, Author: viewer}},
	}
	trashed := doc
	trashed.ID = "window-delivery-deleted"
	payload, err := json.Marshal(trashed)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.window_delivery", docID, nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, doc)
		data.Trash = append(data.Trash, domain.TrashEntry{ID: "window-delivery-trash", ResourceType: "document", ResourceID: trashed.ID, Payload: payload, DeletedAt: time.Now().UTC()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, session, err := db.repo.Login(t.Context(), viewer.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	service := &server{store: db.repo}
	mux := http.NewServeMux()
	service.registerScaleRoutes(mux)
	service.registerSyncRoutes(mux)
	mux.HandleFunc("GET /api/sync/changes", service.syncChanges)
	mux.HandleFunc("GET /api/documents/{id}", service.getDocument)
	mux.HandleFunc("GET /api/documents/{id}/history", service.documentContentHistory)
	ctx := context.WithValue(t.Context(), authUserContextKey{}, viewer)
	ctx = context.WithValue(ctx, authenticatedCredentialKey{}, authenticatedCredential{userID: viewer.ID, sessionToken: session})
	check := func(code int) {
		t.Helper()
		for _, route := range []struct{ method, path, input string }{
			{http.MethodGet, "/api/resource-windows/trash?resourceId=" + trashed.ID, ""},
			{http.MethodGet, "/api/documents/" + docID + "/history", ""},
			{http.MethodGet, "/api/documents/" + docID + "/history?projection=summary", ""},
			{http.MethodGet, "/api/documents/" + docID + "/history/revision", ""},
			{http.MethodGet, "/api/documents/" + docID, ""},
			{http.MethodGet, "/api/documents/" + docID + "?history=summary", ""},
			{http.MethodGet, "/api/documents/" + docID + "?history=summary&checkpoint=latest", ""},
			{http.MethodPost, "/api/sync/batch?surface=resource-window", `{"keys":[{"Kind":"documents","ID":"` + docID + `"}],"projection":"detail"}`},
			{http.MethodGet, "/api/sync/changes?surface=resource-window&after=0", ""},
		} {
			r := httptest.NewRequestWithContext(ctx, route.method, route.path, strings.NewReader(route.input))
			r.Header.Set("X-Workspace-Key", db.key)
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
			w := httptest.NewRecorder()
			r, closeOutput := beginRequestResourceReads(r)
			mux.ServeHTTP(w, r)
			closeOutput()
			if w.Code != code || code == http.StatusForbidden && (strings.Contains(w.Body.String(), body) || strings.Contains(w.Body.String(), docID)) {
				t.Errorf("%s %s returned %d, want %d: %.200s", route.method, route.path, w.Code, code, w.Body.String())
			}
		}
	}
	check(http.StatusOK)
	// The routed request already has its authenticated principal when the
	// credential ends. Even a new resource policy snapshot must refuse it.
	if err := db.repo.Logout(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	check(http.StatusForbidden)
}

func TestDocumentRevisionDeliveryRechecksPolicy(t *testing.T) {
	config := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)
	config.ContentCacheBytes = 1 // Exercise a body load from SQL on every request.
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	db := newScaleDatabaseForStore(t, repo, config, true)
	data, ok := db.repo.BootstrapFor(db.key)
	if !ok {
		t.Fatal("workspace fixture missing")
	}
	viewer := data.Viewer
	for _, test := range []struct{ name, suffix string }{
		{"detail", ""}, {"history", "/history"}, {"stream", "/stream"},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := "delivery-policy-" + test.name
			body := strings.Repeat("Old document body for "+test.name+". ", 100)
			doc := domain.Document{ID: id, Title: "Delivery policy", Creator: viewer, Content: "Current body",
				Permissions: []domain.DocumentPermission{{ID: id + "-owner", SubjectType: "user", SubjectID: viewer.ID, Role: "owner"}},
				Revisions: []domain.DocumentRevision{
					{ID: id + "-current", DocumentID: id, Content: "Current body", Author: viewer},
					{ID: id + "-older", DocumentID: id, Content: body, Author: viewer},
				},
			}
			if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "document.created", id, nil, func(data *domain.Bootstrap) error {
				data.Documents = append(data.Documents, doc)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// The writer can keep inline revisions after persisting an offloaded
			// copy. Reopen so the read starts with the stored references.
			reader, err := store.OpenDatabase(config)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			service := &server{store: reader}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/documents/{id}", service.getDocument)
			mux.HandleFunc("GET /api/documents/{id}/history", service.documentContentHistory)
			mux.HandleFunc("GET /api/documents/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
				read, err := service.documentDetailRead(r, false, false)
				if err != nil {
					t.Fatal(err)
				}
				defer read.Close()
				if len(read.Data.Documents) != 1 {
					t.Fatal("stream fixture document missing")
				}
				service.writeDocumentDetail(w, r, db.key, read.Data.Documents[0], func() error {
					return service.validateDocumentDetailDelivery(r, read)
				})
			})
			epoch, err := db.repo.AuthzEpoch(t.Context(), db.workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			changed := false
			ctx := context.WithValue(t.Context(), authUserContextKey{}, viewer)
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				loadsBody := strings.HasPrefix(query, "SELECT blob_key,data FROM metadata_blobs ") || strings.HasPrefix(query, "SELECT SUBSTR(data,?,?) FROM metadata_blobs ")
				if changed || !loadsBody {
					return
				}
				changed = true
				if err := db.repo.MutateWorkspace(store.WithMetadataFields(workspaceFixtureContext(t.Context()), "teams"), db.key, "team.updated", "", nil, func(data *domain.Bootstrap) error {
					data.Teams[0].Private = !data.Teams[0].Private
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/documents/"+id+test.suffix, nil)
			r.Header.Set("X-Workspace-Key", db.key)
			if test.name == "detail" {
				// Request buffered delivery explicitly. Checkpoint support now
				// streams unsigned detail responses by default.
				r.Header.Set("X-Flow-File-Urls-Expire-In", "3600")
			}
			w := httptest.NewRecorder()
			var aborted any
			func() {
				r, closeOutput := beginRequestResourceReads(r)
				defer closeOutput()
				defer func() { aborted = recover() }()
				mux.ServeHTTP(w, r)
			}()
			current, err := db.repo.AuthzEpoch(t.Context(), db.workspaceID)
			if err != nil || !changed || current == epoch {
				t.Fatalf("no policy change during the revision load: changed=%t status=%d aborted=%v err=%v", changed, w.Code, aborted, err)
			}
			if strings.Contains(w.Body.String(), body[:100]) || (test.name == "stream" && aborted != http.ErrAbortHandler) ||
				(test.name != "stream" && (aborted != nil || w.Code != http.StatusForbidden)) {
				t.Fatalf("revision delivery after policy changed: status=%d aborted=%v", w.Code, aborted)
			}
		})
	}
}

func TestResourceWindowRoutesOutcomes(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("w", 32))))
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	t.Run(config.Driver, func(t *testing.T) {
		repo := openScaleServerTestStore(t, config)
		f := queryWindowRoutesFixture(t, repo)
		workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw124-")
		at := time.Date(2026, time.November, 15, 12, 13, 14, 123456789, time.UTC)
		privateTeam, childTeam := "", ""
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw124_seed", "", nil, func(data *domain.Bootstrap) error {
			for _, item := range data.Projects {
				if item.ID == "m2-unrelated" {
					privateTeam = item.TeamIDs[0]
				}
			}
			for teamID, settings := range data.TeamSettings {
				if settings.ParentTeamID == privateTeam {
					childTeam = teamID
				}
			}
			if privateTeam == "" || childTeam == "" {
				t.Fatal("resource-window fixture teams missing")
			}
			actor := f.principals[1].user
			for index, teamID := range []string{f.public, privateTeam, childTeam} {
				id := prefix + []string{"public", "private", "inherited"}[index]
				project := domain.Project{
					ID: id + "-project", Name: id, SlugID: id + "-current", PreviousSlugIDs: []string{id + "-old"},
					TeamIDs: []string{teamID}, Lead: &actor, Creator: &actor, MemberIDs: []string{actor.ID},
					Description: strings.Repeat("SW124_EXCLUDED_BODY_project ", 1024),
					Comments:    []domain.Comment{{ID: id + "-comment", User: actor, Body: "SW124_EXCLUDED_BODY_comment"}},
					CreatedAt:   at.Add(time.Duration(index) * time.Second), UpdatedAt: at,
				}
				document := domain.Document{
					ID: id + "-document", Title: id, SlugID: id + "-document-current", PreviousSlugIDs: []string{id + "-document-old"},
					Creator: actor, TeamIDs: []string{teamID}, ProjectIDs: []string{project.ID},
					Content: strings.Repeat("SW124_EXCLUDED_BODY_document ", 1024), ContentState: "SW124_EXCLUDED_BODY_state",
					CreatedAt: at, UpdatedAt: at.Add(time.Duration(index) * time.Second), Version: int64(index + 1),
					Permissions: []domain.DocumentPermission{
						{ID: id + "-creator", SubjectType: "user", SubjectID: actor.ID, Role: "owner"},
						{ID: id + "-guest", SubjectType: "user", SubjectID: f.principals[3].user.ID, Role: "viewer"},
					},
					Revisions: []domain.DocumentRevision{{ID: id + "-revision", DocumentID: id + "-document", Author: actor, Content: "SW124_EXCLUDED_BODY_history", CreatedAt: at}},
				}
				if index == 0 {
					document.ProjectIDs = append(document.ProjectIDs, prefix+"private-project")
				}
				data.Projects = append(data.Projects, project)
				data.Documents = append(data.Documents, document)
				document.ID, document.SlugID = document.ID+"-deleted", document.SlugID+"-deleted"
				raw, err := json.Marshal(document)
				if err != nil {
					return err
				}
				data.Trash = append(data.Trash, domain.TrashEntry{
					ID: id + "-trash", ResourceType: "document", ResourceID: document.ID, Title: document.Title,
					TeamIDs: []string{teamID}, Payload: raw, DeletedBy: actor, DeletedAt: at, ExpiresAt: at.AddDate(0, 0, 30), Links: &domain.TrashLinks{},
				})
			}
			for _, principal := range f.principals {
				for _, key := range []domain.APIKey{
					{Scopes: []string{"read", "write", "admin"}, TeamRestriction: "all"},
					{Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{}},
					{Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
				} {
					data.APIKeys = append(data.APIKeys, *resourceWindowRoutesKey(prefix, principal.user, &key))
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_, former := resourceAccessScaleJoin(t, f.scalePlatformFixture, "SW124 departed", prefix+"departed@example.test", "member", f.public)
		if err := repo.RemoveMember(t.Context(), f.data.Workspace.ID, former.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Invite(t.Context(), f.data.Workspace.ID, f.data.Viewer.ID, prefix+"invitation@example.test", "member", []string{f.public}); err != nil {
			t.Fatal(err)
		}
		other, err := repo.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "SW124 other", prefix+"other", "us")
		if err != nil {
			t.Fatal(err)
		}
		f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
		for _, principal := range f.principals {
			id := principal.user.ID
			if err := repo.MutateUserSettings(store.ContextWithActor(t.Context(), principal.user), workspace, id, map[string]any{}, func(data *domain.Bootstrap) error {
				settings := data.UserSettings[id]
				settings.UserID, settings.UpdatedAt = id, at
				data.UserSettings[id] = settings
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		reopened := openScaleServerTestStore(t, config)
		services := []*server{{store: repo}, {store: reopened}}
		muxes := make([]*http.ServeMux, len(services))
		for index, service := range services {
			muxes[index] = http.NewServeMux()
			service.registerSyncRoutes(muxes[index])
			service.registerScaleRoutes(muxes[index])
		}
		// Dispatch real resource windows routes using authenticated fixture users and stored
		// credentials, as in the existing resource windows/query window routes harness. Usage telemetry and
		// Account/authenticate are outside this consumer boundary.
		call := func(t *testing.T, index int, user domain.User, key *domain.APIKey, target, path string, outer, development bool) *resourceWindowRoutesWriter {
			t.Helper()
			request := f.literalRequest(user, key, nil)
			request.Method = http.MethodGet
			var err error
			request.URL, err = url.Parse(path)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("X-Workspace-Key", target)
			request.SetPathValue("workspaceKey", target)
			request.SetPathValue("workspace", target)
			closeOutput := func() {}
			if outer {
				var ctx context.Context
				ctx, closeOutput = beginMetadataOutputReads(request.Context())
				request = request.WithContext(ctx)
			} else {
				request, closeOutput = beginRequestResourceReads(request)
			}
			defer closeOutput()
			services[index].authDisabled = development
			beforeDecodes := services[index].store.WorkspaceMetadataDecodes()
			writer := &resourceWindowRoutesWriter{ResponseRecorder: httptest.NewRecorder(), t: t, source: services[index].store}
			writer.started = time.Now()
			muxes[index].ServeHTTP(writer, request)
			writer.ended = time.Now()
			if writer.Code == http.StatusOK && (writer.held == 0 || writer.headers == 0 || writer.writes == 0) {
				t.Fatal("resource-window read was not owned through headers and body output")
			}
			if writer.Code == http.StatusOK {
				// TrashWindowPage owns its read through writeSyncJSON and releases it on return.
				independent := request.URL.Path == "/api/resource-windows/trash" && writer.source.BoundedMetadataEnabled()
				if released := f.routeWork(t, writer.source, nil) == 0; released != independent {
					t.Fatalf("unexpected output lifetime for %s: released=%t", path, released)
				}
			}
			closeOutput()
			closeOutput()
			if after := writer.source.WorkspaceMetadataDecodes(); after != beforeDecodes {
				t.Fatalf("service %d workspace metadata decodes changed from %d to %d", index, beforeDecodes, after)
			}
			if used := f.routeWork(t, writer.source, nil); used != 0 {
				t.Fatalf("service %d retained %d bytes of metadata work after close", index, used)
			}
			return writer
		}
		compare := func(t *testing.T, user domain.User, key *domain.APIKey, target, path string, outer, development bool, code int) {
			t.Helper()
			warm := call(t, 0, user, key, target, path, outer, development)
			reloaded := call(t, 1, user, key, target, path, outer, development)
			warmBody := resourceWindowRoutesResponse(t, warm, path, development, user.ID, at)
			reloadedBody := resourceWindowRoutesResponse(t, reloaded, path, development, user.ID, at)
			if warm.Code != code || reloaded.Code != code || !reflect.DeepEqual(warm.Header(), reloaded.Header()) || !bytes.Equal(warmBody, reloadedBody) {
				t.Fatalf("resource-window route differs path=%s outer=%t development=%t status=%d/%d want=%d: %s",
					path, outer, development, warm.Code, reloaded.Code, code, policyFirstDifference(string(warmBody), string(reloadedBody)))
			}
			if code == http.StatusOK && bytes.Contains(warm.Body.Bytes(), []byte("SW124_EXCLUDED_BODY_")) {
				t.Fatal("resource-window route exposed excluded bodies or restore payloads")
			}
		}
		routes := []struct{ name, path string }{
			{"core", "/api/sync/manifest?surface=resource-window"},
			{"projects", "/api/sync/records?surface=resource-window&kind=projects&limit=100"},
			{"documents", "/api/sync/records?surface=resource-window&kind=documents&limit=100"},
			{"trash", "/api/resource-windows/trash?limit=100"},
			{"users", "/api/resource-windows/members?collection=users&limit=100"},
			{"members", "/api/resource-windows/members?collection=members&limit=100"},
			{"teamMembers", "/api/resource-windows/members?collection=teamMembers&limit=100"},
			{"departedMembers", "/api/resource-windows/members?collection=departedMembers&limit=100"},
			{"invitations", "/api/resource-windows/members?collection=invitations&limit=100"},
		}
		f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
			key = resourceWindowRoutesKey(prefix, user, key)
			if key != nil {
				credential, err := repo.AuthenticateAPIKeyRecord(t.Context(), workspace, key.SecretHash, nil)
				if err != nil || credential.User.ID != user.ID || credential.Key.ID != key.ID {
					t.Fatal("resource-window key is not a live stored credential", err)
				}
				key = &credential.Key
			}
			for _, outer := range []bool{false, true} {
				for _, route := range routes {
					t.Run(route.name+map[bool]string{false: "/request-output", true: "/outer-output"}[outer], func(t *testing.T) {
						compare(t, user, key, workspace, route.path, outer, false, http.StatusOK)
					})
				}
			}
		})
		access, err := repo.ResolveAccess(t.Context(), workspace, f.data.Viewer.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		revision, err := repo.ResourceWindowRevision(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		cursor, err := store.SealResourceWindowCursor(access, store.PageRequest{Kind: "users", Limit: 100, MaxBytes: store.MetadataRecordPageMaxBytes}, revision, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, outer := range []bool{false, true} {
			for _, edge := range []struct {
				name, path string
				code       int
			}{
				{"filtered-users", "/api/resource-windows/members?collection=users&q=admin&limit=100", http.StatusOK},
				{"continued-users", "/api/resource-windows/members?collection=users&limit=100&cursor=" + url.QueryEscape(cursor), http.StatusOK},
				{"invalid-limit", "/api/sync/records?surface=resource-window&kind=projects&limit=0", http.StatusBadRequest},
				{"invalid-cursor", "/api/resource-windows/members?collection=users&cursor=broken", http.StatusConflict},
				{"invalid-collection", "/api/resource-windows/members?collection=unknown", http.StatusBadRequest},
				{"invalid-kind", "/api/sync/records?surface=resource-window&kind=unknown", http.StatusBadRequest},
			} {
				t.Run(edge.name+map[bool]string{false: "/request-output", true: "/outer-output"}[outer], func(t *testing.T) {
					compare(t, f.data.Viewer, nil, workspace, edge.path, outer, false, edge.code)
				})
			}
			for _, route := range []int{0, 5} {
				t.Run("cross-workspace/"+routes[route].name+map[bool]string{false: "/request-output", true: "/outer-output"}[outer], func(t *testing.T) {
					compare(t, f.principals[2].user, nil, other.Workspace.URLKey, routes[route].path, outer, false, http.StatusForbidden)
				})
			}
			for _, route := range []int{0, 3, 5} {
				t.Run("development/"+routes[route].name+map[bool]string{false: "/request-output", true: "/outer-output"}[outer], func(t *testing.T) {
					compare(t, f.data.Viewer, nil, workspace, routes[route].path, outer, true, http.StatusOK)
				})
			}
		}
	})
}
