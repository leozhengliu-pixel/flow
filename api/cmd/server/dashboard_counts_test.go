package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type dashboardReads struct {
	singleRecordSample
	bodies, content, counts, labelArrays int
}

func observeDashboard(f scalePlatformFixture, path string, preview []byte) (*httptest.ResponseRecorder, dashboardReads) {
	r := scaleSmallReadRequest(f, path)
	if preview != nil {
		r.Method, r.Body, r.ContentLength = http.MethodPost, io.NopCloser(bytes.NewReader(preview)), int64(len(preview))
		r.Header.Set("Content-Type", "application/json")
	}
	return dashboardRequest(f.host.Config.Handler, r)
}

func dashboardRequest(handler http.Handler, r *http.Request) (*httptest.ResponseRecorder, dashboardReads) {
	var mu sync.Mutex
	var reads dashboardReads
	ctx := store.WithSQLStatementArgsObserverForTesting(r.Context(), func(query string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		reads.observe(query, args)
		sql := strings.ToLower(query)
		if strings.Contains(sql, "from workspace_content_records") {
			reads.content++
		}
		if strings.Contains(sql, "from issue_records") {
			// A label aggregate reads the label array inside SQL, without returning list rows.
			if strings.Contains(sql, "select l.label_id,count(*) from issue_records i ") && strings.Contains(sql, "left join json") && strings.Count(sql, "i.list_data") == 1 {
				reads.labelArrays++
				sql = strings.ReplaceAll(sql, "i.list_data", "")
			}
			if strings.Contains(sql, "data") {
				reads.bodies++
			}
			if strings.Contains(sql, "count(") {
				reads.counts++
			}
		}
	})
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r.WithContext(ctx))
	mu.Lock()
	defer mu.Unlock()
	return w, reads
}

func TestDashboardCountsSkipIssueBodiesAndContent(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			widgets := []domain.DashboardWidget{{ID: "number", Type: "issue_count"}}
			for _, slice := range []string{"status", "assignee", "team", "created_at", "none", "project"} {
				widgets = append(widgets, domain.DashboardWidget{ID: slice, Type: "insight", Config: mustJSON(t, dashboardInsightConfig{Slice: slice})})
			}
			d := authRequest[domain.Dashboard](t, f.admin, "POST", f.host.URL+"/api/dashboards", map[string]any{
				"name": "Counts", "visibility": "workspace", "widgets": widgets, "filters": map[string][]string{"stateIds": {f.data.States[1].ID}},
			}, ws, 201)
			base := "/api/dashboards/" + d.ID
			d = authRequest[domain.Dashboard](t, f.admin, "POST", f.host.URL+base+"/share", nil, ws, 200)
			now := time.Now().UTC()
			personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.dashboard", "", nil, func(data *domain.Bootstrap) error {
				if data.Comments == nil {
					data.Comments = map[string][]domain.Comment{}
				}
				for i := range singleRecordIssueCount {
					id := fmt.Sprintf("unrelated-%d", i)
					data.Issues = append(data.Issues, domain.Issue{ID: id, Number: 10000 + i, Identifier: fmt.Sprintf("D-%d", 10000+i), Title: id, Creator: data.Viewer, Team: data.Teams[0], State: f.data.States[0], CreatedAt: now, UpdatedAt: now})
					data.Comments[id] = []domain.Comment{{ID: "comment-" + id, Body: id, User: data.Viewer, CreatedAt: now}}
				}
				return nil
			}))
			var control singleRecordSample
			data, ok := repo.BootstrapForContext(store.WithSQLStatementArgsObserverForTesting(t.Context(), control.observe), ws)
			n := 0
			for _, issue := range data.Issues {
				if strings.HasPrefix(issue.ID, "unrelated-") && len(data.Comments[issue.ID]) == 1 {
					n++
				}
			}
			if !ok || n != singleRecordIssueCount || control.issues != n || control.comments != n {
				t.Fatalf("fixture has %d issues with comments, observed %+v", n, control)
			}
			for _, path := range []string{base + "/results", base + "/preview", base + "/export", "/api/shared/dashboards/" + d.ShareToken} {
				var preview []byte
				if strings.HasSuffix(path, "/preview") {
					preview = mustJSON(t, d.Widgets[0])
				}
				w, reads := observeDashboard(f, path, preview)
				if w.Code != 200 || w.Body.Len() == 0 {
					t.Fatalf("%s returned HTTP %d", path, w.Code)
				}
				if reads.bodies != 0 || reads.content != 0 || reads.counts == 0 {
					t.Errorf("%s expected SQL counts without issue bodies or content, got %+v", path, reads)
				}
			}
		})
	}
}

func TestDashboardCountsDifferential(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := setupPolicyDifferential(t, repo)
			ws := f.data.Workspace.URLKey
			seedDashboardCounts(t, f)
			personalCheck(t, f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, ws))
			s := &server{store: f.probe}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/dashboards/{id}/results", s.dashboardResults)
			mux.HandleFunc("POST /api/dashboards/{id}/preview", s.previewDashboardWidget)
			mux.HandleFunc("GET /api/dashboards/{id}/export", s.exportDashboard)
			mux.HandleFunc("GET /api/shared/dashboards/{token}", s.getSharedDashboard)
			handler := s.withColdMetadataRouteMux(mux, mux)
			f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
				request := func(path string, body any) *http.Request {
					r := f.literalRequest(user, key, body)
					r.URL.Path = path
					if body == nil {
						r.Method = http.MethodGet
					}
					return r
				}
				r := request("/api/dashboards/counts/results", nil)
				data, err := f.service.workspaceDataWithError(r.WithContext(workspaceFixtureContext(r.Context())))
				personalCheck(t, err)
				dashboards := settingCollection[domain.Dashboard](data, dashboardsSettingsKey)
				check := func(id, action string, preview *domain.DashboardWidget, fast bool) {
					t.Helper()
					path := "/api/dashboards/" + id + "/" + action
					var body any
					if preview != nil {
						body = *preview
					}
					want := httptest.NewRecorder()
					i := slices.IndexFunc(dashboards, func(d domain.Dashboard) bool { return d.ID == id && dashboardVisible(data, user.ID, d) })
					switch {
					case action == "results" && !allowContentMutation(want, data):
					case i < 0:
						writeError(want, 404, "dashboard not found")
					default:
						d := dashboards[i]
						switch action {
						case "preview":
							d.Widgets = []domain.DashboardWidget{*preview}
							if err := validateDashboard(data, &d); err != nil {
								writeError(want, 400, err.Error())
							} else {
								writeJSON(want, 200, calculateDashboard(data, d)[0])
							}
						case "export":
							writeDashboardCSV(want, d, calculateDashboard(data, d))
						default:
							writeJSON(want, 200, map[string]any{"dashboard": d, "results": calculateDashboard(data, d)})
						}
					}
					got, reads := dashboardRequest(handler, request(path, body))
					compareDashboardResponse(t, path, want, got)
					if want.Code == 200 {
						if fast && (reads.bodies != 0 || reads.content != 0 || reads.counts == 0) || !fast && reads.bodies == 0 {
							t.Fatalf("%s fast=%v reads=%+v", path, fast, reads)
						}
					}
				}
				check("counts", "results", nil, true)
				check("counts", "export", nil, true)
				check("filters", "results", nil, true)
				check("counts", "preview", &domain.DashboardWidget{ID: "preview", Type: "insight", Config: mustJSON(t, dashboardInsightConfig{Slice: "completed_at", DateAggregation: "week"})}, true)
				if user.ID == f.data.Viewer.ID && key == nil {
					mixed := slices.IndexFunc(dashboards, func(d domain.Dashboard) bool { return d.ID == "mixed" })
					if mixed < 0 || len(dashboards[mixed].Widgets) < 2 {
						t.Fatal("missing mixed dashboard")
					}
					check("mixed", "results", nil, false)
					check("mixed", "export", nil, false)
					check("counts", "preview", &domain.DashboardWidget{ID: "bad", Type: "insight", Config: json.RawMessage(`{"slice":"other"}`)}, false)
					for _, w := range dashboards[mixed].Widgets[1:] {
						check("counts", "preview", &w, false)
					}
				}
			})
			for _, token := range []string{"counts", "filters", "mixed", "missing"} {
				path := "/api/shared/dashboards/" + token
				want := httptest.NewRecorder()
				data, ok := repo.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
				if !ok {
					t.Fatal("missing reference workspace")
				}
				items := settingCollection[domain.Dashboard](data, dashboardsSettingsKey)
				i := slices.IndexFunc(items, func(d domain.Dashboard) bool { return d.ShareToken == token })
				if i < 0 {
					writeSharedResourceNotFound(want)
				} else {
					writeSharedDashboard(want, data, items[i], nil)
				}
				r := httptest.NewRequest("GET", path, nil)
				r.Header.Set("X-Workspace-Key", ws)
				got, reads := dashboardRequest(handler, r)
				compareDashboardResponse(t, path, want, got)
				if token == "counts" || token == "filters" {
					if reads.counts == 0 || reads.content != 0 || reads.bodies != 0 || strings.Contains(got.Body.String(), "hidden-") {
						t.Fatalf("%s shared projection reads=%+v", path, reads)
					}
				}
				if token == "missing" && (reads.issueSQL != 0 || reads.content != 0) {
					t.Fatalf("unknown share read %+v", reads)
				}
			}
			t.Run("issue-list", func(t *testing.T) {
				checkDashboardIssueListCounts(t, f, handler)
			})
		})
	}
}

func compareDashboardResponse(t *testing.T, path string, want, got *httptest.ResponseRecorder) {
	t.Helper()
	normalize := func(w *httptest.ResponseRecorder) string {
		if strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") {
			return w.Body.String()
		}
		var obj map[string]json.RawMessage
		personalCheck(t, json.Unmarshal(w.Body.Bytes(), &obj))
		delete(obj, "requestId")
		return string(mustJSON(t, obj))
	}
	a, b := normalize(want), normalize(got)
	if want.Code != got.Code || a != b || want.Header().Get("Content-Disposition") != got.Header().Get("Content-Disposition") {
		t.Fatalf("%s status %d/%d: %s", path, want.Code, got.Code, policyFirstDifference(a, b))
	}
}

func seedDashboardCounts(t *testing.T, f policyDifferentialFixture) {
	t.Helper()
	personalCheck(t, f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.dashboard_counts", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		at := time.Date(2020, 12, 31, 23, 40, 0, 0, time.FixedZone("west", -8*3600))
		done := at.Add(27*time.Hour + time.Minute)
		points := 3.125
		public := *teamByID(data, f.public)
		private := domain.Team{ID: "hidden-team", Key: "HID", Name: "Private", Private: true}
		closed := domain.Team{ID: "hidden-child", Key: "SUB", Name: "Private child"}
		archived := domain.Team{ID: "archived-team", Key: "ARC", Name: "Archived", ArchivedAt: &now}
		data.Teams = append(data.Teams, private, closed, archived)
		data.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private", MembershipRestriction: "members"}
		data.TeamSettings[closed.ID] = domain.TeamSettings{TeamID: closed.ID, ParentTeamID: private.ID}
		states := []domain.WorkflowState{{ID: "s-one", Name: "Current", Type: "started"}, {ID: "s-two", Name: "Current", Type: "completed"}}
		labels := []domain.IssueLabel{{ID: "l-one", Name: "Topic", Scope: "workspace"}, {ID: "l-two", Name: "Topic", Scope: "workspace"}, {ID: "l-three", Name: "Scoped", Scope: private.ID}}
		people := []domain.User{{ID: "u-one", DisplayName: "Reader"}, {ID: "u-two", DisplayName: "Reader"}}
		data.States = append(data.States, states...)
		data.Labels = append(data.Labels, labels...)
		// The display directory can span several metadata pages.
		for i := range store.MetadataRecordBatchMaxKeys + 1 {
			id := fmt.Sprintf("other-label-%d", i)
			data.Labels = append(data.Labels, domain.IssueLabel{ID: id, Name: id, Scope: "workspace"})
		}
		data.Users = append(data.Users, people...)
		data.Projects = append(data.Projects, domain.Project{ID: "plan", Name: "Plan", TeamIDs: []string{public.ID, private.ID}}, domain.Project{ID: "hidden-project", Name: "Hidden", TeamIDs: []string{private.ID}})
		data.Cycles = append(data.Cycles, domain.Cycle{ID: "cycle", Name: "Sprint", TeamID: public.ID}, domain.Cycle{ID: "hidden-cycle", TeamID: private.ID})
		data.SavedViews = append(data.SavedViews, domain.SavedView{ID: "hidden-view", ProjectID: "plan"})
		parent := "dash-3"
		for i, team := range []domain.Team{public, public, public, private, private, closed, archived, public, public} {
			id := fmt.Sprintf("dash-%d", i)
			x := domain.Issue{ID: id, Identifier: fmt.Sprintf("DS-%d", i+1), Number: 100 + i, Version: 1, Title: id, Team: team, State: states[i%2], Creator: f.data.Viewer, Priority: i % 3, PriorityLabel: fmt.Sprintf("Rank %d", i%3), CreatedAt: at, UpdatedAt: done}
			switch i {
			case 0, 1:
				x.Assignee = &people[i]
				x.Estimate, x.StartedAt, x.CompletedAt, x.SLABreachesAt = &points, &at, &done, &at
				x.Labels = labels[:2]
				x.Project = &domain.ProjectSummary{ID: "plan", Name: "Old"}
				x.CycleID = &data.Cycles[len(data.Cycles)-2].ID
				if i == 1 {
					x.ArchivedAt = &done
				}
			case 2:
				x.Labels = labels[:1]
				x.CreatedAt, x.UpdatedAt = now, now
			case 3:
				x.Labels = labels[2:]
				x.Permissions = []domain.IssuePermission{{ID: "grant", IssueID: id, SubjectType: "user", SubjectID: f.principals[2].user.ID, Role: "viewer", CreatedAt: at, UpdatedAt: at}}
			case 4:
				x.ParentID = &parent
			case 7:
				x.CreatedAt = time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC)
			case 8:
				data.Trash = append(data.Trash, domain.TrashEntry{ID: "trash-count", ResourceType: "issue", ResourceID: id, TeamIDs: []string{team.ID}, Payload: mustJSON(t, x), DeletedAt: now, DeletedBy: f.data.Viewer})
				continue
			}
			data.Issues = append(data.Issues, x)
		}
		dashboard := func(id string) domain.Dashboard {
			return domain.Dashboard{ID: id, Name: id, OwnerID: f.data.Viewer.ID, Visibility: "workspace", ShareToken: id}
		}
		add := func(d *domain.Dashboard, kind string, config any) {
			d.Widgets = append(d.Widgets, domain.DashboardWidget{ID: fmt.Sprintf("widget-%d", len(d.Widgets)), Type: kind, Config: mustJSON(t, config)})
		}
		counts := dashboard("counts")
		for _, kind := range []string{"issue_count", "status_breakdown", "assignee_workload", "throughput"} {
			add(&counts, kind, map[string]any{})
		}
		for _, slice := range []string{"none", "status", "team", "assignee", "label", "project", "cycle"} {
			add(&counts, "insight", dashboardInsightConfig{Slice: slice})
		}
		for _, slice := range []string{"created_at", "completed_at"} {
			for _, unit := range []string{"day", "week", "month", "quarter", "year"} {
				add(&counts, "insight", dashboardInsightConfig{Slice: slice, DateAggregation: unit})
			}
		}
		for _, agg := range []string{"sum", "minimum", "maximum", "average"} {
			add(&counts, "insight", dashboardInsightConfig{Aggregation: agg, Slice: "none"})
		}
		add(&counts, "insight", dashboardInsightConfig{SinceDays: 3})
		add(&counts, "issue_count", map[string]any{"teamIds": []string{private.ID}, "filters": map[string]string{"cycleId": "hidden-cycle", "projectId": "hidden-project", "viewId": "hidden-view"}})
		filters := dashboard("filters")
		filters.TeamIDs = []string{public.ID, private.ID}
		filters.Filters = map[string][]string{"teamIds": {public.ID, private.ID}, "stateIds": {"s-one", "s-two"}, "assigneeIds": {"u-one", "u-two"}, "labelIds": {"l-one"}, "projectIds": {"plan", "hidden-project"}}
		for _, c := range []dashboardInsightConfig{
			{Slice: "label", TeamIDs: []string{public.ID}, StateIDs: []string{"s-one"}, AssigneeIDs: []string{"u-one"}, LabelIDs: []string{"l-two"}},
			{Slice: "none", StateIDs: []string{"missing"}},
			{Slice: "status", TeamIDs: []string{closed.ID}},
			{Slice: "none", AssigneeIDs: []string{"missing"}},
		} {
			add(&filters, "insight", c)
		}
		mixed := dashboard("mixed")
		add(&mixed, "issue_count", map[string]any{})
		for _, measure := range []string{"estimate", "lead_time", "cycle_time", "sla_breaches"} {
			for _, agg := range []string{"sum", "count", "average", "minimum", "maximum"} {
				add(&mixed, "insight", dashboardInsightConfig{Measure: measure, Aggregation: agg, Slice: "status"})
			}
		}
		for _, segment := range []string{"status", "team", "assignee", "project", "priority"} {
			add(&mixed, "insight", dashboardInsightConfig{Segment: segment, Slice: "created_at"})
		}
		add(&mixed, "insight", dashboardInsightConfig{Slice: "priority"})
		for _, kind := range []string{"project_progress", "cycle_progress", "sla_health"} {
			add(&mixed, kind, map[string]any{})
		}
		add(&mixed, "issue_count", dashboardInsightConfig{LabelIDs: []string{""}})
		add(&mixed, "issue_count", dashboardInsightConfig{TeamIDs: slices.Repeat([]string{public.ID}, 1001)})
		saveSettingCollection(data, dashboardsSettingsKey, []domain.Dashboard{counts, filters, mixed})
		return nil
	}))
}

func dashboardCountFixture(t *testing.T, repo *store.SQLiteStore) (policyDifferentialFixture, *server, *http.Request) {
	t.Helper()
	f := setupPolicyDifferential(t, repo)
	seedDashboardCounts(t, f)
	r := f.request(f.principals[2].user, nil, nil)
	r.Method, r.URL.Path = http.MethodGet, "/api/dashboards/counts/results"
	r.SetPathValue("id", "counts")
	return f, &server{store: f.probe}, r.WithContext(workspaceFixtureContext(r.Context()))
}

func TestDashboardCountsProjectedCaptions(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f, s, r := dashboardCountFixture(t, repo)
			personalCheck(t, repo.MutateWorkspace(r.Context(), workspaceKey(r), "test.dashboard_captions", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = append(data.Projects, domain.Project{ID: "unscoped", Name: "Unscoped"})
				for i := range data.Issues {
					x := &data.Issues[i]
					switch x.ID {
					case "dash-2":
						x.Project = &domain.ProjectSummary{ID: "unscoped", Name: "Unscoped"}
					case "dash-3":
						x.Project = &domain.ProjectSummary{ID: "hidden-project", Name: "Hidden"}
						cycle := "hidden-cycle"
						x.CycleID, x.Assignee = &cycle, userByID(data, "u-two")
					}
				}
				return nil
			}))
			personalCheck(t, f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspaceKey(r)))
			key := domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{f.public}, Scopes: []string{"read"}}
			for _, req := range []*http.Request{r, r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, key))} {
				data, err := f.service.workspaceDataWithError(req)
				personalCheck(t, err)
				id := "dash-3"
				if req != r {
					id = "dash-2"
				}
				i := slices.IndexFunc(data.Issues, func(x domain.Issue) bool { return x.ID == id })
				if i < 0 || data.Issues[i].Project != nil {
					t.Fatalf("expected %s under No project", id)
				}
				d := settingCollection[domain.Dashboard](data, dashboardsSettingsKey)[0]
				want := httptest.NewRecorder()
				writeJSON(want, 200, map[string]any{"dashboard": d, "results": calculateDashboard(data, d)})
				got, reads := dashboardRequest(http.HandlerFunc(s.dashboardResults), req)
				compareDashboardResponse(t, req.URL.Path, want, got)
				if reads.counts == 0 || reads.bodies != 0 {
					t.Fatalf("caption reads %+v", reads)
				}
			}
		})
	}
}

func TestDashboardCountsSharedSnapshotMiss(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f, s, _ := dashboardCountFixture(t, repo)
			ws := f.data.Workspace.URLKey
			r := httptest.NewRequest("GET", "/api/shared/dashboards/counts", nil)
			r.SetPathValue("token", "counts")
			r.Header.Set("X-Workspace-Key", ws)
			r = r.WithContext(workspaceFixtureContext(r.Context()))
			access, err := f.probe.SharedDashboardAccess(r.Context(), ws, dashboardsSettingsKey)
			personalCheck(t, err)
			items := settingCollection[domain.Dashboard](access, dashboardsSettingsKey)
			if len(items) == 0 || items[0].ShareToken != "counts" {
				t.Fatal("expected initial share")
			}
			personalCheck(t, repo.MutateWorkspace(r.Context(), ws, "test.dashboard_share", "", nil, func(data *domain.Bootstrap) error {
				items[0].ShareToken = ""
				saveSettingCollection(data, dashboardsSettingsKey, items)
				return nil
			}))
			personalCheck(t, f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, ws))
			want, got := httptest.NewRecorder(), httptest.NewRecorder()
			writeSharedResourceNotFound(want)
			if !s.serveDashboardCounts(got, r, nil) {
				t.Fatal("share lookup must finish in the count snapshot")
			}
			compareDashboardResponse(t, r.URL.Path, want, got)
		})
	}
}

type dashboardOutputProbe struct {
	*httptest.ResponseRecorder
	atWrite func()
}

func (w dashboardOutputProbe) Write(p []byte) (int, error) {
	w.atWrite()
	return w.ResponseRecorder.Write(p)
}

func TestDashboardCountsReleaseBeforeOutput(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			_, s, r := dashboardCountFixture(t, repo)
			r.URL.Path = "/api/dashboards/counts/export"
			inUse := func() int64 {
				var n int64
				for _, pool := range repo.TelemetryStats(true).DB {
					n += pool.InUse
				}
				return n
			}
			before := inUse()
			var counted, wrote bool
			ctx := store.WithSQLStatementObserver(r.Context(), func(sql string) {
				if strings.Contains(sql, "SELECT COUNT(*) FROM issue_records") && inUse() > before {
					counted = true
				}
			})
			w := dashboardOutputProbe{httptest.NewRecorder(), func() {
				wrote = true
				if n := inUse(); n != before {
					t.Errorf("pool use at output %d, before read %d", n, before)
				}
			}}
			s.exportDashboard(w, r.WithContext(ctx))
			if !counted || !wrote || w.Code != 200 || w.Body.Len() == 0 {
				t.Fatalf("counted=%v wrote=%v status=%d", counted, wrote, w.Code)
			}
		})
	}
}

func TestDashboardCountsPreflight(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f, s, r := dashboardCountFixture(t, repo)
			for _, last := range []domain.DashboardWidget{
				{Type: "cycle_progress"},
				{Type: "issue_count", Config: mustJSON(t, dashboardInsightConfig{TeamIDs: slices.Repeat([]string{f.public}, 1001)})},
			} {
				personalCheck(t, repo.MutateWorkspace(r.Context(), workspaceKey(r), "test.dashboard_preflight", "", nil, func(data *domain.Bootstrap) error {
					d := domain.Dashboard{ID: "counts", Name: "Counts", OwnerID: f.data.Viewer.ID, Visibility: "workspace"}
					for i := range 10 {
						d.Widgets = append(d.Widgets, domain.DashboardWidget{ID: fmt.Sprint(i), Type: "issue_count"})
					}
					last.ID = "last"
					d.Widgets = append(d.Widgets, last)
					saveSettingCollection(data, dashboardsSettingsKey, []domain.Dashboard{d})
					return nil
				}))
				personalCheck(t, f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspaceKey(r)))
				var counts int
				ctx := store.WithSQLStatementObserver(r.Context(), func(q string) {
					if strings.Contains(q, "SELECT COUNT(*) FROM issue_records") {
						counts++
					}
				})
				if s.serveDashboardCounts(httptest.NewRecorder(), r.WithContext(ctx), nil) || counts != 0 {
					t.Fatalf("expected fallback before counts for %s, got %d queries", last.Type, counts)
				}
			}
		})
	}
}

func TestDashboardCountsReadUnavailable(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			_, s, r := dashboardCountFixture(t, repo)
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			counted := false
			ctx = store.WithSQLStatementObserver(ctx, func(sql string) {
				if strings.Contains(sql, "SELECT COUNT(*) FROM issue_records") {
					counted = true
					cancel()
				}
			})
			w := httptest.NewRecorder()
			handled := s.serveDashboardCounts(w, r.WithContext(ctx), nil)
			if !counted || !handled || w.Code != http.StatusServiceUnavailable {
				t.Fatalf("counted=%v handled=%v status=%d", counted, handled, w.Code)
			}
			want := httptest.NewRecorder()
			writeStoreReadUnavailable(want, store.ErrDatabaseUnavailable)
			compareDashboardResponse(t, r.URL.Path, want, w)
			if w.Header().Get("Retry-After") != want.Header().Get("Retry-After") {
				t.Fatal("unexpected count retry interval")
			}
		})
	}
}

// The issue list supplies inherited visibility and counts distinct issues per label.
// Dashboards count label occurrences, including labels also applied by triage.
func checkDashboardIssueListCounts(t *testing.T, f policyDifferentialFixture, handler http.Handler) {
	t.Helper()
	ctx := workspaceFixtureContext(t.Context())
	repo, ws, user := f.repository, f.data.Workspace.URLKey, f.principals[2].user
	state := domain.WorkflowState{ID: "list-state", Name: "List", Type: "started"}
	d := domain.Dashboard{ID: "list", Name: "List", OwnerID: f.data.Viewer.ID, Visibility: "workspace",
		Filters: map[string][]string{"stateIds": {state.ID}},
		Widgets: []domain.DashboardWidget{
			{ID: "total", Type: "issue_count", Config: json.RawMessage(`{}`)},
			{ID: "labels", Type: "insight", Config: json.RawMessage(`{"slice":"label"}`)},
		},
	}
	personalCheck(t, repo.MutateWorkspace(ctx, ws, "test.dashboard_list", "", nil, func(data *domain.Bootstrap) error {
		data.States = append(data.States, state)
		now := time.Now().UTC()
		first := make([]domain.Issue, 3)
		for i, team := range []string{"archived-team", f.public, "hidden-team"} {
			id := fmt.Sprintf("list-%d", i)
			first[i] = domain.Issue{ID: id, Identifier: fmt.Sprintf("DS-%d", 200+i), Number: 200 + i, Version: 1, Title: id, Team: *teamByID(data, team), State: state, Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
		}
		first[0].Permissions = []domain.IssuePermission{{ID: "list-grant", IssueID: first[0].ID, SubjectType: "user", SubjectID: user.ID, Role: "viewer", CreatedAt: now, UpdatedAt: now}}
		label := *labelByID(data, "l-one")
		first[1].Labels = []domain.IssueLabel{label}
		routing := *data
		settings := teamSettings(data, f.public)
		settings.TriageEnabled = true
		routing.TeamSettings = map[string]domain.TeamSettings{f.public: settings}
		routing.TriageResponsibilities = []domain.TriageResponsibility{{ID: "owner", TeamID: f.public, Enabled: true, UserIDs: []string{user.ID}}}
		routing.TriageRoutingRules = []domain.TriageRoutingRule{{ID: "route", TeamID: f.public, Enabled: true, ResponsibilityID: "owner", LabelIDs: []string{label.ID}}}
		applyTriageRouting(&routing, &first[1], now)
		first[2].ParentID = &first[0].ID
		data.Issues = append(first, data.Issues...)
		saveSettingCollection(data, dashboardsSettingsKey, []domain.Dashboard{d})
		return nil
	}))
	stored, ok := repo.BootstrapForContext(ctx, ws)
	if !ok || len(stored.Issues) < 3 || stored.Issues[0].ID != "list-0" || stored.Issues[1].ID != "list-1" || stored.Issues[2].ID != "list-2" {
		t.Fatal("expected archived parent, public issue and child in collection order")
	}
	if !slices.Equal(issueLabelIDs(stored.Issues[1].Labels), []string{"l-one", "l-one"}) {
		t.Fatal("expected two occurrences of the same label")
	}
	_, access, err := repo.IssueQueryAccess(ctx, ws, user.ID)
	personalCheck(t, err)
	groups := func(by string) map[string]int64 {
		t.Helper()
		rows, err := repo.QueryIssueGroups(ctx, store.IssueRecordQuery{Workspace: ws, Access: &access, Archived: "all", StateIDs: []string{state.ID}, GroupBy: by})
		personalCheck(t, err)
		out := map[string]int64{}
		for _, row := range rows {
			out[row.Value] = row.Count
		}
		return out
	}
	total, labels := groups("none"), groups("labels")
	if len(total) != 1 || total["all"] != 2 || len(labels) != 2 || labels["l-one"] != 1 || labels[""] != 1 {
		t.Fatalf("issue list groups %v %v", total, labels)
	}
	visible := stored
	visible.Issues = stored.Issues[1:3]
	results := calculateDashboard(visible, d)
	if got := results[1].Value.(map[string]float64); got["Topic"] != 2 || got["No label"] != 1 {
		t.Fatalf("full dashboard label counts %v", got)
	}
	want := httptest.NewRecorder()
	writeJSON(want, 200, map[string]any{"dashboard": d, "results": results})
	r := f.request(user, nil, nil)
	r.Method, r.URL.Path = http.MethodGet, "/api/dashboards/list/results"
	got, reads := dashboardRequest(handler, r)
	compareDashboardResponse(t, r.URL.Path, want, got)
	if reads.bodies != 0 || reads.content != 0 || reads.counts == 0 || reads.labelArrays != 1 {
		t.Fatalf("issue list comparison reads %+v", reads)
	}
}
