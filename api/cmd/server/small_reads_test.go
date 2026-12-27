package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func seedSmallRead(t *testing.T, f initiativeLinkFixture, edit func(*domain.Bootstrap)) {
	t.Helper()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.small_read", "", nil, func(data *domain.Bootstrap) error {
		edit(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func smallReadGET(t *testing.T, f initiativeLinkFixture, path, want string) {
	t.Helper()
	const size = 12
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		now := time.Now().UTC()
		for i := range size {
			id := fmt.Sprintf("%s%d", unrelatedReviewPrefix, i)
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("SMALL-%d", i+1), Title: id, Team: data.Teams[0], State: data.States[0], Creator: f.data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: f.data.Viewer, Version: 1, CreatedAt: now}}
		}
	})
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	db := openOutageVerificationDB(t, config)
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := reviewEditRead{"SELECT id FROM " + table + " workspace_key=?", []any{f.key}}
		if n := read.unrelatedRows(t, db, config.Driver); n != size {
			t.Fatalf("seeded %d rows in %s", n, table)
		}
	}
	var mu sync.Mutex
	var reads []reviewEditRead
	var statements int
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		statements++
		q = strings.TrimSpace(q)
		if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) && (strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
			reads = append(reads, reviewEditRead{q, slices.Clone(args)})
		}
	})
	w := f.serve(ctx, f.admin, "", http.MethodGet, path, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
		t.Fatalf("GET %s: %d, missing %q", path, w.Code, want)
	}
	mu.Lock()
	total, observed := statements, slices.Clone(reads)
	mu.Unlock()
	var issues, content, locks int
	for _, read := range observed {
		n := read.unrelatedRows(t, db, config.Driver)
		if strings.Contains(read.query, " workspace_content_records ") {
			content += n
		} else {
			issues += n
		}
		if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
			locks += n
		}
	}
	t.Logf("%s statements=%d issue/content selects=%d unrelated issues=%d content=%d locked=%d", config.Driver, total, len(observed), issues, content, locks)
	if total == 0 || issues+content != 0 {
		t.Error("want observed SQL with zero unrelated rows")
	}
}

func smallReadRequest(t *testing.T, f initiativeLinkFixture, user domain.User, team, path string) *http.Request {
	t.Helper()
	ctx := context.WithValue(workspaceFixtureContext(t.Context()), authUserContextKey{}, user)
	if team != "" {
		ctx = context.WithValue(ctx, apiKeyContextKey{}, domain.APIKey{Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{team}})
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	r.Header.Set("X-Workspace-Key", f.key)
	return r
}

func compareSmallRead(t *testing.T, got, want *httptest.ResponseRecorder) {
	t.Helper()
	decode := func(w *httptest.ResponseRecorder) any {
		var value any
		if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		if obj, ok := value.(map[string]any); ok {
			delete(obj, "requestId")
		}
		return value
	}
	if got.Code != want.Code || !reflect.DeepEqual(decode(got), decode(want)) {
		t.Errorf("response differs from full projection: got %d %s, want %d %s", got.Code, got.Body, want.Code, want.Body)
	}
}

func seedDeliveryHistory(t *testing.T, f initiativeLinkFixture, recipient domain.User) {
	public, private := f.issueOf(t, f.public), f.issueOf(t, f.private)
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		now := time.Now().UTC()
		for i, issue := range []string{public, private, public, public, public} {
			id := fmt.Sprintf("notice-%d", i)
			n := domain.Notification{ID: id, RecipientID: recipient.ID, Type: "comment", Category: "comments", SourceType: "issue", SourceID: issue, IssueID: issue, Actor: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
			switch i {
			case 2:
				n.ArchivedAt = &now
			case 3:
				n.DeletedAt = &now
			case 4:
				n.ID, n.RecipientID = unrelatedReviewPrefix+"notice", "another-user"
			}
			data.Notifications = append(data.Notifications, n)
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery-" + n.ID, NotificationID: n.ID, RecipientID: n.RecipientID, Channel: "desktop", Status: "delivered", CreatedAt: now.Add(time.Duration(i%2) * time.Second), UpdatedAt: now})
		}
	})
}

func TestDeliveryHistoryScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedDeliveryHistory(t, f, f.data.Viewer)
	smallReadGET(t, f, "/api/notification-deliveries", "delivery-notice-0")
}

func TestDeliveryHistoryDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, member := f.join(t, "Reader", "member", f.public)
	seedDeliveryHistory(t, f, member)
	for _, team := range []string{"", f.public} {
		r := smallReadRequest(t, f, member, team, "/api/notification-deliveries")
		data := f.service.workspaceData(r)
		hidden, err := f.service.hiddenNotifications(r)
		if err != nil {
			t.Fatal(err)
		}
		items := []domain.NotificationDelivery{}
		for _, d := range data.NotificationDeliveries {
			if d.RecipientID == member.ID && !hidden.ids[d.NotificationID] {
				items = append(items, d)
			}
		}
		slices.SortFunc(items, func(a, b domain.NotificationDelivery) int { return b.CreatedAt.Compare(a.CreatedAt) })
		got, want := httptest.NewRecorder(), httptest.NewRecorder()
		writeJSON(want, 200, items)
		f.service.listNotificationDeliveries(got, r)
		compareSmallRead(t, got, want)
		if !strings.Contains(got.Body.String(), "delivery-notice-2") || !strings.Contains(got.Body.String(), "delivery-notice-3") || team == "" && strings.Contains(got.Body.String(), "delivery-notice-1") {
			t.Error("wrong archive or private team visibility")
		}
	}
}

// The handler uses the path values for lookup. An unclassified URL keeps
// workspaceData on the full projection for the reference response.
func compareMetadataGET(t *testing.T, f initiativeLinkFixture, handler http.HandlerFunc, user domain.User, team, path, id string, status int) {
	t.Helper()
	r := smallReadRequest(t, f, user, team, path)
	r.SetPathValue("id", id)
	legacy := r.Clone(r.Context())
	legacy.URL.Path = "/api/full-projection"
	got, want := httptest.NewRecorder(), httptest.NewRecorder()
	handler(want, legacy)
	handler(got, r)
	if want.Code != status {
		t.Fatalf("full projection for %s: %d, want %d", path, want.Code, status)
	}
	compareSmallRead(t, got, want)
}

func seedSmallCapacity(t *testing.T, f initiativeLinkFixture) {
	completed := capacityCycle("small-previous", 1, "completed")
	current := capacityCycle("small-current", 2, "current")
	private := capacityCycle("small-private", 3, "current")
	completed.TeamID, current.TeamID, private.TeamID = f.public, f.public, f.private
	override := 42
	current.CapacityOverride = &override
	current.CapacityByMember = map[string]map[string]int{f.data.Viewer.ID: {"mon": 5, current.StartsAt.Format("2006-01-02"): 3}}
	other := capacityCycle(unrelatedReviewPrefix+"cycle", 1, "completed")
	other.TeamID = f.private
	issue, unrelated := f.issueOf(t, f.public), f.issueOf(t, f.private)
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		data.Cycles = []domain.Cycle{completed, current, private, other}
		outside, err := issueByID(data, unrelated)
		otherState := firstStateOfType(data, f.private, "completed")
		if err != nil || otherState == nil {
			t.Fatal("missing other team's issue or state")
		}
		outside.State, outside.CycleID = *otherState, &other.ID
		target, err := issueByID(data, issue)
		state := firstStateOfType(data, f.public, "completed")
		if err != nil || state == nil {
			t.Fatal("missing completed state or issue")
		}
		target.State, target.CycleID = *state, &completed.ID
	})
}

func TestCycleCapacityScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedSmallCapacity(t, f)
	smallReadGET(t, f, "/api/cycles/small-current/capacity", `"capacity":42`)
}

func TestCycleCapacityDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, member := f.join(t, "Reader", "member", f.public)
	seedSmallCapacity(t, f)
	for _, tc := range []struct {
		user     domain.User
		team, id string
		status   int
	}{
		{member, "", "small-current", 200}, {member, "", "small-previous", 200}, {member, "", "small-private", 404},
		{f.data.Viewer, f.public, "small-current", 200}, {f.data.Viewer, f.public, "small-private", 404}, {f.data.Viewer, "", "missing", 404},
	} {
		compareMetadataGET(t, f, f.service.getCycleCapacity, tc.user, tc.team, "/api/cycles/"+tc.id+"/capacity", tc.id, tc.status)
	}
}

func seedSmallTemplates(t *testing.T, f initiativeLinkFixture) {
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		data.IssueTemplates = []domain.IssueTemplate{
			{ID: "common", Name: "Common", Scope: "workspace"},
			{ID: "private-default", Name: "Private default", TeamID: f.private, Scope: "workspace"},
			{ID: "narrow", Name: "Narrow", Scope: "workspace", VisibilityTeamID: f.public},
			{ID: "team-only", Name: "Team", Scope: "team", TeamID: f.public},
			{ID: "private-only", Name: "Private", Scope: "team", TeamID: f.private},
		}
	})
}

func TestWorkspaceTemplateScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedSmallTemplates(t, f)
	smallReadGET(t, f, "/api/issue-templates", `"id":"common"`)
}

func TestWorkspaceTemplateDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, guest := f.join(t, "Guest", "guest", f.public)
	seedSmallTemplates(t, f)
	for _, user := range []domain.User{f.data.Viewer, guest} {
		for _, team := range []string{"", f.public} {
			compareMetadataGET(t, f, f.service.listWorkspaceIssueTemplates, user, team, "/api/issue-templates", "", 200)
		}
	}
}

func TestTeamTemplateScope(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedSmallTemplates(t, f)
	smallReadGET(t, f, "/api/teams/"+f.public+"/templates", `"id":"narrow"`)
}

func TestTeamTemplateDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	_, member := f.join(t, "Reader", "member", f.public)
	seedSmallTemplates(t, f)
	for _, user := range []domain.User{f.data.Viewer, member} {
		for _, id := range []string{f.public, f.private} {
			for _, team := range []string{"", f.public} {
				compareMetadataGET(t, f, f.service.listIssueTemplates, user, team, "/api/teams/"+id+"/templates", id, 200)
			}
		}
	}
}

func smallReadMux(s *server) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/cycles/{id}/capacity", s.getCycleCapacity)
	mux.HandleFunc("GET /api/issue-templates", s.listWorkspaceIssueTemplates)
	mux.HandleFunc("GET /api/teams/{id}/templates", s.listIssueTemplates)
	mux.HandleFunc("GET /api/notification-deliveries", s.listNotificationDeliveries)
	return mux
}

func TestSmallReadRouteParity(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, memberUser := f.join(t, "Member", "member", f.public)
	inside, privateUser := f.join(t, "Inside", "member", f.public, f.private)
	guest, guestUser := f.join(t, "Guest", "guest", f.public)
	outsider, _ := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Outside", f.key+"-outside@example.test")
	selected := scaleKey(t, f.scalePlatformFixture, []string{"read"}, []string{f.public})

	// Keep an independent copy at the revision before the new rows.
	stale, err := store.OpenDatabase(platformDatabaseFixtureScaleDatabaseConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Close()
	seedSmallCapacity(t, f)
	seedSmallTemplates(t, f)
	seedDeliveryHistory(t, f, f.data.Viewer)
	public, private := f.issueOf(t, f.public), f.issueOf(t, f.private)
	seedSmallRead(t, f, func(data *domain.Bootstrap) {
		now := time.Now().UTC()
		for _, user := range []domain.User{memberUser, privateUser, guestUser} {
			for _, issue := range []string{public, private} {
				id := user.ID + "-" + issue
				data.Notifications = append(data.Notifications, domain.Notification{ID: id, RecipientID: user.ID, Type: "comment", Category: "comments", SourceType: "issue", SourceID: issue, IssueID: issue, Actor: f.data.Viewer, CreatedAt: now, UpdatedAt: now})
				data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery-" + id, NotificationID: id, RecipientID: user.ID, Channel: "desktop", Status: "delivered", CreatedAt: now, UpdatedAt: now})
			}
		}
	})

	// Use the literal authorizer's paged handoff for the unscoped handler.
	// The routed request must obtain the same data after bounded authorization.
	ctx, scope := store.WithColdScope(t.Context(), "small read reference")
	defer scope.Close()
	view, err := f.repository.ColdRequestView(ctx, f.key)
	if err != nil || view.BoundedMetadataEnabled() {
		t.Fatalf("reference workspace: %v", err)
	}
	literal := &server{store: view}
	mux := smallReadMux(f.service)
	unscoped := literal.authenticate(mux)
	routed := f.service.withColdMetadataRouteMux(mux, f.service.authenticate(mux))
	read := func(h http.Handler, client *http.Client, token, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, f.host.URL+path, nil)
		req.Header.Set("X-Workspace-Key", f.key)
		if client != nil {
			for _, cookie := range client.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	paths := []string{"/api/cycles/small-current/capacity", "/api/issue-templates", "/api/teams/" + f.public + "/templates",
		"/api/notification-deliveries", "/api/cycles/small-private/capacity", "/api/teams/" + f.private + "/templates"}
	for _, tc := range []struct {
		name   string
		client *http.Client
		token  string
	}{
		{"member", member, ""}, {"private", inside, ""}, {"outsider", outsider, ""}, {"guest", guest, ""}, {"selected", nil, selected},
	} {
		for _, path := range paths {
			t.Run(tc.name+path, func(t *testing.T) {
				want := read(unscoped, tc.client, tc.token, path)
				got := read(routed, tc.client, tc.token, path)
				compareSmallRead(t, got, want)
				if tc.client == outsider && got.Code != http.StatusForbidden {
					t.Errorf("outsider status %d", got.Code)
				}
				if tc.client == inside || tc.client == member && path == "/api/cycles/small-current/capacity" || tc.token != "" && path == "/api/notification-deliveries" {
					if got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) == "[]" {
						t.Errorf("expected visible data, status %d", got.Code)
					}
				}
			})
		}
	}

	// Both admissions must report a failed refresh while the copy stays behind.
	peer := &server{store: stale, coordinator: f.service.coordinator}
	if state, err := stale.WorkspacePeerState(t.Context(), f.key); err != nil || state.Current {
		t.Fatalf("expected peer lag: current=%t err=%v", state.Current, err)
	}
	if _, err := peer.coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(f.key)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	peer.workspaceVersions.loading = map[string]*workspaceReload{f.key: {done: done, err: store.ErrDatabaseUnavailable}}
	peerMux := smallReadMux(peer)
	hot := peer.authenticate(peerMux)
	cold := peer.withColdMetadataRouteMux(peerMux, hot)
	for _, path := range paths {
		t.Run("lag"+path, func(t *testing.T) {
			want := read(cold, inside, "", path)
			got := read(hot, inside, "", path)
			compareSmallRead(t, got, want)
			if got.Code != http.StatusServiceUnavailable {
				t.Errorf("lagging peer status %d", got.Code)
			}
		})
	}
}

func TestSmallReadProjectionRefusal(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedSmallCapacity(t, f)
	mux := smallReadMux(f.service)
	handler := f.service.withColdMetadataRouteMux(mux, mux)
	ctx := context.WithValue(t.Context(), authUserContextKey{}, f.data.Viewer)
	ctx = context.WithValue(ctx, apiKeyContextKey{}, domain.APIKey{Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}})
	f.repository.SetLegacyViewQueueForTesting(0, time.Second)
	defer f.repository.SetLegacyViewQueueForTesting(64, 15*time.Second)
	defer f.repository.HoldLegacyViewLaneForTesting()()
	for _, path := range []string{"/api/cycles/small-current/capacity", "/api/issue-templates", "/api/teams/" + f.public + "/templates", "/api/notification-deliveries"} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		req.Header.Set("X-Workspace-Key", f.key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s: refused projection status %d, retry %q", path, w.Code, w.Header().Get("Retry-After"))
		}
	}
}
