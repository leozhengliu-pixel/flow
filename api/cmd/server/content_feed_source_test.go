package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// A feed entry shows its post, meeting or dashboard as the reader may see it now.
func TestContentFeedFollowsItsSource(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		author, outsider, insider := f.principals[1].user, f.principals[2].user, f.principals[4].user
		now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
		private := ""
		directory, _ := repo.WorkspaceMetadata(workspace)
		for _, team := range directory.Teams {
			if team.Private {
				private = team.ID
			}
		}
		if private == "" {
			t.Fatal("fixture has no private team")
		}
		prefix := idgen.New("feed-source-")
		entry := func(name, kind string, teams ...string) domain.FeedItem {
			return domain.FeedItem{ID: prefix + "entry-" + name, Type: kind + ".created", ActorID: author.ID, ResourceType: kind, ResourceID: prefix + name, TeamIDs: teams, Title: "Copied " + name, Body: "Copied body " + name, CreatedAt: now}
		}
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "content.feed_fixture", prefix, nil, func(data *domain.Bootstrap) error {
			post := func(name string, teams ...string) domain.Post {
				return domain.Post{ID: prefix + name, Title: "Current " + name, Body: "Current body " + name, CreatorID: author.ID, TeamIDs: teams, CreatedAt: now, UpdatedAt: now}
			}
			saveSettingCollection(data, postsSettingsKey, []domain.Post{post("open-post", f.public), post("narrowed-post", private), post("everyone-post"), post("shared-post", private, f.public)})
			meetings, entries := linkedMeetingFixture(data, f, prefix, private, author, now), []domain.FeedItem{}
			for _, meeting := range meetings {
				entries = append(entries, entry(strings.TrimPrefix(meeting.ID, prefix), "meeting", meeting.TeamIDs...))
			}
			saveSettingCollection(data, meetingsSettingsKey, append(meetings, []domain.Meeting{
				{ID: prefix + "open-meeting", Title: "Current open-meeting", OrganizerID: author.ID, TeamIDs: []string{f.public}, StartsAt: now},
				{ID: prefix + "narrowed-meeting", Title: "Current narrowed-meeting", OrganizerID: author.ID, TeamIDs: []string{private}, StartsAt: now},
				{ID: prefix + "plain-meeting", Title: "Current plain-meeting", OrganizerID: author.ID, StartsAt: now},
			}...))
			saveSettingCollection(data, dashboardsSettingsKey, []domain.Dashboard{
				{ID: prefix + "open-dashboard", Name: "Current open-dashboard", OwnerID: author.ID, Visibility: "workspace"},
				{ID: prefix + "own-dashboard", Name: "Current own-dashboard", OwnerID: author.ID, Visibility: "private"},
			})
			saveSettingCollection(data, feedSettingsKey, append(entries, []domain.FeedItem{
				entry("open-post", "post", f.public), entry("narrowed-post", "post", f.public), entry("everyone-post", "post"), entry("removed-post", "post", f.public), entry("shared-post", "post", f.public),
				entry("open-meeting", "meeting", f.public), entry("narrowed-meeting", "meeting", f.public), entry("plain-meeting", "meeting"),
				entry("open-dashboard", "dashboard"), entry("own-dashboard", "dashboard"),
			}...))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		open := []string{"open-post", "everyone-post", "open-meeting", "plain-meeting", "open-dashboard", "shared-post"}
		narrowed := []string{"narrowed-post", "narrowed-meeting"}
		readers := []struct {
			name    string
			user    domain.User
			key     *domain.APIKey
			visible []string
		}{
			{"author", author, nil, append(append([]string{"own-dashboard"}, narrowed...), open...)},
			{"member of the private team", insider, nil, append(append([]string{}, narrowed...), open...)},
			{"member outside the private team", outsider, nil, open},
			{"key limited to the public team", author, &domain.APIKey{ID: "feed-key", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}, append([]string{"own-dashboard"}, open...)},
		}
		for mode, source := range map[string]*store.SQLiteStore{"complete": repo, "bounded": f.probe} {
			for _, reader := range readers {
				t.Run(mode+"/"+reader.name, func(t *testing.T) {
					r := f.request(reader.user, reader.key, nil)
					r = r.WithContext(store.WithColdWork(r.Context(), "request"))
					r.Method, r.URL.Path = http.MethodGet, "/api/feed"
					service := &server{store: source}
					w := httptest.NewRecorder()
					service.listFeedItems(w, r)
					if w.Code != http.StatusOK {
						t.Fatalf("feed status=%d body=%.200s", w.Code, w.Body.String())
					}
					data, err := service.workspaceDataWithError(r)
					if err != nil {
						t.Fatal(err)
					}
					settings, err := json.Marshal(data.Settings[feedSettingsKey])
					if err != nil {
						t.Fatal(err)
					}
					if text := string(settings); text != "[]" {
						t.Errorf("the settings carry stored entries: %.200s", text)
					}
					text := w.Body.String()
					for _, item := range []string{"open-post", "everyone-post", "open-meeting", "plain-meeting", "open-dashboard", "shared-post", "narrowed-post", "narrowed-meeting", "own-dashboard", "removed-post"} {
						want := slices.Contains(reader.visible, item)
						if got := strings.Contains(text, prefix+"entry-"+item); got != want {
							t.Errorf("feed contains %s=%t, want %t", item, got, want)
						}
						if want && !strings.Contains(text, "Current "+item) {
							t.Errorf("feed shows an earlier text of %s", item)
						}
					}
					// It names no team this reader cannot see, nor finds by one.
					readsPrivate := slices.Contains(reader.visible, "narrowed-post")
					if got := strings.Contains(text, `"`+private+`"`); got != readsPrivate {
						t.Errorf("feed names the private team=%t, want %t", got, readsPrivate)
					}
					for team, want := range map[string]bool{private: readsPrivate, f.public: true} {
						byTeam := httptest.NewRecorder()
						q := r.Clone(r.Context())
						q.URL.RawQuery = "teamId=" + team
						service.listFeedItems(byTeam, q)
						if got := strings.Contains(byTeam.Body.String(), prefix+"entry-shared-post"); byTeam.Code != http.StatusOK || got != want {
							t.Errorf("the shared post by team %s: found=%t, want %t (%d)", team, got, want, byTeam.Code)
						}
					}
					// The feed names exactly the meetings of the person's meeting list.
					r.URL.Path = "/api/meetings"
					meetings := httptest.NewRecorder()
					service.listMeetings(meetings, r)
					var feed contentPage[domain.FeedItem]
					var listed contentPage[domain.Meeting]
					if err := errors.Join(json.Unmarshal(w.Body.Bytes(), &feed), json.Unmarshal(meetings.Body.Bytes(), &listed)); err != nil {
						t.Fatal(err)
					}
					named, want := []string{}, []string{}
					for _, item := range feed.Items {
						if item.ResourceType == "meeting" {
							named = append(named, item.ResourceID)
						}
					}
					for _, item := range listed.Items {
						want = append(want, item.ID)
					}
					slices.Sort(named)
					slices.Sort(want)
					if len(want) == 0 || !slices.Equal(named, want) {
						t.Errorf("feed meetings = %v, meeting list = %v", named, want)
					}
				})
			}
		}
	}
}
