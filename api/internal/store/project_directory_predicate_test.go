package store

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectDirectoryPredicatePages(t *testing.T) {
	projects := projectDirectoryQueryProjects(1)
	queries := projectDirectoryQueryQueries()
	teams := [][]string{nil, {}, {"private"}, {"public"}, {"public", "private"}}
	for _, admin := range []bool{false, true} {
		for _, allowed := range teams {
			for _, selected := range teams {
				for _, archived := range []string{"", "false", "true", "all"} {
					for _, search := range []string{"", "   ", " aLPHa ", "000000000003", "NeEdLe", "absent"} {
						queries = append(queries, ProjectRecordQuery{
							Admin: admin, AllowedTeamIDs: allowed, TeamIDs: selected, Archived: archived, Search: search,
						})
					}
				}
			}
		}
	}
	pages := []struct {
		cursor string
		limit  int
	}{{"", 0}, {"", 2}, {"invalid", 1}, {encodeProjectCursor(1), 2}, {encodeProjectCursor(100), 101}}
	for _, q := range queries {
		for _, total := range []bool{false, true} {
			for _, page := range pages {
				q.IncludeTotal, q.Cursor, q.Limit = total, page.cursor, page.limit
				checkProjectPredicatePage(t, projects, q)
			}
		}
	}
}

func checkProjectPredicatePage(t *testing.T, projects []domain.Project, q ProjectRecordQuery) {
	t.Helper()
	want := previousProjectDirectoryPage(projects, q)
	if got := filterProjectDirectory(projects, q); !reflect.DeepEqual(got, want) {
		t.Fatalf("project slice differs from previous page for %#v", q)
	}
	read := &ProjectDirectoryQueryRead{Page: ProjectRecordPage{Items: []domain.Project{}, Total: -1}}
	pager := newProjectDirectoryPager(read, q)
	for _, project := range projects {
		selected, stop := pager.accepts(project)
		if stop {
			break
		}
		if selected {
			read.Page.Items = append(read.Page.Items, ProjectListProjection(project))
		}
	}
	pager.finish()
	if !reflect.DeepEqual(read.Page, want) {
		t.Fatalf("directory pager differs from previous page for %#v", q)
	}
}

func TestProjectDirectoryPredicateCost(t *testing.T) {
	teams := make([]string, 500)
	for i := range teams {
		teams[i] = fmt.Sprintf("team-%d", i)
	}
	projects := make([]domain.Project, 2000)
	for _, tc := range []struct {
		scope, perProject, matches int
	}{{1, 1, 4}, {500, 1, 2000}, {500, 500, 2000}} {
		for i := range projects {
			start := i % (len(teams) - tc.perProject + 1)
			projects[i] = domain.Project{ID: fmt.Sprint(i), Name: "project", TeamIDs: teams[start : start+tc.perProject]}
		}
		q := ProjectRecordQuery{
			TeamIDs: teams[:tc.scope], AllowedTeamIDs: teams[:tc.scope], Search: " PROJECT ",
			IncludeTotal: true, Limit: 2, Cursor: encodeProjectCursor(1),
		}
		checkProjectPredicatePage(t, projects, q)
		// Count only filtering. The query is prepared once, and the offset
		// keeps page output allocations outside the sample.
		q.Cursor = encodeProjectCursor(len(projects))
		pager := newProjectDirectoryPager(&ProjectDirectoryQueryRead{}, q)
		allocs := testing.AllocsPerRun(3, func() {
			pager.matched = 0
			for _, project := range projects {
				pager.accepts(project)
			}
		})
		t.Logf("%d projects, %d allowed teams, %d per project: %.0f filtering allocations", len(projects), tc.scope, tc.perProject, allocs)
		if pager.matched != tc.matches || allocs != 0 {
			t.Errorf("%+v: matched %d projects with %.0f allocations", tc, pager.matched, allocs)
		}
	}
}

// Keep the original slice filter as the reference for both directory paths.
func previousProjectDirectoryPage(projects []domain.Project, query ProjectRecordQuery) ProjectRecordPage {
	page := ProjectRecordPage{Items: []domain.Project{}, Total: -1}
	limit := query.Limit
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	offset := decodeProjectCursor(query.Cursor)
	teamFilter := make(map[string]bool, len(query.TeamIDs))
	for _, id := range query.TeamIDs {
		teamFilter[id] = true
	}
	allowed := make(map[string]bool, len(query.AllowedTeamIDs))
	for _, id := range query.AllowedTeamIDs {
		allowed[id] = true
	}
	search := strings.ToLower(strings.TrimSpace(query.Search))
	matched := 0
	returned := 0
	for _, project := range projects {
		if query.Archived != "all" && (project.ArchivedAt != nil) != (query.Archived == "true") {
			continue
		}
		if len(teamFilter) > 0 {
			found := false
			for _, id := range project.TeamIDs {
				if teamFilter[id] {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		if !query.Admin && query.AllowedTeamIDs != nil {
			found := len(project.TeamIDs) == 0
			for _, id := range project.TeamIDs {
				if allowed[id] {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		if search != "" && !strings.Contains(strings.ToLower(project.Name), search) && !strings.Contains(strings.ToLower(project.SlugID), search) && !strings.Contains(strings.ToLower(project.Summary), search) {
			continue
		}
		if !projectDirectoryFiltersMatch(project, query.Filters, query.CustomerSummaries) {
			continue
		}
		if matched < offset {
			matched++
			continue
		}
		matched++
		if returned < limit {
			page.Items = append(page.Items, ProjectListProjection(project))
			returned++
		} else {
			page.HasMore = true
			if !query.IncludeTotal {
				break
			}
		}
	}
	page.HasMore = page.HasMore || matched > offset+returned
	if query.IncludeTotal {
		page.Total = int64(matched)
	}
	if page.HasMore {
		page.NextCursor = encodeProjectCursor(offset + len(page.Items))
	}
	return page
}
