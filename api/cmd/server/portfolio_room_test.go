package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

const portfolioManifest = "/api/sync/manifest?surface=initiatives-page"

func portfolioRequest(f policyDifferentialFixture, user domain.User, key *domain.APIKey, path string) *http.Request {
	r := f.literalRequest(user, key, nil)
	r.Method = http.MethodGet
	r.URL, _ = url.Parse(path)
	return r
}

type portfolioRoutes struct {
	http.Handler
	repo *store.SQLiteStore
}

func portfolioHandler(repo *store.SQLiteStore) portfolioRoutes {
	s := &server{store: repo, realtime: newRealtimeHub()}
	mux := http.NewServeMux()
	s.registerSyncRoutes(mux)
	return portfolioRoutes{mux, repo}
}

func (h portfolioRoutes) work() string {
	return fmt.Sprintf("held=%d limit=%d writeReserve=%d readRoom=%d pageLimit=%d",
		h.repo.MetadataWorkUsedForTesting(), h.repo.MetadataWorkLimitForTesting(), h.repo.MetadataWriteReserveForTesting(),
		h.repo.MetadataWorkReadRoomForTesting(), store.MetadataRecordPageMaxBytes)
}

func portfolioCompare(t *testing.T, path string, want, got map[string]any, who string) {
	t.Helper()
	if path == portfolioManifest {
		// Default settings carry the time of the read, so it differs per request.
		for _, body := range []map[string]any{want, got} {
			core, _ := body["core"].(map[string]any)
			settings, _ := core["userSettings"].(map[string]any)
			if len(settings) == 0 {
				t.Fatalf("%s for %s has no user settings", path, who)
			}
			for _, value := range settings {
				delete(value.(map[string]any), "updatedAt")
			}
		}
	}
	if !reflect.DeepEqual(want, got) {
		var diff []string
		rtJSONDiff("response", want, got, "want", "got", &diff)
		t.Fatalf("%s differs for %s: %s", path, who, strings.Join(diff, "\n"))
	}
	if path == portfolioManifest && !strings.Contains(fmt.Sprint(got["capabilities"]), scaleCapability) {
		t.Fatalf("%s for %s missing %s: capabilities=%v", path, who, scaleCapability, got["capabilities"])
	}
}

func portfolioRead(t *testing.T, h portfolioRoutes, r *http.Request) map[string]any {
	t.Helper()
	r, closeOutput := beginRequestResourceReads(r)
	defer closeOutput()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var body map[string]any
	if w.Code != http.StatusOK || w.Body.Len() > store.MetadataRecordPageMaxBytes || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("%s %s returned %d (%d bytes) %s body=%s", r.URL.Path, r.URL.Query().Get("kind"), w.Code, w.Body.Len(), h.work(), w.Body)
	}
	return body
}

func portfolioMixed(t *testing.T, repo *store.SQLiteStore) (policyDifferentialFixture, *domain.APIKey) {
	t.Helper()
	f := queryWindowRoutesFixture(t, repo)
	actor := f.principals[1].user
	key := queryWindowRoutesKey(idgen.New("portfolio-"), actor, &domain.APIKey{Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}})
	at := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.portfolio", "", nil, func(data *domain.Bootstrap) error {
		var private string
		for _, project := range data.Projects {
			if project.ID == "m2-unrelated" {
				private = project.TeamIDs[0]
			}
		}
		if private == "" {
			return fmt.Errorf("missing private team")
		}
		data.APIKeys = append(data.APIKeys, *key)
		data.Projects = []domain.Project{
			{ID: "open", Name: "Open", TeamIDs: []string{f.public}, Status: data.ProjectStatuses[0], Lead: &actor, DependencyIDs: []string{"private"}, Milestones: []domain.ProjectMilestone{{ID: "mile", Name: "Plan", Description: "detail"}}},
			{ID: "archived", Name: "Archived", TeamIDs: []string{f.public}, ArchivedAt: &at, Priority: 1},
			{ID: "private", Name: "Private", TeamIDs: []string{private}},
		}
		data.Initiatives = []domain.Initiative{
			{ID: "parent", Name: "Parent", Status: "active", Owner: &actor, ProjectIDs: []string{"open", "private"}},
			{ID: "child", Name: "Child", Status: "active", ParentInitiativeIDs: []string{"parent"}, ProjectIDs: []string{"archived"}},
			{ID: "hidden", Name: "Hidden", LeadTeamID: private, ProjectIDs: []string{"private"}},
		}
		data.ProjectUpdates = map[string][]domain.ProjectUpdate{"open": {{ID: "latest", ProjectID: "open", CreatedAt: at, Health: "onTrack"}, {ID: "older", ProjectID: "open", CreatedAt: at.Add(-time.Hour)}}, "archived": {}}
		data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{"parent": {{ID: "update", InitiativeID: "parent", CreatedAt: at}}}
		data.Documents = []domain.Document{
			{ID: "linked", SlugID: "linked-slug", Title: "Linked", Icon: "book", Color: "blue", Creator: actor, ProjectIDs: []string{"open", "private"}, TeamIDs: []string{f.public}, ArchivedAt: &at, CreatedAt: at},
			{ID: "restricted", Title: "Restricted", Creator: actor, Restricted: true, TeamIDs: []string{private}, CreatedAt: at},
		}
		for i := range 900 {
			data.Documents = append(data.Documents, domain.Document{ID: fmt.Sprintf("doc-%d", i), Title: "Document", Creator: actor, CreatedAt: at})
		}
		for _, p := range f.principals {
			settings := data.UserSettings[p.user.ID]
			settings.UserID, settings.UpdatedAt = p.user.ID, at
			data.UserSettings[p.user.ID] = settings
			for _, id := range []string{"linked", "restricted"} {
				data.Favorites = append(data.Favorites, domain.Favorite{ID: p.user.ID + id, UserID: p.user.ID, ResourceType: "document", ResourceID: id, CreatedAt: at})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, key
}

func TestPortfolioRoomParity(t *testing.T) {
	scaleOptions(t)
	for _, repo := range scaleServerTestStores(t) {
		f, key := portfolioMixed(t, repo)
		workspace := f.data.Workspace.URLKey
		cold, scope := store.WithColdScope(t.Context(), "GET /api/sync/records")
		defer scope.Close()
		legacy, err := repo.ColdRequestView(cold, workspace)
		if err != nil || legacy.BoundedMetadataEnabled() || !repo.BoundedMetadataEnabled() {
			t.Fatalf("expected separate snapshot readers: %v", err)
		}
		old, current := portfolioHandler(legacy), portfolioHandler(repo)
		grouped := scaleProjectQuery()
		grouped.Display.Grouping, grouped.Display.SubGrouping = "Priority", "Status"
		for _, p := range []struct {
			index int
			key   *domain.APIKey
		}{{1, nil}, {2, nil}, {3, nil}, {1, key}} {
			user := f.principals[p.index].user
			for _, path := range []string{portfolioManifest, scalePath("projects", grouped, "", 100), scalePath("initiatives", scaleProjectQuery(), "", 100)} {
				want := portfolioRead(t, old, portfolioRequest(f, user, p.key, path))
				got := portfolioRead(t, current, portfolioRequest(f, user, p.key, path))
				portfolioCompare(t, path, want, got, fmt.Sprintf("%s, team key=%t", f.principals[p.index].name, p.key != nil))
			}
		}
	}
}

func TestPortfolioRoomBehind(t *testing.T) {
	scaleOptions(t)
	for _, repo := range scaleServerTestStores(t) {
		// The independent probe still holds the generation from before the mixed records.
		f, _ := portfolioMixed(t, repo)
		current, behind := portfolioHandler(repo), portfolioHandler(f.probe)
		user := f.principals[2].user
		for _, path := range []string{portfolioManifest, scalePath("projects", scaleProjectQuery(), "", 100), scalePath("initiatives", scaleProjectQuery(), "", 100)} {
			want := portfolioRead(t, current, portfolioRequest(f, user, nil, path))
			got := portfolioRead(t, behind, portfolioRequest(f, user, nil, path))
			portfolioCompare(t, path, want, got, "peer")
		}
	}
}

func TestPortfolioRoomLarge(t *testing.T) {
	const projects, documents = 1200, 1500
	scaleOptions(t)
	for _, repo := range scaleServerTestStores(t) {
		f := queryWindowRoutesFixture(t, repo)
		ws := f.data.Workspace
		members, err := repo.ListMembers(t.Context(), ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, 1500-len(members))
		members, err = repo.ListMembers(t.Context(), ws.ID)
		if err != nil || len(members) != 1500 {
			t.Fatalf("people=%d: %v", len(members), err)
		}
		err = repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.portfolio", "", nil, func(data *domain.Bootstrap) error {
			data.Users = nil
			for _, m := range members {
				data.Users = append(data.Users, m.User)
			}
			data.Projects = make([]domain.Project, projects)
			for i := range data.Projects {
				data.Projects[i] = domain.Project{ID: fmt.Sprintf("project-%04d", i), Name: fmt.Sprintf("Project %d", i), Status: data.ProjectStatuses[0], TeamIDs: []string{f.public}, Position: float64(i)}
			}
			data.Initiatives = make([]domain.Initiative, 300)
			for i := range data.Initiatives {
				data.Initiatives[i] = domain.Initiative{ID: fmt.Sprintf("initiative-%03d", i), Name: fmt.Sprintf("Initiative %d", i), Status: "active", LeadTeamID: f.public, ProjectIDs: []string{data.Projects[i].ID}, Position: float64(i)}
			}
			data.Documents = make([]domain.Document, documents)
			for i := range data.Documents {
				data.Documents[i] = domain.Document{ID: fmt.Sprintf("document-%04d", i), Title: "Document", Creator: data.Viewer, TeamIDs: []string{f.public}, ProjectIDs: []string{data.Projects[i%len(data.Projects)].ID}}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for {
			remaining, err := repo.RepairRecordJournal(t.Context(), ws.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !remaining {
				break
			}
		}
		// A bulk seed can defer journal and catalog updates to the repair pass.
		if report, err := repo.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
			t.Fatalf("fixture metadata did not become ready: %v, incomplete collections=%d", err, report.IncompleteCollections)
		}
		if err := repo.RefreshInstalledMetadataSource(t.Context(), ws.URLKey); err != nil {
			t.Fatal(err)
		}
		h := portfolioHandler(repo)
		logs := captureServerLogs(t)
		peak, denied := 0, 0
		stop := repo.ObserveMetadataWorkForTesting(func(held, requested int, refused bool) {
			if refused {
				denied = max(denied, held+requested)
			} else {
				peak = max(peak, held+requested)
			}
		})
		defer func() {
			stop()
			t.Logf("portfolio peak=%d refusedTotal=%d %s", peak, denied, h.work())
			if t.Failed() {
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.Contains(line, `msg="sync `) {
						t.Log(line)
					}
				}
			}
		}()
		parallelOK := t.Run("parallel", func(t *testing.T) {
			// Hold both outputs through the second response even if the database serializes reads.
			start, done := make(chan struct{}), make(chan string, 2)
			for i, kind := range []string{"projects", "initiatives"} {
				r, release := beginRequestResourceReads(portfolioRequest(f, f.principals[i+1].user, nil, scalePath(kind, scaleProjectQuery(), "", 1)))
				t.Cleanup(release)
				go func() {
					<-start
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					if w.Code != http.StatusOK {
						done <- fmt.Sprintf("%s status=%d %s body=%s", kind, w.Code, h.work(), w.Body)
						return
					}
					done <- ""
				}()
			}
			close(start)
			for range 2 {
				if failure := <-done; failure != "" {
					t.Error(failure)
				}
			}
		})
		if f.routeWork(t, repo, nil) != 0 {
			t.Fatal("window work still held after both outputs closed")
		}
		if !parallelOK {
			// Report the store error separately from the HTTP error and any
			// contention between the two outputs.
			read, err := repo.BeginSnapshotRead(t.Context(), ws.URLKey, f.principals[1].user.ID, false)
			t.Logf("single admin snapshot: err=%v %s", err, h.work())
			read.Close()
		}
		for _, p := range f.principals[1:4] {
			t.Run(p.name, func(t *testing.T) {
				manifest := portfolioRead(t, h, portfolioRequest(f, p.user, nil, portfolioManifest))
				if manifest["workspaceId"] != ws.ID || manifest["viewerId"] != p.user.ID {
					t.Fatal("wrong manifest scope")
				}
				for _, kind := range []string{"projects", "initiatives"} {
					total := projects
					if kind == "initiatives" {
						total = 300
					}
					q := scaleProjectQuery()
					page := portfolioRead(t, h, portfolioRequest(f, p.user, nil, scalePath(kind, q, "", 100)))
					if kind == "initiatives" && p.name == "guest-explicit" {
						// Guests do not see initiatives.
						if page["total"] != float64(0) || len(page["items"].([]any)) != 0 {
							t.Fatalf("guest initiatives total=%v", page["total"])
						}
						continue
					}
					cursor, _ := page["nextCursor"].(string)
					if page["total"] != float64(total) || len(page["items"].([]any)) != 100 || cursor == "" {
						t.Fatalf("%s total=%v", kind, page["total"])
					}
					next := portfolioRead(t, h, portfolioRequest(f, p.user, nil, scalePath(kind, q, cursor, 100)))
					if next["offset"] != float64(100) || next["revision"] != page["revision"] {
						t.Fatalf("%s continuation differs", kind)
					}
				}
			})
		}
	}
}
