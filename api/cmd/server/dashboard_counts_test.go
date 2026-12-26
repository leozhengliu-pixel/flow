package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type dashboardReads struct {
	singleRecordSample
	bodies, content, counts int
}

func observeDashboard(f scalePlatformFixture, path string, preview []byte) (*httptest.ResponseRecorder, dashboardReads) {
	r := scaleSmallReadRequest(f, path)
	if preview != nil {
		r.Method, r.Body, r.ContentLength = http.MethodPost, io.NopCloser(bytes.NewReader(preview)), int64(len(preview))
		r.Header.Set("Content-Type", "application/json")
	}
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
			if strings.Contains(sql, "data") {
				reads.bodies++
			}
			if strings.Contains(sql, "count(") {
				reads.counts++
			}
		}
	})
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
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
