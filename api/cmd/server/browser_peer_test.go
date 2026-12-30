package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func newBrowserPeer(t *testing.T) syncChangesPair {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	config.MaxOpenConns = 1
	return syncChangesPairWithConfig(t, config)
}

// Member joins change the user directory and need an installation of their
// own. Start the next change from that generation for forward reads.
func installBrowserPrincipals(t *testing.T, p syncChangesPair) {
	t.Helper()
	if err := p.peer.store.ReloadWorkspace(t.Context(), p.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
}

// Keep the installation pending for at least three seconds, including a
// workspace rename, all page reads and the change just before delivery.
func holdBrowserPeer(t *testing.T, p syncChangesPair) http.Handler {
	t.Helper()
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	key := p.data.Workspace.URLKey
	holdBrowserInstall(t, p.peer, key)
	renamed := p.data.Workspace
	renamed.Name = "Renamed during installation"
	if _, err := p.repository.UpdateWorkspace(workspaceFixtureContext(t.Context()), key, renamed); err != nil {
		t.Fatal(err)
	}
	p.assertBehind(t)
	return handler
}

func holdBrowserInstall(t *testing.T, peer *server, key string) {
	t.Helper()
	finish := startBrowserInstall(t, peer, key)
	hold := time.After(3 * time.Second)
	t.Cleanup(func() {
		<-hold
		finish()
	})
}

func startBrowserInstall(t *testing.T, peer *server, key string) func() {
	t.Helper()
	if _, err := peer.coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(key)); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	load := peer.startPeerRefresh(key, func(_ context.Context, workspace string) error {
		close(started)
		<-release
		// Start the reload budget after the test releases the installer.
		ctx, cancel := context.WithTimeout(store.WithPeerInstall(peer.workerContext()), workspaceReloadTimeout)
		defer cancel()
		return peer.store.ReloadPeerWorkspace(ctx, workspace)
	})
	select {
	case <-started:
	case <-load.done:
		t.Fatal("peer installation did not start")
	}
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		resume()
		<-load.done
		if load.err != nil {
			t.Error(load.err)
		}
	})
	return resume
}

// Release the installer only when the request joins its wait.
func browserInstallGET(t *testing.T, p syncChangesPair, handler http.Handler, client *http.Client, path string) *httptest.ResponseRecorder {
	t.Helper()
	resume := startBrowserInstall(t, p.peer, p.data.Workspace.URLKey)
	waited := false
	observe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), peerReadProbe{}, func() bool {
			waited = true
			resume()
			return false
		})
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	w := browserPeerGET(t, p, observe, client, path)
	if !waited {
		t.Fatalf("%s returned %d before joining the installation", path, w.Code)
	}
	return w
}

func browserPeerGET(t *testing.T, p syncChangesPair, handler http.Handler, client *http.Client, path string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, p.host.URL+path, nil)
	req.Header.Set("X-Request-ID", "browser-peer-comparison")
	req.Header.Set("X-Workspace-Key", p.data.Workspace.URLKey)
	for _, cookie := range client.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

func sameBrowserPeerBody(t *testing.T, a, b *httptest.ResponseRecorder) bool {
	t.Helper()
	if a.Code < http.StatusBadRequest {
		return bytes.Equal(a.Body.Bytes(), b.Body.Bytes())
	}
	// The outer handler adds the code, type and request ID. A bare mux has only the message.
	x, y := decodeRecorder[map[string]json.RawMessage](t, a, a.Code), decodeRecorder[map[string]json.RawMessage](t, b, a.Code)
	for _, field := range []string{"code", "type", "requestId"} {
		if field == "requestId" || x[field] == nil || y[field] == nil {
			delete(x, field)
			delete(y, field)
		}
	}
	return maps.EqualFunc(x, y, func(x, y json.RawMessage) bool { return bytes.Equal(x, y) })
}

// CI selects a group. Select just ^TestName$ to enforce a latency budget,
// including in that test's subtests.
func measureServerLatency(t *testing.T) bool {
	name, _, _ := strings.Cut(t.Name(), "/")
	return flag.Lookup("test.run").Value.String() == "^"+name+"$"
}

// Observe the actual wait stage. Setting peerReadProbe on the request
// would itself change which routes take a snapshot.
func withoutPeerWait(t *testing.T, handler http.Handler) (http.Handler, func()) {
	t.Helper()
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	closeRecorder := func() { rec.Close(context.Background()) }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := rec.BeginRequest(r.Context(), r.URL.Path, r.Method)
		handler.ServeHTTP(w, r.WithContext(ctx))
		rec.EndRequest(ctx, w.(*httptest.ResponseRecorder).Code, false, 0)
		// Read the frozen counts as in the reference list cost test.
		stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
		count := func(stage telemetry.Stage) int64 {
			return stages.Index(int(stage)).FieldByName("count").Int()
		}
		if reads, waits := count(telemetry.SQL), count(telemetry.WorkspacePeerWait); reads == 0 || waits != 0 {
			t.Fatalf("%s: SQL statements=%d peer waits=%d", r.URL.Path, reads, waits)
		}
	}), closeRecorder
}

func checkBrowserPeerPage(t *testing.T, p syncChangesPair, handler http.Handler, client *http.Client, path, want string, hidden ...string) *httptest.ResponseRecorder {
	t.Helper()
	var w *httptest.ResponseRecorder
	measure := measureServerLatency(t)
	if !measure {
		var stop func()
		handler, stop = withoutPeerWait(t, handler)
		defer stop()
	}
	var durations [20]time.Duration
	for i := range durations {
		start := time.Now()
		w = browserPeerGET(t, p, handler, client, path)
		durations[i] = time.Since(start)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s: status %d, expected %q", path, w.Code, want)
		}
		for _, id := range hidden {
			if strings.Contains(w.Body.String(), id) {
				t.Fatalf("%s returned %q", path, id)
			}
		}
	}
	slices.Sort(durations[:])
	t.Logf("%s: 20 successful reads, p95 %v", path, durations[18])
	if measure && durations[18] > 300*time.Millisecond {
		t.Errorf("%s: p95 exceeded 300ms", path)
	}
	p.assertBehind(t)
	return w
}

func revokeBrowserPeerRead(t *testing.T, p syncChangesPair, client *http.Client, user domain.User, pattern, path string, handle http.HandlerFunc, private string) {
	t.Helper()
	changeBrowserPeerRead(t, p, client, pattern, path, handle, private, func() error {
		return p.repository.RemoveMember(t.Context(), p.data.Workspace.ID, user.ID)
	})
}

func changeBrowserPeerRead(t *testing.T, p syncChangesPair, client *http.Client, pattern, path string, handle http.HandlerFunc, private string, change func() error) {
	t.Helper()
	mux := http.NewServeMux()
	changed := false
	mux.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
		if !changed {
			data, _, err := p.peer.requestIssueQueryAccess(r)
			if err != nil || data.Workspace.Name != "Renamed during installation" {
				t.Fatalf("missing current workspace policy: %v", err)
			}
			if err := change(); err != nil {
				t.Fatal(err)
			}
			changed = true
		}
		handle(w, r)
	})
	w := browserPeerGET(t, p, p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux)), client, path)
	if !changed || w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), private) {
		t.Fatalf("%s after policy change: status %d, changed=%t", path, w.Code, changed)
	}
	p.assertBehind(t)
}

func TestIssueContextDuringPeerLag(t *testing.T) { checkIssueFamilyPeer(t, "context") }
func TestIssueRelatedDuringPeerLag(t *testing.T) { checkIssueFamilyPeer(t, "related") }

func checkIssueFamilyPeer(t *testing.T, route string) {
	t.Helper()
	p := newBrowserPeer(t)
	team := p.data.Teams[0]
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("family-")+"@example.test", "member", team.ID)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.family", "", nil, func(data *domain.Bootstrap) error {
		private := data.Teams[slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == p.private })]
		now := time.Now().UTC()
		root := domain.Issue{ID: "family-root", Identifier: team.Key + "-801", Number: 801, Title: "Root", Team: team, Creator: data.Viewer, State: data.States[0], CreatedAt: now, UpdatedAt: now}
		child, hidden := root, root
		child.ID, child.Identifier, child.Number, child.ParentID = "family-child", team.Key+"-802", 802, &root.ID
		hidden.ID, hidden.Identifier, hidden.Number, hidden.Team = "family-private", private.Key+"-803", 803, private
		root.SubIssueIDs = []string{child.ID, hidden.ID}
		child.SuggestedRelatedIDs = []string{hidden.ID}
		child.Relations = []domain.IssueRelation{{IssueID: child.ID, RelatedIssueID: hidden.ID, Type: "related"}}
		data.Issues = append(data.Issues, root, child, hidden)
		data.Documents = append(data.Documents, domain.Document{ID: "family-document", Title: "Restricted", TeamIDs: []string{private.ID}, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now})
		data.Projects = append(data.Projects, domain.Project{ID: "family-project", Name: "Restricted", TeamIDs: []string{private.ID}})
		data.Documents = append(data.Documents, domain.Document{ID: "timeline-document", Title: "Orchard", TeamIDs: []string{team.ID}, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now})
		data.Projects = append(data.Projects, domain.Project{ID: "timeline-project", Name: "Orchard", TeamIDs: []string{team.ID}})
		if data.Activities == nil {
			data.Activities = map[string][]domain.ActivityEvent{}
		}
		data.Activities[root.ID] = []domain.ActivityEvent{{ID: "family-event", Type: "issue.updated", Actor: data.Viewer, CreatedAt: now, Metadata: domain.ActivityMetadata{"parentBefore": child.ID, "projectBefore": "timeline-project", "parent": child.ID, "documentId": "timeline-document"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := holdBrowserPeer(t, p)
	path := "/api/issue-records/family-root/" + route
	first := checkBrowserPeerPage(t, p, handler, member, path, "family-child", "family-private", "family-project", "family-document")
	handle := p.peer.getIssueRecordRelated
	if route == "context" {
		if !strings.Contains(first.Body.String(), `"parent":"family-child"`) {
			t.Fatal("missing visible activity reference")
		}
		installed := browserPeerGET(t, p, p.host.Config.Handler, member, path)
		type timeline struct {
			Activities json.RawMessage
			Comments   json.RawMessage
		}
		base, pinned := decodeRecorder[timeline](t, installed, 200), decodeRecorder[timeline](t, first, 200)
		if !strings.Contains(string(base.Activities), "timeline-document") || !strings.Contains(string(base.Activities), "timeline-project") ||
			string(base.Activities) != string(pinned.Activities) || string(base.Comments) != string(pinned.Comments) {
			t.Fatal("context history differs from installed response")
		}
		handle = p.peer.getIssueRecordContext
		checkBrowserPeerPage(t, p, handler, member, path+"?commentsCursor=-&activitiesCursor=-", "family-root", "family-private", "family-project", "family-event")
	}
	revokeBrowserPeerRead(t, p, member, user, "/api/issue-records/{id}/"+route, path, handle, "family-child")
}

func TestSemanticSearchDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	team := p.data.Teams[0]
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("search-")+"@example.test", "member", team.ID)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.search", "", nil, func(data *domain.Bootstrap) error {
		private := data.Teams[slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == p.private })]
		now := time.Now().UTC()
		for i := range 42 {
			owner := team
			if i == 41 {
				owner = private
			}
			data.Issues = append(data.Issues, domain.Issue{ID: fmt.Sprintf("orchard-%02d", i), Title: fmt.Sprintf("Orchardneedle %02d", i), Team: owner, Creator: data.Viewer, State: data.States[0], Identifier: fmt.Sprintf("%s-%d", owner.Key, 800+i), Number: 800 + i, CreatedAt: now, UpdatedAt: now})
		}
		data.Projects = append(data.Projects, domain.Project{ID: "orchard-project", Name: "Orchardneedle", TeamIDs: []string{private.ID}})
		data.Documents = append(data.Documents, domain.Document{ID: "orchard-document", Title: "Orchardneedle", TeamIDs: []string{private.ID}, Creator: data.Viewer, CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := holdBrowserPeer(t, p)
	const route = "/api/search/semantic"
	const path = route + "?q=Orchardneedle&sort=title&includeArchived=true&limit=40"
	hidden := []string{"orchard-41", "orchard-project", "orchard-document", p.private}
	first := checkBrowserPeerPage(t, p, handler, member, path, "orchard-00", hidden...)
	page := decodeRecorder[struct {
		NextCursor string
		Total      int
	}](t, first, 200)
	if page.NextCursor == "" || page.Total != 41 {
		t.Fatalf("unexpected first page: %+v", page)
	}
	checkBrowserPeerPage(t, p, handler, member, path+"&cursor="+page.NextCursor, "orchard-40", append(hidden, "orchard-00")...)
	revokeBrowserPeerRead(t, p, member, user, route, path+"&cursor="+page.NextCursor+"&types=issue", p.peer.semanticSearch, "orchard-40")
}

func TestBrowserPeerProjectAccessDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	team := p.data.Teams[0].ID
	guest, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Guest", idgen.New("guest-")+"@example.test", "guest", team)
	inactive, account := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Account", idgen.New("inactive-")+"@example.test", "member", team)
	member, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "member", team)
	project := authRequest[domain.Project](t, p.admin, "POST", p.host.URL+"/api/projects", map[string]any{"name": "Season", "teamIds": []string{team}}, p.data.Workspace.URLKey, 201)
	const pattern = "/api/projects/{id}/updates"
	path := "/api/projects/" + project.ID + "/updates?window=1&limit=20"
	handler := holdBrowserPeer(t, p)
	if w := browserPeerGET(t, p, handler, guest, path); w.Code != 200 || !strings.Contains(w.Body.String(), "authzEpoch") {
		t.Fatalf("guest status %d", w.Code)
	}
	changeBrowserPeerRead(t, p, guest, pattern, path, p.peer.listProjectUpdates, "authzEpoch", func() error {
		return p.repository.SuspendMember(t.Context(), p.data.Workspace.ID, user.ID)
	})
	db := &scaleDatabase{config: p.config}
	sql := db.sqlDB(t)
	defer sql.Close()
	changeBrowserPeerRead(t, p, inactive, pattern, path, p.peer.listProjectUpdates, "authzEpoch", func() error {
		query := "UPDATE auth_users SET active=0 WHERE id=?"
		if strings.HasPrefix(p.config.Driver, "postgres") {
			query = strings.Replace(query, "?", "$1", 1)
		}
		_, err := sql.ExecContext(t.Context(), query, account.ID)
		return err
	})
	// Complete journal coverage after the direct account update.
	if remaining, err := p.repository.RepairRecordJournal(t.Context(), p.data.Workspace.ID); err != nil || remaining {
		t.Fatalf("account journal repair: remaining=%t err=%v", remaining, err)
	}
	changeBrowserPeerRead(t, p, member, pattern, path, p.peer.listProjectUpdates, "authzEpoch", func() error {
		return p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.project_teams", project.ID, nil, func(data *domain.Bootstrap) error {
			for i := range data.Projects {
				if data.Projects[i].ID == project.ID {
					data.Projects[i].TeamIDs = []string{p.private}
					return nil
				}
			}
			return fmt.Errorf("missing project")
		})
	})
}

func TestBrowserPeerRestrictedKeyDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	selected := scaleKey(t, p.scalePlatformFixture, []string{"read"}, []string{p.data.Teams[0].ID})
	const path = "/api/search/semantic?q=orchard&sort=title&includeArchived=true&limit=40&types=issue"
	key := p.data.Workspace.URLKey
	if w := resourceAccessScaleRead(t, p.scalePlatformFixture, nil, selected, "GET", path, key); w.Code != 200 {
		t.Fatalf("installed key read: %d", w.Code)
	}
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	authRequest[domain.Project](t, p.admin, "POST", p.host.URL+"/api/projects", map[string]any{"name": "Orchard", "teamIds": []string{p.data.Teams[0].ID}}, key, 201)
	p.refuseRefresh(t)
	req := httptest.NewRequestWithContext(t.Context(), "GET", p.host.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+selected)
	req.Header.Set("X-Workspace-Key", key)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 503 || w.Header().Get("Retry-After") == "" || strings.Contains(w.Body.String(), "results") {
		t.Fatalf("restricted key read: %d", w.Code)
	}
}

func TestFilteredSemanticSearchWaitsDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	key, team := p.data.Workspace.URLKey, p.data.Teams[0].ID
	issue := authRequest[domain.Issue](t, p.admin, "POST", p.host.URL+"/api/issue-records", map[string]string{"title": "Orchardneedle", "teamId": team}, key, 201)
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	authRequest[domain.Project](t, p.admin, "POST", p.host.URL+"/api/projects", map[string]any{"name": "Pending", "teamIds": []string{team}}, key, 201)
	filter := url.QueryEscape(fmt.Sprintf(`{"and":[{"field":"team","operator":"is","values":[%q]}]}`, team))
	path := "/api/search/semantic?q=Orchardneedle&sort=title&includeArchived=true&filter=" + filter + "&limit=40&types=issue"
	if w := browserPeerGET(t, p, p.host.Config.Handler, p.admin, path); w.Code != 200 || !strings.Contains(w.Body.String(), issue.ID) {
		t.Fatalf("installed search: %d", w.Code)
	}
	p.refuseRefresh(t)
	if w := browserPeerGET(t, p, handler, p.admin, path); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || strings.Contains(w.Body.String(), "results") {
		t.Fatalf("filtered search during install: %d", w.Code)
	}
	p.assertBehind(t)
}

// Change the policy after admission, while the handler still owns its snapshot.
func checkBrowserPanelDelivery(t *testing.T, pattern string, setup func(*testing.T, syncChangesPair) (string, http.HandlerFunc)) {
	t.Helper()
	for _, change := range []string{"retry", "logout", "replacement"} {
		t.Run(change, func(t *testing.T) {
			p := newBrowserPeer(t)
			key := p.data.Workspace.URLKey
			f := initiativeLinkFixture{scalePlatformFixture: p.scalePlatformFixture, key: key}
			_, other := f.join(t, "Other", "member", p.data.Teams[0].ID)
			installBrowserPrincipals(t, p)
			path, handle := setup(t, p)
			newHandler(p.peer)
			if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			holdRouteRefresh(t, p.peer, key)
			calls := 0
			mux := http.NewServeMux()
			mux.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Context().Value(issueReadSnapshotKey{}) == nil {
					t.Fatal("missing browser snapshot")
				}
				if calls == 1 {
					if change == "logout" {
						if err := p.repository.Logout(t.Context(), sessionTokenOf(t, p.admin, p.host.URL)); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, other.ID, "admin"); err != nil {
							t.Fatal(err)
						}
						if change == "replacement" {
							replacePeerWorkspace(t, f)
						}
					}
				}
				handle(w, r)
			})
			handler := p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux))
			w := browserPeerGET(t, p, handler, p.admin, path)
			if change == "retry" {
				if calls != 2 || w.Code != http.StatusOK {
					t.Fatalf("retry calls=%d status=%d", calls, w.Code)
				}
			} else if calls != 1 || w.Code != http.StatusForbidden {
				t.Fatalf("delivery calls=%d status=%d", calls, w.Code)
			}
		})
	}
}
