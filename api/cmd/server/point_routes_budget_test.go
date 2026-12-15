package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScaleExtendedPointRoutesBudget(t *testing.T) {
	documentReadAuthorityEnv(t)
	// CI's fixture growth and reload can take a minute, making only the
	// large cold request touch the session (14 SQL statements vs 13). Make
	// every request pay for the touch so both measurements use the same path.
	t.Setenv("FLOW_SESSION_TOUCH_INTERVAL", "0")

	database := newScaleDatabase(t)
	repo, workspace := database.repo, database.key
	viewer := database.users[0]
	_, token, err := repo.Login(t.Context(), viewer.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	const docID, issueID, projectID = "point-routes-document", "point-routes-issue", "point-routes-project"
	var team domain.Team
	const bearer = "flow-point-budget-credential"
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "point_routes.budget_seed", "", nil, func(data *domain.Bootstrap) error {
		team = data.Teams[0]
		data.Documents = append(data.Documents, domain.Document{ID: docID, Title: "Point document", Creator: viewer, TeamIDs: []string{team.ID}, SubscriberIDs: []string{database.users[1].ID}})
		data.Issues = append(data.Issues, domain.Issue{ID: issueID, Identifier: "PNT-301", Title: "Point issue", Creator: viewer, Team: team, State: domain.WorkflowState{Type: "backlog"}})
		data.Projects = []domain.Project{{ID: projectID, Name: "Point project", TeamIDs: []string{team.ID}}}
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "point-initiative", ProjectIDs: []string{projectID}})
		data.Customers = append(data.Customers, domain.Customer{ID: "point-customer"})
		data.Releases = append(data.Releases, domain.Release{ID: "point-release", ProjectIDs: []string{projectID}})
		data.SavedViews = append(data.SavedViews, domain.SavedView{ID: "point-view", Scope: "personal", OwnerID: viewer.ID})
		data.APIKeys = append(data.APIKeys, domain.APIKey{ID: "point-task-key", CreatorID: viewer.ID, SecretHash: secretHash(bearer), Scopes: []string{"read"}, TeamRestriction: "all"})
		data.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, TriageEnabled: true}
		data.WorkspaceSettings.FeatureFlags["triage-intelligence"] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Measure point reads from an installed SQL generation at both sizes.
	if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	service := &server{store: view, realtime: newTestRealtimeHub(t)}
	// Exercise the accepted response without running generation during the
	// authorization measurement.
	service.triageRuns.Store(triageRunKey(workspace, issueID), struct{}{})
	handler := newTestHandler(t, service)
	counts := store.CountMetadataReadsForTesting()
	requests := []struct {
		name, method, path, body string
		status                   int
		minimal                  bool
	}{
		{"project detail", "GET", "/api/projects/" + projectID, "", 200, false},
		{"project updates", "GET", "/api/projects/" + projectID + "/updates", "", 200, false},
		{"project history", "GET", "/api/projects/" + projectID + "/history", "", 200, false},
		{"issue labels", "GET", "/api/issue-labels?first=10", "", 200, false},
		{"issue presence", "POST", "/api/realtime/presence", `{"clientId":"point-issue","issueId":"` + issueID + `"}`, 204, true},
		{"document presence roster", "POST", "/api/realtime/presence", `{"clientId":"point-document","documentId":"` + docID + `"}`, 200, false},
		{"project recent", "POST", "/api/recent", `{"type":"project","id":"` + projectID + `"}`, 204, false},
		{"document recent", "POST", "/api/recent", `{"type":"document","id":"` + docID + `"}`, 204, false},
		{"issue recent", "POST", "/api/recent", `{"type":"issue","id":"` + issueID + `"}`, 204, false},
		{"member recent", "POST", "/api/recent", `{"type":"member","id":"` + database.users[1].ID + `"}`, 204, false},
		{"initiative recent", "POST", "/api/recent", `{"type":"initiative","id":"point-initiative"}`, 204, false},
		{"customer recent", "POST", "/api/recent", `{"type":"customer","id":"point-customer"}`, 204, false},
		{"release recent", "POST", "/api/recent", `{"type":"release","id":"point-release"}`, 204, false},
		{"view recent", "POST", "/api/recent", `{"type":"view","id":"point-view"}`, 204, false},
		{"attachment authorization", "POST", "/api/documents/" + docID + "/attachments", "", 204, false},
		{"trash authorization and recipients", "DELETE", "/api/documents/" + docID, "", 204, false},
		{"triage read", "GET", "/api/issue-records/PNT-301/suggestions", "", 200, false},
		{"triage refresh", "POST", "/api/issue-records/PNT-301/suggestions/refresh", "", 202, false},
		{"agent task poll", "GET", "/api/agent-tasks?issueId=" + issueID, "", 200, false},
		{"agent task bearer poll", "GET", "/api/agent-tasks?issueId=" + issueID, "", 200, false},
	}
	type routeCost struct {
		sql     int
		decoded int64
		loads   int64
	}
	measure := func(labelsOnly bool) []routeCost {
		t.Helper()
		cost := make([]routeCost, len(requests))
		for index, request := range requests {
			if labelsOnly != (request.name == "issue labels") {
				continue
			}
			r := httptest.NewRequest(request.method, request.path, bytes.NewBufferString(request.body))
			r.Header.Set("X-Workspace-Key", workspace)
			r.Header.Set("X-Flow-Issue-Collection", "paged")
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
			if request.name == "agent task bearer poll" {
				r.Header.Set("Authorization", "Bearer "+bearer)
			}
			if request.minimal {
				r.Header.Set("X-Flow-Presence", "minimal")
			}
			r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) {
				cost[index].sql++
				var pcs [64]uintptr
				frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
				for {
					frame, more := frames.Next()
					for _, function := range []string{".projectBootstrapForUser", ".workspaceMemberDirectory", ".ViewerProjectionScope", ".ListMembers", ".ListTeamMembers"} {
						if strings.HasSuffix(frame.Function, function) {
							t.Errorf("%s used %s", request.name, function)
						}
					}
					if !more {
						break
					}
				}
			}))
			w := httptest.NewRecorder()
			before, loads, start := counts(), store.ResourceDirectoryLoadsForTesting(), time.Now()
			if strings.HasPrefix(request.name, "attachment") || strings.HasPrefix(request.name, "trash") {
				service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if request.method == "DELETE" {
						directory, err := service.documentTrashRecipients(r.Context(), database.workspaceID, viewer.ID, []string{database.users[1].ID})
						if err != nil || len(directory.users) != 1 {
							t.Errorf("trash subscriber count=%d: %v", len(directory.users), err)
						}
					}
					w.WriteHeader(http.StatusNoContent)
				})).ServeHTTP(w, r)
			} else {
				handler.ServeHTTP(w, r)
			}
			cost[index].decoded = counts().DecodedBytes - before.DecodedBytes
			cost[index].loads = store.ResourceDirectoryLoadsForTesting() - loads
			if w.Code != request.status || view.MetadataWorkUsedForTesting() != 0 {
				t.Fatalf("%s status=%d, work=%d: %.250s", request.name, w.Code, view.MetadataWorkUsedForTesting(), w.Body)
			}
			t.Logf("%s: %d SQL, %d decoded bytes, %s", request.name, cost[index].sql, cost[index].decoded, time.Since(start).Round(time.Microsecond))
		}
		return cost
	}
	// Other routes can commit writes. Measure the label index on two reads
	// of the same generation at each size.
	smallLabels := measure(true)
	smallWarm := measure(true)
	small := measure(false)
	seedPointAuthorizationBudget(t, database, team)
	if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	largeLabels := measure(true)
	largeWarm := measure(true)
	large := measure(false)
	for i, request := range requests {
		if request.name == "issue labels" {
			// A new frame builds the count index from project headers. A
			// reused frame reads the page and the team and team-settings
			// headers, including the default settings in the SQL generation.
			const teamHeaders = 20 * 512
			const projectHeaders = 2000 * 192
			if largeLabels[i].sql != smallLabels[i].sql || largeWarm[i].sql != smallWarm[i].sql ||
				largeLabels[i].loads != smallLabels[i].loads || largeWarm[i].loads != smallWarm[i].loads || largeLabels[i].loads > 10 ||
				largeLabels[i].decoded > smallLabels[i].decoded+teamHeaders+projectHeaders || largeWarm[i].decoded > smallWarm[i].decoded+teamHeaders {
				t.Errorf("issue label page exceeded its budget: cold=%+v/%+v warm=%+v/%+v", smallLabels[i], largeLabels[i], smallWarm[i], largeWarm[i])
			}
			continue
		}
		if small[i].sql != large[i].sql || small[i].decoded < large[i].decoded {
			t.Errorf("%s grew with workspace size: small=%+v large=%+v", request.name, small[i], large[i])
		}
	}
}

func TestRecentStalePointBudget(t *testing.T) {
	documentReadAuthorityEnv(t)
	db := newScaleDatabase(t)
	viewer := db.users[0]
	_, token, err := db.repo.Login(t.Context(), viewer.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.repo.BoundedMetadataViewForTesting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := view.ReloadWorkspace(t.Context(), db.key); err != nil {
		t.Fatal(err)
	}
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.recent_grow", "", nil, func(data *domain.Bootstrap) error {
		for i := range 1000 {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("project_%d", i)})
			data.Documents = append(data.Documents, domain.Document{ID: fmt.Sprintf("document_%d", i), Creator: viewer})
		}
		data.Documents = append(data.Documents, domain.Document{ID: "document_new", Creator: viewer, TeamIDs: []string{data.Teams[0].ID}})
		data.Projects = append(data.Projects, domain.Project{ID: "project_new", TeamIDs: []string{data.Teams[0].ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	handler := newTestHandler(t, &server{store: view, realtime: newTestRealtimeHub(t)})
	for _, kind := range []string{"document", "project"} {
		req := httptest.NewRequest("POST", "/api/recent", strings.NewReader(fmt.Sprintf(`{"type":"%s","id":"%s_new"}`, kind, kind)))
		req.Header.Set("X-Workspace-Key", db.key)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		selects := 0
		req = req.WithContext(store.WithSQLStatementObserver(req.Context(), func(query string) {
			if strings.Contains(query, "workspace_metadata_records") && strings.Contains(query, "SELECT") {
				selects++
			}
		}))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		t.Logf("%s metadata selects: %d", kind, selects)
		if w.Code != 204 || selects == 0 || selects > 12 || view.MetadataWorkUsedForTesting() != 0 {
			t.Errorf("%s stale visit: HTTP %d %.200s, selects=%d work=%d", kind, w.Code, w.Body, selects, view.MetadataWorkUsedForTesting())
		}
	}
}
