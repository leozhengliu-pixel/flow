package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The cycles directory gives a viewer the cycles of the teams they can read,
// with the fields that place a cycle in its team, from the installed copy and
// from SQL.
func TestResourceWindowCyclesFollowTeamAccess(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("p", 32))))
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	workspace := f.data.Workspace.URLKey
	now := time.Now().UTC().Truncate(time.Second)
	const open, other, private = "window-cycles-open", "window-cycles-other", "window-cycles-private"
	cycle := func(team, status string, number, days int) domain.Cycle {
		start := now.AddDate(0, 0, days)
		return domain.Cycle{ID: team + "-" + status, Number: number, Name: status, TeamID: team, Status: status, StartsAt: start, EndsAt: start.AddDate(0, 0, 14), CreatedAt: now, UpdatedAt: now}
	}
	completed, current, upcoming := cycle(open, "completed", 1, -21), cycle(open, "current", 2, -7), cycle(open, "upcoming", 3, 7)
	elsewhere, secret := cycle(other, "current", 4, -7), cycle(private, "current", 5, -7)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "window_cycles.fixture", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: open, Key: "WCO"}, domain.Team{ID: other, Key: "WCT"}, domain.Team{ID: private, Key: "WCP", Private: true})
		data.TeamSettings[open] = domain.TeamSettings{TeamID: open, Access: "public"}
		data.TeamSettings[other] = domain.TeamSettings{TeamID: other, Access: "public"}
		data.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		data.Cycles = append(data.Cycles, completed, current, upcoming, elsewhere, secret)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	member, _ := resourceAccessScaleJoin(t, f, "Cycle member", idgen.New("window-cycles-")+"@example.test", "member", open)
	key := scaleKey(t, f, []string{"read"}, []string{open})
	scaleWarmCredential(t, repo, workspace, key)
	check := func(path string) {
		t.Helper()
		for _, viewer := range []struct {
			name, token string
			client      *http.Client
			want        []domain.Cycle
		}{
			{"member", "", member, []domain.Cycle{completed, current, upcoming, elsewhere}},
			{"key limited to one team", key, nil, []domain.Cycle{completed, current, upcoming}},
		} {
			response := resourceAccessScaleRead(t, f, viewer.client, viewer.token, http.MethodGet, "/api/sync/records?surface=resource-window&kind=cycles&limit=100", workspace)
			var page store.RecordPage
			if err := json.Unmarshal(response.Body.Bytes(), &page); response.Code != http.StatusOK || err != nil || page.HasMore {
				t.Fatalf("%s, %s: cycles answered %d: %.300s", path, viewer.name, response.Code, response.Body)
			}
			got := []domain.Cycle{}
			for _, item := range page.Items {
				var value domain.Cycle
				if err := json.Unmarshal(item.Data, &value); err != nil {
					t.Fatal(err)
				}
				got = append(got, domain.Cycle{ID: value.ID, Number: value.Number, Name: value.Name, TeamID: value.TeamID, Status: value.Status, StartsAt: value.StartsAt, EndsAt: value.EndsAt, CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt})
			}
			if !reflect.DeepEqual(got, viewer.want) {
				t.Errorf("%s, %s:\n got %+v\nwant %+v", path, viewer.name, got, viewer.want)
			}
		}
	}
	check("installed copy")

	// Another replica renames a cycle. This server has no word of it, so only
	// a read from SQL can answer with the new name.
	peer := openScaleServerTestStore(t, config)
	current.Name = "Renamed elsewhere"
	if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "window_cycles.renamed", "", nil, func(data *domain.Bootstrap) error {
		for index := range data.Cycles {
			if data.Cycles[index].ID == current.ID {
				data.Cycles[index].Name = current.Name
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check("SQL")
}
