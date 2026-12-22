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
func TestSingleServerCommentCount(t *testing.T) { for trial:=1; trial<=2; trial++ {t.Run(fmt.Sprint(trial),func(t *testing.T){documentTrial(t,trial)})} }
func documentTrial(t *testing.T,trial int) {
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
			original := newTestHandler(t, &server{store: repo, uploadPath: t.TempDir()})
			var active atomic.Bool
			var edits,creates atomic.Int32
			var traces [10]*store.DSProbe
   host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request) {
    if active.Load() {
     p:=&store.DSProbe{}
     switch {
     case strings.HasPrefix(r.URL.Path,"/api/documents"):
      if r.Method==http.MethodPatch {i:=edits.Add(1)-1;p.Name=fmt.Sprintf("E%d",i);traces[i]=p} else {p.Name=fmt.Sprintf("C%d",creates.Add(1)-1)}
     case strings.HasPrefix(r.URL.Path,"/api/projects"):
      if r.Method==http.MethodPatch {p.Name="P"} else {p.Name="A"}
     case strings.HasPrefix(r.URL.Path,"/api/issue-records"):
      if r.Method==http.MethodPatch {p.Name="I"} else {p.Name="N"}
     default:p.Name="M"
     }
     r=r.WithContext(p.Context(r.Context()))
    }
    original.ServeHTTP(w,r)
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
			var wg sync.WaitGroup
			var mu sync.Mutex
			answers := map[string]int{}
			var result [2][10]int
			store.DSStart();active.Store(true)
			for _, write := range writes {
				wg.Go(func() {
					for i := range 10 {
						status := authRequestStatus(t, f.admin, write.method, host.URL+write.path, write.body(100+i), workspace)
						mu.Lock()
						if write.name=="document-edit" { result[0][i]=status }
						if write.name=="document-create" { result[1][i]=status }
						answers[fmt.Sprintf("%s:%d", write.name, status)]++
						total[fmt.Sprintf("%s:%d", write.name, status)]++
						mu.Unlock()
					}
				})
			}
			wg.Wait()
			lines=append(lines,fmt.Sprintf("R%d %s",round,store.DSStop()))
   for i,status:=range result[0] {
    if status==409 {lines=append(lines,fmt.Sprintf("R%dE%d %s",round,i,traces[i].Last))}
   }

		})
	}
	for _,line:=range lines {t.Errorf("MEASURE %d %s",trial,line)}
	t.Errorf("MEASURE %d TOTAL %v",trial,total)
}
