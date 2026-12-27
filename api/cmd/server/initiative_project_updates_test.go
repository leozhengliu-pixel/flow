package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestInitiativeProjectUpdateIndicators(t *testing.T) {
	scaleOptions(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace, public := f.data.Workspace.URLKey, f.data.Teams[0].ID
			prefix := idgen.New("indicator-")
			private := prefix + "private"
			open, empty, hidden := prefix+"open", prefix+"empty", prefix+"hidden"
			at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "project.indicators", "", nil, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, domain.Team{ID: private, Key: prefix + "P", Private: true})
				data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
				data.Projects = []domain.Project{
					{ID: open, Name: "Open", TeamIDs: []string{public}, Status: data.ProjectStatuses[0], Health: "onTrack"},
					{ID: empty, Name: "Empty", TeamIDs: []string{public}, Status: data.ProjectStatuses[0], Health: "onTrack"},
					{ID: hidden, Name: "Private", TeamIDs: []string{private}, Status: data.ProjectStatuses[0]},
				}
				data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
				for _, id := range []string{open, hidden} {
					data.ProjectUpdates[id] = []domain.ProjectUpdate{{ID: id + "-update", ProjectID: id, CreatedAt: at, User: data.Viewer, Health: "onTrack", Body: "History text"}}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			member, _ := resourceAccessScaleJoin(t, f, "Member", prefix+"member@example.test", "member", public)
			query := scaleProjectQuery()
			query.Filters = []store.ProjectDirectoryFilter{{Field: "project", Operator: "is", Values: []string{hidden, prefix + "missing", empty, open}}}
			w := resourceAccessScaleRead(t, f, member, "", http.MethodGet, scalePath("projects", query, "", 100), workspace)
			var page scaleWindowPage
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Total != 2 || len(page.LatestUpdates) != 1 || !page.LatestUpdates[open].Equal(at) || bytes.Contains(w.Body.Bytes(), []byte(hidden)) || bytes.Contains(w.Body.Bytes(), []byte("History text")) {
				t.Fatalf("project indicators: status %d, total %d, latest %v", w.Code, page.Total, page.LatestUpdates)
			}
			for _, id := range []string{open, empty, hidden} {
				single := resourceAccessScaleRead(t, f, member, "", http.MethodGet, "/api/projects/"+id+"/updates", workspace)
				if id == hidden {
					if single.Code != http.StatusForbidden && single.Code != http.StatusNotFound {
						t.Fatalf("private history: status %d", single.Code)
					}
					continue
				}
				var updates []domain.ProjectUpdate
				_, present := page.LatestUpdates[id]
				if single.Code != http.StatusOK || json.Unmarshal(single.Body.Bytes(), &updates) != nil || present != (len(updates) > 0) {
					t.Fatalf("history for %s disagrees with indicator: status %d", id, single.Code)
				}
			}
		})
	}
}
