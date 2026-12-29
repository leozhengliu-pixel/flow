package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestListPageBoundaries(t *testing.T) {
	for _, path := range strings.Fields("teams users workflow-states issue-labels cycles project-milestones initiatives comments attachments customers customer-requests projects documents releases webhooks workspace/audit-log issue-records") {
		t.Run(path, func(t *testing.T) {
			for _, name := range []string{"first", "last", "limit"} {
				for _, size := range []int{0, 1, 99, 100, 101, 250, 251} {
					r := httptest.NewRequest("GET", fmt.Sprintf("/api/%s?connection=1&%s=%d", path, name, size), nil)
					maxInput := 250
					var got int
					var err error
					if path == "issue-records" {
						args, e := parseIssueConnectionArgs(r)
						got, err, maxInput = args.Size, e, 100
					} else {
						args, e := parsePageArgs(r)
						got, err = args.Size, e
					}
					if invalid := size < 1 || size > maxInput; invalid != (err != nil) || !invalid && got != min(size, 100) {
						t.Errorf("%s=%d: size=%d err=%v", name, size, got, err)
					}
				}
			}
		})
	}
	for _, path := range strings.Fields("projects/p/relations initiatives/i/relations projects/p/history initiatives/i/history documents/d/history documents/d/drafts releases/r/notes releases/r/history agent/activities ai/conversations dashboards feed meetings posts search/semantic workflows workflow-runs migrations imports exports") {
		t.Run(path, func(t *testing.T) {
			for _, n := range []int{1, 99, 100, 101, 200, 501} {
				r := httptest.NewRequest("GET", "/api/"+path+"?limit="+strconv.Itoa(n), nil)
				var size int
				switch path {
				case "workflows", "workflow-runs", "migrations", "imports", "exports":
					_, size = arrayPageArgs(r)
				case "dashboards", "feed", "meetings", "posts", "search/semantic":
					_, size = contentPageBounds(r, 1000)
				default:
					_, size = pageRequest(r)
				}
				if size < 1 || size > 100 || n <= 100 && size != n {
					t.Errorf("limit=%d got %d", n, size)
				}
			}
		})
	}
	for _, path := range []string{"Users", "Groups", "Users/.search", "Groups/.search", ".search"} {
		for _, n := range []int{0, 99, 100, 101, 1000} {
			r := httptest.NewRequest("GET", "/scim/v2/ws/"+path+"?count="+strconv.Itoa(n), nil)
			if got := readSCIMListParams(r).count; got != min(n, 100) {
				t.Errorf("%s count=%d got %d", path, n, got)
			}
		}
	}
	for _, n := range []int{1, 99, 100, 101, 250} {
		page := paginate(make([]int, 251), map[string]any{"limit": float64(n)})
		if len(page["items"].([]int)) != min(n, 100) || page["nextCursor"] != strconv.Itoa(min(n, 100)) {
			t.Errorf("MCP limit=%d got cursor %v", n, page["nextCursor"])
		}
	}
}

func TestListPageConnectionContinuation(t *testing.T) {
	items := make([]string, 251)
	for i := range items {
		items[i] = fmt.Sprintf("%03d", len(items)-i)
	}
	for _, backward := range []bool{false, true} {
		query := url.Values{"first": {"250"}}
		if backward {
			query = url.Values{"last": {"250"}}
		}
		var got []string
		for _, want := range []int{100, 100, 51} {
			args, err := parsePageArgs(httptest.NewRequest("GET", "/api/teams?"+query.Encode(), nil))
			if err != nil {
				t.Fatal(err)
			}
			page := paginateConnection(items, func(id string) pageKey { return pageKey{ID: id} }, args)
			if len(page.Nodes) != want {
				t.Fatalf("backward=%t got %d want %d", backward, len(page.Nodes), want)
			}
			info := page.PageInfo
			if backward {
				got = append(page.Nodes[:len(page.Nodes):len(page.Nodes)], got...)
				query.Set("before", *info.StartCursor)
			} else {
				got = append(got, page.Nodes...)
				query.Set("after", *info.EndCursor)
			}
			if more := len(got) < len(items); backward && info.HasPreviousPage != more || !backward && info.HasNextPage != more {
				t.Fatal("incorrect continuation")
			}
		}
		if !slices.Equal(items, got) {
			t.Fatal("incorrect page order or missing rows")
		}
	}
}

func TestListPageIssueCredentials(t *testing.T) {
	f := newPlatformFixture(t, nil)
	issues := make([]domain.Issue, 201)
	for i := range issues {
		issue := f.data.Issues[0]
		issue.ID = fmt.Sprintf("page-%03d", i)
		issue.Identifier = fmt.Sprintf("PAGE-%d", i)
		issue.Title = "Pagination sample"
		issues[i] = issue
	}
	if err := f.repository.ImportIssues(t.Context(), f.data.Workspace.URLKey, issues); err != nil {
		t.Fatal(err)
	}
	path := f.host.URL + "/api/issue-records?limit=500&q=Pagination%20sample"
	session := authRequest[store.IssueRecordPage](t, f.admin, http.MethodGet, path, nil, f.data.Workspace.URLKey, http.StatusOK)
	if len(session.Items) != len(issues) {
		t.Fatalf("session rows=%d", len(session.Items))
	}
	token := f.apiKey(t, []string{"read"}, nil)
	cursor := ""
	for _, want := range []int{100, 100, 1} {
		_, raw := bearer(t, http.MethodGet, path+"&cursor="+url.QueryEscape(cursor), token, nil, http.StatusOK)
		page := decodeInto[store.IssueRecordPage](t, raw)
		if len(page.Items) != want || page.HasMore != (want == 100) {
			t.Fatalf("credential rows=%d more=%t", len(page.Items), page.HasMore)
		}
		for _, item := range page.Items {
			if item.ID != session.Items[0].ID {
				t.Fatal("credential page order differs")
			}
			session.Items = session.Items[1:]
		}
		cursor = page.NextCursor
	}
}
