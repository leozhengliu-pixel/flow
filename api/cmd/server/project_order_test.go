package main

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectOrderWindows(t *testing.T) {
	raw, err := os.ReadFile("testdata/project-order.json")
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Projects      []domain.Project
		LatestUpdates map[string]time.Time
		Cases         []struct {
			Ordering  string
			Asc, Desc []string
		}
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	scaleOptions(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "project.order", "", nil, func(data *domain.Bootstrap) error {
				data.Projects = nil
				data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
				for i, p := range table.Projects {
					p.Name, p.Position = p.ID, float64(i)
					p.Status, p.TeamIDs = data.ProjectStatuses[0], []string{data.Teams[0].ID}
					p.UpdatedAt = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
					data.Projects = append(data.Projects, p)
					if at, ok := table.LatestUpdates[p.ID]; ok {
						data.ProjectUpdates[p.ID] = []domain.ProjectUpdate{
							{ID: p.ID + "-latest", ProjectID: p.ID, CreatedAt: at, User: data.Viewer, Health: p.Health},
							{ID: p.ID + "-older", ProjectID: p.ID, CreatedAt: at.AddDate(-1, 0, 0), User: data.Viewer, Health: p.Health},
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			access, err := repo.ResolveAccess(t.Context(), workspace, f.data.Viewer.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			const limit = 4
			check := func(t *testing.T, q scaleQuery, want []string) {
				t.Helper()
				cursor := ""
				for offset := 0; offset < len(want); offset += limit {
					w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, scalePath("projects", q, cursor, limit), workspace)
					var page struct {
						Items                []domain.Project
						NextCursor, Revision string
						Offset, Total        int
						HasMore              bool
					}
					if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil {
						t.Fatalf("offset %d: invalid page, status %d", offset, w.Code)
					}
					end := min(offset+limit, len(want))
					more := end < len(want)
					if page.Total != len(want) || page.Offset != offset || page.HasMore != more || (page.NextCursor != "") != more {
						t.Fatalf("offset %d: got offset %d, total %d, hasMore %t", offset, page.Offset, page.Total, page.HasMore)
					}
					var got []string
					for _, p := range page.Items {
						got = append(got, p.ID)
					}
					if !slices.Equal(got, want[offset:end]) {
						t.Errorf("offset %d: got %v, want %v", offset, got, want[offset:end])
					}
					if offset == 0 {
						// The previous window bound its offset only to the raw query and revision.
						window, err := json.Marshal(q)
						if err != nil {
							t.Fatal(err)
						}
						old, err := repo.SealScaleCursor(t.Context(), access, "projects", string(window)+":"+page.Revision, strconv.Itoa(end))
						if err != nil {
							t.Fatal(err)
						}
						stale := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, scalePath("projects", q, old, limit), workspace)
						if stale.Code != http.StatusConflict || !strings.Contains(stale.Body.String(), "Sync cursor changed") {
							t.Fatalf("old cursor: expected a restart, status %d", stale.Code)
						}
					}
					cursor = page.NextCursor
				}
			}
			for _, locale := range []string{"en-US", "zh-CN"} {
				for _, tc := range table.Cases {
					for direction, want := range map[string][]string{"asc": tc.Asc, "desc": tc.Desc} {
						q := scaleProjectQuery()
						q.Locale, q.DateLocale = locale, locale
						q.Display.Ordering, q.Display.OrderingDirection = tc.Ordering, direction
						t.Run(locale+"/"+tc.Ordering+"/"+direction, func(t *testing.T) {
							check(t, q, want)
							if tc.Ordering == "Target date" {
								hidden := q
								hidden.Display.SubGrouping = "Start date"
								check(t, hidden, want)
							}
							if tc.Ordering != "Health updated" {
								q.Display.Grouping, q.Display.GroupOrder = tc.Ordering, direction
								check(t, q, want)
							}
						})
					}
				}
			}
		})
	}
}

func TestProjectWindowExcludesArchived(t *testing.T) {
	scaleOptions(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			early, late := "2026-01-02", "2026-05-01"
			archived := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "project.archive", "", nil, func(data *domain.Bootstrap) error {
				team := []string{data.Teams[0].ID}
				data.Projects = []domain.Project{
					{ID: "old", Name: "Old", TeamIDs: team, Status: data.ProjectStatuses[0], TargetDate: &early, ArchivedAt: &archived, Health: "atRisk"},
					{ID: "active", Name: "Active", TeamIDs: team, Status: data.ProjectStatuses[0], TargetDate: &late, Health: "onTrack"},
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			q := scaleProjectQuery()
			q.Display.Ordering = "Target date"
			active := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, scalePath("projects", q, "", 1), workspace)
			var page scaleWindowPage
			var rows struct{ Items []domain.Project }
			if active.Code != http.StatusOK || json.Unmarshal(active.Body.Bytes(), &page) != nil || json.Unmarshal(active.Body.Bytes(), &rows) != nil {
				t.Fatalf("active window status %d", active.Code)
			}
			if page.Total != 1 || page.HasMore || page.NextCursor != "" || len(rows.Items) != 1 || rows.Items[0].ID != "active" ||
				len(page.Groups) != 1 || page.Groups[0].Total != 1 || page.Counts["health"]["at-risk"] != 0 || page.Counts["health"]["on-track"] != 1 ||
				len(page.Insights["leads"]) != 1 || page.Insights["leads"][0].Count != 1 || !slices.Equal(page.Timeline, []string{late, late}) {
				t.Fatalf("active window total %d, groups %v, counts %v, timeline %v", page.Total, page.Groups, page.Counts, page.Timeline)
			}
			archive := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, "/api/projects?archived=true&limit=1&includeTotal=true", workspace)
			if archive.Code != http.StatusOK || json.Unmarshal(archive.Body.Bytes(), &rows) != nil || len(rows.Items) != 1 || rows.Items[0].ID != "old" {
				t.Fatalf("archive status %d", archive.Code)
			}
		})
	}
}

func TestProjectWindowImportedDates(t *testing.T) {
	scaleOptions(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			ahead := time.Now().UTC().Add(2 * time.Hour)
			middle := ahead.Add(-time.Hour)
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "project.order", "", nil, func(d *domain.Bootstrap) error {
				d.Projects = nil
				d.ProjectUpdates = map[string][]domain.ProjectUpdate{}
				for i, id := range []string{"imported", "peer"} {
					at := []time.Time{ahead, middle}[i]
					d.Projects = append(d.Projects, domain.Project{ID: id, Name: id, TeamIDs: []string{d.Teams[0].ID}, Status: d.ProjectStatuses[0], Health: "offTrack", UpdatedAt: at})
					d.ProjectUpdates[id] = []domain.ProjectUpdate{{ID: id + "-post", ProjectID: id, Body: "Imported", Health: "offTrack", CreatedAt: at, User: d.Viewer}}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			url := f.host.URL + "/api/projects/imported/updates"
			local := authRequest[domain.ProjectUpdate](t, f.admin, http.MethodPost, url, map[string]string{"body": "Local", "health": "atRisk"}, ws, http.StatusCreated)
			if !local.CreatedAt.Before(middle) {
				t.Fatal("expected local date before peer")
			}
			q := scaleProjectQuery()
			q.Display.Ordering, q.Display.OrderingDirection = "Health updated", "desc"
			check := func(stage string) {
				t.Helper()
				cursor := ""
				for i, id := range []string{"imported", "peer"} {
					w := resourceAccessScaleRead(t, f, f.admin, "", http.MethodGet, scalePath("projects", q, cursor, 1), ws)
					var page struct {
						Items         []domain.Project
						LatestUpdates map[string]time.Time
						NextCursor    string
					}
					if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 {
						t.Fatalf("%s page %d HTTP %d", stage, i, w.Code)
					}
					want := []time.Time{ahead, middle}[i]
					if page.Items[0].ID != id || !page.LatestUpdates[id].Equal(want) {
						t.Errorf("%s page %d got %s %v, want %s %v", stage, i, page.Items[0].ID, page.LatestUpdates, id, want)
					}
					cursor = page.NextCursor
					if (cursor != "") != (i == 0) {
						t.Fatal("unexpected continuation")
					}
				}
			}
			check("local post present")
			authRequest[any](t, f.admin, http.MethodDelete, url+"/"+local.ID, nil, ws, http.StatusNoContent)
			check("local post removed")
		})
	}
}
