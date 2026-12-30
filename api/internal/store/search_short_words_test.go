package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A single letter or digit between spaces or punctuation must not hide the
// issues and projects that contain the searched text.
func TestSearchTextWithSingleCharacters(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace, prefix := t.Context(), f.data.Workspace.URLKey, idgen.New("single-")
	titles := []string{
		"Support UTF-8 names", "Support UTF-16 names", "Repair v2.0 upload", "Repair v2.1 upload", "Crash in C++ parser",
		"Add a button here", "Don't lose drafts", "Order 8 tickets", "Fix api/users path", "Rename plan_b_rollout",
		"修 a 错误提示", "发布 第 3 版 说明", "Launch 🚀 now", "Ship 100% x",
	}
	terms := append(slices.Clone(titles),
		"UTF-8", "utf-8 NAMES", "v2.0", "C++", "c++ parser", "a button", "add a", "don't", "8 tickets", "api/users", "plan_b",
		"a 错误", "第 3 版", "🚀 now", "launch 🚀", "100% x", "a b", "x y z", "UTF-9 names", "v2.9")
	at := time.Date(2026, 12, 29, 1, 2, 3, 0, time.UTC)
	var issues []domain.Issue
	for i, title := range titles {
		issues = append(issues, domain.Issue{
			ID: fmt.Sprintf("%s%02d", prefix, i), Identifier: fmt.Sprintf("SGL-%d", 7000+i), Number: 7000 + i, Version: 1,
			Title: title, Team: f.data.Teams[0], State: domain.WorkflowState{ID: "state_backlog", Name: "Backlog", Type: "backlog"},
			Creator: f.data.Viewer, CreatedAt: at, UpdatedAt: at.Add(time.Duration(i) * time.Second),
		})
	}
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	if err := f.MutateWorkspace(WithMetadataFields(WithColdWork(ctx, "search fixture"), "projects"), workspace, "search.fixture", "", nil, func(data *domain.Bootstrap) error {
		for i, title := range titles {
			data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("%s%02d", prefix, i), Name: title})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read := func(query string, args ...any) []string {
		t.Helper()
		found, err := queryStrings(ctx, f.db, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		found = slices.DeleteFunc(found, func(id string) bool { return !strings.HasPrefix(id, prefix) })
		slices.Sort(found)
		return found
	}
	selected := func(term string) []string {
		query, args := f.issueTextSelection(workspace, term)
		return read(query, args...)
	}
	candidates := func(term string) []string {
		t.Helper()
		var found []string
		if err := f.SearchIssueCandidateTerms(ctx, IssueRecordQuery{Workspace: workspace, Archived: "all"}, []string{term}, nil, 100, func(issue domain.Issue) error {
			found = append(found, issue.ID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(found)
		return found
	}
	projects := func(term string) []string {
		query, values := f.metadataTermSelection(term)
		return read(query, append([]any{workspace, "projects"}, values...)...)
	}
	// MySQL lists new text in its search index shortly after the commit.
	for attempt := 0; len(selected("Support")) != 2 || len(projects("Support")) != 2; attempt++ {
		if attempt == 50 {
			t.Fatal("the new titles are not indexed")
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, term := range terms {
		var want []string
		for i, title := range titles {
			if strings.Contains(strings.ToLower(title), strings.ToLower(term)) {
				want = append(want, fmt.Sprintf("%s%02d", prefix, i))
			}
		}
		for name, find := range map[string]func(string) []string{"issues": selected, "candidates": candidates, "projects": projects} {
			if got := find(term); !slices.Equal(got, want) {
				t.Errorf("%s %q: found %v, want %v", name, term, got, want)
			}
		}
	}
}
