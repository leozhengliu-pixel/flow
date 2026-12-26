package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const projectEditBudgetTarget = "project_edit-budget-target"

func projectEditBudgetFixture(t *testing.T, users, projects int) (*store.SQLiteStore, string, func(string, string) *http.Request) {
	t.Helper()
	return projectEditBudgetFixtureLedBy(t, users, projects, false)
}

// projectEditBudgetFixtureLedBy seeds the projects led by the member instead
// of the owner (the requests' actor) when memberLeads is set.
func projectEditBudgetFixtureLedBy(t *testing.T, users, projects int, memberLeads bool) (*store.SQLiteStore, string, func(string, string) *http.Request) {
	t.Helper()

	t.Setenv("FLOW_METADATA_WORK_BYTES", "2147483648")
	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "0")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "mysql" {
		setFixtureCapture(t, &config, store.RecordJournalCaptureApplication)
	}
	legacy, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	resources := platformDatabaseFixtureScaleTrackResources(t, legacy)
	accounts := &scaleDatabase{repo: legacy}
	owner := accounts.register(t, "Project edit budget owner")
	resources.users = append(resources.users, owner)
	_, token, err := legacy.Login(t.Context(), owner.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	workspace := idgen.New("edit-budget-")
	created, err := legacy.CreateWorkspace(store.ContextWithActor(t.Context(), owner), "Project edit budget", workspace, "us")
	if err != nil {
		t.Fatal(err)
	}
	resources.workspaces = append(resources.workspaces, workspace)
	member := accounts.register(t, "Project edit budget member")
	resources.users = append(resources.users, member)
	invite, err := legacy.Invite(t.Context(), created.Workspace.ID, owner.ID, member.Email, "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.AcceptInvitation(t.Context(), invite.Token, member.ID); err != nil {
		t.Fatal(err)
	}
	avatar := "https://example.test/avatar?size=80&version=" + strings.Repeat("a", 3200)
	status := domain.ProjectStatus{ID: "edit-budget-status", Name: "Started", Type: "started"}
	if err := legacy.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.project_edit_budget_seed", "", nil, func(data *domain.Bootstrap) error {
		data.ProjectStatuses = append(data.ProjectStatuses, status)
		for i := len(data.Users); i < users; i++ {
			id := fmt.Sprintf("edit-budget-user-%04d", i)
			data.Users = append(data.Users, domain.User{ID: id, Name: id, DisplayName: id, Email: id + "@example.test", AvatarURL: avatar, Active: true})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bounded, err := legacy.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := bounded.ReloadWorkspace(t.Context(), workspace); err != nil {
		t.Fatal(err)
	}
	description := strings.Repeat("Unrelated project description.\n", 256)
	history := []domain.ProjectProgressHistoryPoint{{Date: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}}
	rows := make([]domain.Project, projects)
	lead := &owner
	if memberLeads {
		lead = &member
	}
	for i := range rows {
		rows[i] = domain.Project{
			ID: fmt.Sprintf("edit-budget-project-%04d", i), Name: "Budget project", Description: description,
			TeamIDs: []string{created.Teams[0].ID}, Status: created.ProjectStatuses[0], Lead: lead,
			ProgressHistory: history, ScopeHistory: history,
		}
	}
	rows[len(rows)-1].ID = projectEditBudgetTarget
	if err := bounded.SeedDocumentBudgetProjectsForTesting(t.Context(), workspace, rows); err != nil {
		t.Fatal(err)
	}
	request := func(method, body string) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), method, "/api/projects/"+projectEditBudgetTarget, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", workspace)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		return r
	}
	return bounded, member.ID, request
}

func projectEditBudgetHandler(repo *store.SQLiteStore) http.Handler {
	service := &server{store: repo, realtime: newRealtimeHub()}
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/projects/{id}", service.updatePortfolioProject)
	mux.HandleFunc("GET /api/projects/{id}", service.getProjectRecord)
	handler := apiErrorEnvelope(service.withColdMetadataRouteMux(mux, service.authenticate(mux)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, closeOutput := beginRequestResourceReads(r)
		defer closeOutput()
		handler.ServeHTTP(w, r)
	})
}

func TestScaleProjectSummaryWithLargeUserDirectory(t *testing.T) {
	// With the complete directory selected, the typed user records exceed
	// the 2 MiB scoped input allowance before the callback can edit a project.
	repo, _, request := projectEditBudgetFixture(t, 300, 1)
	handler := projectEditBudgetHandler(repo)
	for _, step := range []struct{ method, body, description string }{
		{http.MethodPatch, `{"summary":"Saved summary"}`, ""},
		{http.MethodGet, "", ""},
		{http.MethodPatch, `{"description":"Saved description"}`, "Saved description"},
		{http.MethodGet, "", "Saved description"},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, request(step.method, step.body))
		if w.Code != http.StatusOK {
			t.Fatalf("%s returned %d Retry-After=%q: %.300s", step.method, w.Code, w.Header().Get("Retry-After"), w.Body.String())
		}
		var project domain.Project
		if err := json.Unmarshal(w.Body.Bytes(), &project); err != nil || project.Summary != "Saved summary" {
			t.Fatalf("%s did not return the saved summary: %q, %v", step.method, project.Summary, err)
		}
		if step.description != "" && project.Description != step.description {
			t.Fatalf("%s did not return the saved description", step.method)
		}
	}
}

func TestScaleProjectEditBudget(t *testing.T) {
	// Count the session activity write on every request in both fixtures.
	t.Setenv("FLOW_SESSION_TOUCH_INTERVAL", "0")
	edits := []struct{ name, body string }{
		{"summary", `{"summary":"New summary"}`},
		{"description", `{"description":"New description"}`},
		{"name", `{"name":"Renamed project"}`},
		{"icon", `{"icon":"Rocket"}`},
		{"color", `{"color":"#ff0000"}`},
		{"priority", `{"priority":1}`},
		{"position", `{"position":2.5}`},
		{"health", `{"health":"atRisk"}`},
		{"target-date", `{"targetDate":"2027-01-01"}`},
		{"target-date-resolution", `{"targetDateResolution":"month"}`},
		{"start-date", `{"startDate":"2026-11-12"}`},
		{"start-date-resolution", `{"startDateResolution":"month"}`},
		{"status", `{"statusId":"edit-budget-status"}`},
		{"lead", `{"leadId":"$member"}`},
		{"members", `{"memberIds":["$member"]}`},
	}
	type cost struct {
		sql, work      int
		spool, decoded int64
		elapsed        time.Duration
	}
	counts := store.CountMetadataReadsForTesting()
	measure := func(t *testing.T, users, projects int) []cost {
		repo, member, request := projectEditBudgetFixture(t, users, projects)
		handler := projectEditBudgetHandler(repo)
		var project domain.Project
		call := func(method, body string) cost {
			t.Helper()
			r := request(method, body)
			w := httptest.NewRecorder()
			var sample cost
			r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { sample.sql++ }))
			// The typed publication check reads every project. Only tests run it.
			before, checks := counts(), store.AggregateCheckSpoolBytesForTesting()
			repo.MetadataWorkPeakForTesting()
			start := time.Now()
			handler.ServeHTTP(w, r)
			sample.elapsed = time.Since(start)
			after := counts()
			sample.spool = after.SpoolBytes - before.SpoolBytes - (store.AggregateCheckSpoolBytesForTesting() - checks)
			sample.decoded = after.DecodedBytes - before.DecodedBytes
			sample.work = repo.MetadataWorkPeakForTesting()
			if w.Code != http.StatusOK {
				t.Fatalf("%s %.60s returned %d: %.300s", method, body, w.Code, w.Body.String())
			}
			project = domain.Project{}
			if err := json.Unmarshal(w.Body.Bytes(), &project); err != nil {
				t.Fatal(err)
			}
			if used := repo.MetadataWorkUsedForTesting(); used != 0 {
				t.Fatalf("request retained %d work bytes", used)
			}
			return sample
		}
		call(http.MethodGet, "")
		var results []cost
		for _, edit := range edits {
			results = append(results, call(http.MethodPatch, strings.ReplaceAll(edit.body, "$member", member)))
		}
		return results
	}
	var small, large []cost
	if !t.Run("small", func(t *testing.T) { small = measure(t, 2, 1) }) ||
		!t.Run("large", func(t *testing.T) { large = measure(t, 300, 2000) }) || len(small) == 0 || len(large) == 0 {
		return
	}
	for i, edit := range edits {
		a, b := small[i], large[i]
		t.Logf("%s, 2 -> 300 users and 1 -> 2000 projects: SQL %d -> %d, work %d -> %d, spool bytes %d -> %d, decoded bytes %d -> %d, time %s -> %s",
			edit.name, a.sql, b.sql, a.work, b.work, a.spool, b.spool, a.decoded, b.decoded, a.elapsed.Round(time.Millisecond), b.elapsed.Round(time.Millisecond))
		if b.sql != a.sql || b.decoded > a.decoded+32<<10 || b.work > a.work+1<<20 || b.spool > a.spool+256<<10 {
			t.Errorf("%s used more work with unrelated users and projects", edit.name)
		}
	}
}

// An actor whose account profile differs from their workspace user record
// replaces that record with their first write. The write must not refresh
// and compare every record of the workspace (70 MB of spool for 2000
// projects). When the actor leads the other projects, the project index's
// display check stops at the first project that now shows the actor's old
// record, so the write is bounded by the edited project. When nobody's
// display changes (member-leads), that check still reads each project's lead
// once (logged, not asserted): bounding it needs a lead/creator index on the
// project index.
func TestScaleProjectEditByChangedActor(t *testing.T) {
	t.Setenv("FLOW_SESSION_TOUCH_INTERVAL", "0")
	counts := store.CountMetadataReadsForTesting()
	type cost struct{ spool, decoded int64 }
	measure := func(t *testing.T, projects int, memberLeads bool) cost {
		repo, member, request := projectEditBudgetFixtureLedBy(t, 2, projects, memberLeads)
		handler := projectEditBudgetHandler(repo)
		workspace := request(http.MethodGet, "").Header.Get("X-Workspace-Key")
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.changed_actor", "", nil, func(data *domain.Bootstrap) error {
			for i := range data.Users {
				if data.Users[i].ID != member {
					data.Users[i].JobTitle = "Changed outside the account"
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var sample cost
		for _, step := range []struct{ method, body string }{
			{http.MethodPatch, `{"summary":"Changed actor summary"}`},
			{http.MethodGet, ""},
		} {
			w := httptest.NewRecorder()
			before, checks := counts(), store.AggregateCheckSpoolBytesForTesting()
			handler.ServeHTTP(w, request(step.method, step.body))
			after := counts()
			if step.method == http.MethodPatch {
				checks = store.AggregateCheckSpoolBytesForTesting() - checks
				sample = cost{after.SpoolBytes - before.SpoolBytes - checks, after.DecodedBytes - before.DecodedBytes}
			}
			if w.Code != http.StatusOK {
				t.Fatalf("%s returned %d: %.300s", step.method, w.Code, w.Body.String())
			}
			var project domain.Project
			if err := json.Unmarshal(w.Body.Bytes(), &project); err != nil || project.Summary != "Changed actor summary" {
				t.Fatalf("%s did not return the saved summary: %q, %v", step.method, project.Summary, err)
			}
		}
		if used := repo.MetadataWorkUsedForTesting(); used != 0 {
			t.Fatalf("request retained %d work bytes", used)
		}
		return sample
	}
	for _, memberLeads := range []bool{false, true} {
		name := map[bool]string{false: "actor-leads", true: "member-leads"}[memberLeads]
		t.Run(name, func(t *testing.T) {
			var small, large cost
			if !t.Run("small", func(t *testing.T) { small = measure(t, 1, memberLeads) }) ||
				!t.Run("large", func(t *testing.T) { large = measure(t, 2000, memberLeads) }) {
				return
			}
			t.Logf("1 -> 2000 projects: spool bytes %d -> %d, decoded bytes %d -> %d", small.spool, large.spool, small.decoded, large.decoded)
			if !memberLeads && (large.spool > small.spool+256<<10 || large.decoded > small.decoded+32<<10) {
				t.Errorf("the first write of a changed actor scaled with the workspace's projects")
			}
		})
	}
}
