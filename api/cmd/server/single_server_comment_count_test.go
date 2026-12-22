package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// TestSingleServerCommentCount only counts answers and always fails, so that
// the runner prints its log.
func TestSingleServerCommentCount(t *testing.T) {
	for trial:=1;trial<=2;trial++ {
		t.Run(fmt.Sprint(trial),func(t *testing.T){ countTrial(t,trial) })
	}
}
func countTrial(t *testing.T,trial int) {
	lines, total := []string{}, map[string]int{}
	for round := range 8 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			repo, err := store.OpenDatabaseContext(t.Context(), platformDatabaseFixtureScaleDatabaseConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repo.Close() })
			f := resourceAccessScaleFixture(t, repo)
			workspace, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			f.host.Close()
			var measuring atomic.Bool
			var mu sync.Mutex
			handler := newTestHandler(t, &server{store: repo, uploadPath: t.TempDir()})
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request) {
				if measuring.Load() && strings.HasPrefix(r.URL.Path,"/api/documents") {
					method:=r.Method
					r=r.WithContext(store.CutSaveTrace(r.Context(),func(label string) {
						mu.Lock()
						total[method+"-"+label]++
						mu.Unlock()
					}))
				}
				handler.ServeHTTP(w,r)
			}))
			t.Cleanup(host.Close)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, host.URL+"/api/issue-records", map[string]any{"title": "Ordinary", "teamId": team}, workspace, http.StatusCreated)
			project := authRequest[domain.Project](t, f.admin, http.MethodPost, host.URL+"/api/projects", map[string]any{"name": "Ordinary", "teamIds": []string{team}}, workspace, http.StatusCreated)
			document := authRequest[domain.Document](t, f.admin, http.MethodPost, host.URL+"/api/documents", map[string]any{"title": "Ordinary"}, workspace, http.StatusCreated)
			writes := []struct {
				name, method, path string
				body               func(int) any
			}{
				{"issue-create", http.MethodPost, "/api/issue-records", func(i int) any {
					return map[string]any{"title": fmt.Sprintf("Ordinary %d", i), "teamId": team}
				}},
				{"issue-edit", http.MethodPatch, "/api/issue-records/" + issue.ID, func(i int) any { return map[string]any{"title": fmt.Sprintf("Edited %d", i)} }},
				{"comment", http.MethodPost, "/api/issues/" + issue.ID + "/comments", func(i int) any { return map[string]any{"body": fmt.Sprintf("Comment %d", i)} }},
				{"document-create", http.MethodPost, "/api/documents", func(i int) any { return map[string]any{"title": fmt.Sprintf("Document %d", i)} }},
				{"document-edit", http.MethodPatch, "/api/documents/" + document.ID, func(i int) any { return map[string]any{"title": fmt.Sprintf("Edited %d", i)} }},
				{"project-create", http.MethodPost, "/api/projects", func(i int) any {
					return map[string]any{"name": fmt.Sprintf("Project %d", i), "teamIds": []string{team}}
				}},
				{"project-edit", http.MethodPatch, "/api/projects/" + project.ID, func(i int) any { return map[string]any{"summary": fmt.Sprintf("Edited %d", i)} }},
			}
			for _, write := range writes {
				for i := range 5 {
					if status := authRequestStatus(t, f.admin, write.method, host.URL+write.path, write.body(i), workspace); status/100 != 2 {
						t.Fatalf("%s: %d", write.name, status)
					}
				}
			}
			measuring.Store(true)
			var wg sync.WaitGroup
			
			answers := map[string]int{}
			for _, write := range writes {
				wg.Go(func() {
					for i := range 10 {
						status := authRequestStatus(t, f.admin, write.method, host.URL+write.path, write.body(100+i), workspace)
						mu.Lock()
						answers[fmt.Sprintf("%s:%d", write.name, status)]++
						total[fmt.Sprintf("%s:%d", write.name, status)]++
						if strings.HasPrefix(write.name,"document-") && status/100!=2 {
							total[fmt.Sprintf("miss-%d-%d-%s-%d",round,i,write.name,status)]++
						}
						mu.Unlock()
					}
				})
			}
			wg.Wait()
			comments := []string{}
			for _, status := range []int{201, 403, 409, 503} {
				comments = append(comments, fmt.Sprintf("%d=%d", status, answers[fmt.Sprintf("comment:%d", status)]))
			}
			lines = append(lines, fmt.Sprintf("COUNT round %d comments %s", round, strings.Join(comments, " ")))
		})
	}
	t.Errorf("MEASURE trial %d %v",trial,total)
}
