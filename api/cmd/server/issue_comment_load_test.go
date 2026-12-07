package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScaleIssueCommentCreationLoad(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	f := notificationsSetup(t)
	repo, workspace := f.repository, f.data.Workspace.URLKey
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	owner, subscriber := f.principals[0].user, f.principals[2].user
	base, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := f.admin.Jar.Cookies(base)
	const unrelatedIssues, commentsPerIssue = 1200, 4
	smallCounts := map[string]int64{}
	for _, size := range []int{0, unrelatedIssues} {
		t.Run(fmt.Sprintf("unrelated=%d", size), func(t *testing.T) {
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
				map[string]any{"title": "Small comment target", "teamId": f.public}, workspace, http.StatusCreated)
			rootID := issue.ID + "-root"
			at := time.Now().UTC().Add(-time.Minute)
			body := strings.Repeat("Unrelated discussion. ", 100)
			restore := store.ForceFullMutationsForTesting(true)
			err := repo.MutateWorkspace(t.Context(), workspace, "scale_p21.comment_load_seed", "", nil, func(data *domain.Bootstrap) error {
				for i := range data.Issues {
					if data.Issues[i].ID == issue.ID {
						data.Issues[i].SubscriberIDs = []string{subscriber.ID}
					}
				}
				data.Comments[issue.ID] = []domain.Comment{{ID: rootID, Version: 1, Body: "Target thread", User: owner, CreatedAt: at}}
				for i := range size {
					unrelated := domain.Issue{
						ID: fmt.Sprintf("%s-unrelated-%d", issue.ID, i), Identifier: fmt.Sprintf("LOAD-%d", i+1),
						Title: "Unrelated issue", Description: body, Version: 1, Team: issue.Team, State: issue.State,
						Creator: owner, CreatedAt: at, UpdatedAt: at,
					}
					data.Issues = append(data.Issues, unrelated)
					for j := range commentsPerIssue {
						id := fmt.Sprintf("%s-comment-%d", unrelated.ID, j)
						data.Comments[unrelated.ID] = append(data.Comments[unrelated.ID], domain.Comment{
							ID: id, Version: 1, Body: body, User: subscriber, CreatedAt: at,
						})
						data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{
							ID: id + "-subscription", IssueID: unrelated.ID, CommentID: id, UserID: subscriber.ID,
							State: "subscribed", CreatedAt: at, UpdatedAt: at,
						})
					}
				}
				return nil
			})
			restore()
			if err != nil {
				t.Fatal(err)
			}
			for _, mode := range []struct {
				name    string
				source  *store.SQLiteStore
				aliased bool
			}{
				{"record", f.probe, true},
				{"compatibility", f.probe, false},
				{"legacy-store", repo, false},
			} {
				t.Run(mode.name, func(t *testing.T) {
					if mode.source == f.probe {
						if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
							t.Fatal(err)
						}
					}
					requestBody, err := json.Marshal(domain.CommentCreateInput{Body: "Small reply", ParentID: &rootID})
					if err != nil {
						t.Fatal(err)
					}
					var statements atomic.Int64
					service := &server{store: mode.source}
					mux := http.NewServeMux()
					var handler http.Handler = mux
					path := "/api/issue-records/" + issue.ID + "/comments"
					request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(requestBody))
					request.Header.Set("Content-Type", "application/json")
					request.Header.Set("X-Workspace-Key", workspace)
					if mode.aliased {
						mux.Handle("POST /api/issue-records/{id}/comments", service.issueRecordAlias(service.createComment))
						handler = service.authenticate(mux)
						for _, cookie := range cookies {
							request.AddCookie(cookie)
						}
					} else {
						mux.HandleFunc("POST /api/issue-records/{id}/comments", service.createComment)
						request = request.WithContext(store.ContextWithActor(request.Context(), owner))
						var release func()
						request, release = beginRequestResourceReads(request)
						defer release()
					}
					request = request.WithContext(store.WithSQLStatementObserver(request.Context(), func(string) {
						statements.Add(1)
					}))
					response := httptest.NewRecorder()
					start := time.Now()
					handler.ServeHTTP(response, request)
					var saved domain.Comment
					if response.Code != http.StatusCreated || json.Unmarshal(response.Body.Bytes(), &saved) != nil ||
						saved.ParentID == nil || *saved.ParentID != rootID || saved.User.ID != owner.ID {
						t.Fatalf("create comment returned %d, body %s", response.Code, response.Body.String())
					}
					t.Logf("status=%d request=%s statements=%d", response.Code, time.Since(start).Round(time.Microsecond), statements.Load())
					count := statements.Load()
					if count == 0 {
						t.Fatal("comment creation executed no observed SQL")
					}
					if size == 0 {
						smallCounts[mode.name] = count
					} else if small := smallCounts[mode.name]; small == 0 || count > small+2 {
						t.Fatalf("unrelated discussions increased comment SQL work from %d to %d statements", small, count)
					}
				})
			}
		})
	}
}
