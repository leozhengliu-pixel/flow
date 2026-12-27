package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func eagerPulseIndex(projectUpdates map[string][]domain.ProjectUpdate, initiativeUpdates map[string][]domain.InitiativeUpdate, users []domain.User) ([]*store.PulseFeedEntry, []*store.PulseFeedEntry) {
	handles := make(map[string]string, len(users)*3)
	for _, user := range users {
		for _, handle := range []string{user.Email, user.Name, strings.ReplaceAll(user.DisplayName, " ", ""), user.Username} {
			if handle = strings.ToLower(strings.TrimSpace(handle)); handle != "" {
				handles[handle] = user.ID
			}
		}
	}
	entries := []*store.PulseFeedEntry{}
	add := func(kind, sourceID, id, body string, bodyData map[string]any, health string, createdAt time.Time, author domain.User, comments int, reactions map[string][]string) {
		count := 0
		for _, users := range reactions {
			count += len(users)
		}
		entry := &store.PulseFeedEntry{Kind: kind, SourceID: sourceID, UpdateID: id, CreatedAt: createdAt, AuthorID: author.ID, Health: health, Comments: comments, Reactions: count}
		entry.Score = store.PulsePopularScore(comments, count, createdAt)
		entry.Mentions = store.PulseMentions(body, bodyData, handles)
		entry.Search = strings.ToLower(body + "\n" + author.DisplayName + "\n" + author.Name)
		entries = append(entries, entry)
	}
	for sourceID, updates := range projectUpdates {
		for _, update := range updates {
			add("project", sourceID, update.ID, update.Body, update.BodyData, update.Health, update.CreatedAt, update.User, len(update.Comments), update.Reactions)
		}
	}
	for sourceID, updates := range initiativeUpdates {
		for _, update := range updates {
			add("initiative", sourceID, update.ID, update.Body, update.BodyData, update.Health, update.CreatedAt, update.User, len(update.Comments), update.Reactions)
		}
	}
	recent := slices.Clone(entries)
	slices.SortFunc(recent, store.ComparePulseRecent)
	popular := entries
	slices.SortFunc(popular, store.ComparePulsePopular)
	return recent, popular
}

// Compose from both eager orders and all mentions, independently of the
// request's cursor pushdown, lazy filtering and selected detail reads.
func eagerPulsePage(t *testing.T, r *http.Request, read *store.PulseRead, viewer pulseViewer, q pulseFeedQuery) pulseFeedResponse {
	t.Helper()
	rules := newPulseRules(read.Snapshot)
	entries := read.Snapshot.Recent
	if q.View == "popular" {
		entries = read.Snapshot.Popular
	}
	cursor, err := decodePulseCursor(q.Cursor, q.View)
	if err != nil {
		t.Fatal(err)
	}
	if cursor != nil {
		cmp := pulseCompare(q.View)
		i, found := slices.BinarySearchFunc(entries, cursor, cmp)
		if found {
			i++
		}
		entries = entries[i:]
	}
	result := pulseFeedResponse{Items: []pulseFeedItem{}, LastSeenAt: pulseLastSeen(read.Snapshot, viewer.ID)}
	for _, e := range read.Snapshot.Recent {
		if !e.CreatedAt.After(pulseUnreadSince(result.LastSeenAt, q.Now)) || result.UnreadCount >= pulseUnreadCap {
			break
		}
		if why, _ := rules.forMeReasons(viewer, e); e.AuthorID != viewer.ID && rules.sourceShown(viewer, e) && len(why) > 0 {
			result.UnreadCount++
		}
	}
	search := strings.ToLower(q.Search)
	refs := rules.comparisonReferences(r, viewer)
	var last *store.PulseFeedEntry
	for _, e := range entries {
		if !rules.sourceShown(viewer, e) || q.View == "created" && e.AuthorID != viewer.ID {
			continue
		}
		if !rules.pulseSearchMatch(e, search) {
			continue
		}
		if slices.ContainsFunc(q.Filters, func(c pulseFilterConfig) bool { return !rules.pulseFiltersMatch(e, c, q.Now) }) {
			continue
		}
		why, sub := rules.forMeReasons(viewer, e)
		if q.View == "following" && len(why) == 0 {
			continue
		}
		if len(result.Items) == q.Limit {
			result.NextCursor = encodePulseCursor(q.View, last)
			break
		}
		if q.View != "following" {
			why = nil
		}
		item, ok := rules.pulseItem(e, why, sub, refs)
		if !ok {
			t.Fatal("missing eager update", e.ItemID())
		}
		if item.Kind == "initiative" {
			following := viewer.InitiativeProjectUpdates[e.SourceID]
			item.ProjectUpdatesSubscribed = &following
		}
		result.Items = append(result.Items, item)
		last = e
	}
	return result
}

func TestPulseLightPages(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		member := f.principals[2].user
		var users []domain.User
		at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.pulse_pages", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			users = slices.Clone(data.Users)
			data.Projects = append(data.Projects, domain.Project{ID: "plain", Name: "Launch", TeamIDs: []string{f.public}, Status: domain.ProjectStatus{ID: "active", Type: "started"}, LabelIDs: []string{"blue"}}, domain.Project{ID: "past", ArchivedAt: &at, TeamIDs: []string{f.public}})
			data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "plan", Name: "Plan", LeadTeamID: f.public, ProjectIDs: []string{"plain"}})
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
			deleted := domain.User{ID: "gone", Deleted: true, Name: "Deleted user"}
			for i, source := range []string{"plain", "plain", "plain", "m2-unrelated", "past", "plain", "plain"} {
				u := domain.ProjectUpdate{ID: fmt.Sprint("u", i), ProjectID: source, Body: "Report", Health: "onTrack", CreatedAt: at, User: data.Viewer}
				switch i {
				case 0:
					u.User = deleted
					u.Body += " @" + member.Email
					u.Health = "atRisk"
				case 1:
					u.User = member
					u.Comments = []domain.Comment{{ID: "c", Body: "Comment", User: member}}
				case 2:
					u.BodyData = map[string]any{"type": "userMention", "id": member.ID}
					u.Reactions = map[string][]string{"like": {member.ID, data.Viewer.ID}}
				case 5, 6:
					u.User = member
					u.CreatedAt = at.Add(-time.Duration(i) * time.Hour)
				}
				data.ProjectUpdates[source] = append(data.ProjectUpdates[source], u)
			}
			data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{"plan": {{ID: "u0", InitiativeID: "plan", CreatedAt: at, User: member, Body: "Report"}}}
			data.SavedViews = append(data.SavedViews, domain.SavedView{ID: "reports", Resource: "pulse", Filters: json.RawMessage(`[{"field":"health","operator":"isNot","values":["atRisk"]}]`)})
			for _, p := range f.principals {
				settings := data.UserSettings[p.user.ID]
				settings.UserID = p.user.ID
				settings.FeedLastSeenTime = at.Add(-time.Hour).Format(time.RFC3339Nano)
				data.UserSettings[p.user.ID] = settings
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
			t.Fatal(err)
		}
		svc := &server{store: f.probe}
		f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
			r := f.literalRequest(user, key, nil)
			r.Method, r.URL.Path = http.MethodGet, "/api/pulse/feed"
			read, found, err := repo.BeginPulseRead(t.Context(), workspace, false)
			if err != nil || !found {
				t.Fatal(found, err)
			}
			defer read.Close()
			viewer, err := (&server{store: repo}).pulseRequestViewer(r, read.Snapshot)
			if user.ID == f.principals[3].user.ID {
				w := httptest.NewRecorder()
				svc.getPulseFeed(w, r)
				if w.Code != http.StatusForbidden {
					t.Fatal("guest", w.Code)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := read.LoadUserSettings(t.Context(), user.ID); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"plain", "m2-unrelated", "past", "plan"} {
				kind := "project"
				if id == "plan" {
					kind = "initiative"
				}
				if err := read.LoadUpdates(t.Context(), kind, id, nil); err != nil {
					t.Fatal(err)
				}
			}
			read.Snapshot.Recent, read.Snapshot.Popular = eagerPulseIndex(read.Snapshot.ProjectUpdates, read.Snapshot.InitiativeUpdates, users)
			if len(read.Snapshot.Recent) != 8 {
				t.Fatalf("fixture has %d updates", len(read.Snapshot.Recent))
			}
			var mentions int
			for _, entry := range read.Snapshot.Recent {
				if slices.Contains(entry.Mentions, member.ID) {
					mentions++
				}
			}
			if mentions != 2 {
				t.Fatalf("expected both text and structured mentions, got %d", mentions)
			}
			filters := map[string]string{"author": member.ID, "team": f.public, "createdDate": "past-day", "updateType": "initiative", "health": "atRisk", "initiative": "plan", "project": "plain", "projectMember": f.data.Viewer.ID, "projectStatus": "active", "projectStatusType": "started", "projectLabel": "blue"}
			for _, view := range []string{"all", "created", "popular", "following"} {
				queries := []url.Values{{}, {"q": {"Report"}}, {"q": {"deleted user"}}, {"q": {"Launch"}}, {"viewId": {"reports"}, "match": {"any"}, "filter": {`[{"field":"updateType","operator":"is","values":["initiative"]},{"field":"health","operator":"is","values":["onTrack"]}]`}}}
				for field := range pulseFilterFields {
					value, ok := filters[field]
					if !ok {
						t.Fatal("missing filter", field)
					}
					raw, _ := json.Marshal([]pulseFilter{{Field: field, Operator: "is", Values: []string{value}}})
					queries = append(queries, url.Values{"filter": {string(raw)}})
				}
				for _, values := range queries {
					values.Set("view", view)
					values.Set("limit", "2")
					config, err := parsePulseFilterConfig(values.Get("filter"), values.Get("match"))
					if err != nil {
						t.Fatal(err)
					}
					q := pulseFeedQuery{View: view, Limit: 2, Search: values.Get("q"), Filters: []pulseFilterConfig{config}, Now: time.Now().UTC()}
					if values.Has("viewId") {
						q.Filters = append(q.Filters, pulseFilterConfig{Filters: []pulseFilter{{Field: "health", Operator: "isNot", Values: []string{"atRisk"}}}})
					}
					for {
						want := eagerPulsePage(t, r, read, viewer, q)
						r.URL.RawQuery = values.Encode()
						w := httptest.NewRecorder()
						svc.getPulseFeed(w, r)
						expected := httptest.NewRecorder()
						writeJSON(expected, http.StatusOK, want)
						if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), expected.Body.Bytes()) {
							t.Fatalf("%s status %d\n%s\nwant %s", r.URL, w.Code, w.Body, expected.Body)
						}
						if f.probe.MetadataWorkUsedForTesting() != 0 {
							t.Fatal("page retained work")
						}
						if want.NextCursor == "" {
							break
						}
						if q.Cursor == want.NextCursor {
							t.Fatal("cursor did not advance")
						}
						q.Cursor = want.NextCursor
						values.Set("cursor", q.Cursor)
					}
				}
			}
		})
	}
}

func TestPulseLightRoom(t *testing.T) {
	for _, projects := range []int{1, 2000} {
		t.Run(fmt.Sprintf("%d-projects", projects), func(t *testing.T) {
			for _, repo := range scaleServerTestStores(t) {
				f := setupPolicyDifferential(t, repo)
				user := f.data.Viewer
				workspace := f.data.Workspace.URLKey
				if err := f.probe.EditInstalledMetadataFixtureForTesting(t.Context(), workspace, []string{"workspaceSettings", "projects", "projectUpdates", "initiativeUpdates"}, func(data *domain.Bootstrap) {
					data.WorkspaceSettings.FeatureFlags["pulse"] = true
					data.Projects = nil
					data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
					perProject := 50000 / projects
					for i := range projects {
						id := fmt.Sprintf("p%04d", i)
						data.Projects = append(data.Projects, domain.Project{ID: id, TeamIDs: []string{f.public}})
						for j := range perProject {
							k := i*perProject + j
							data.ProjectUpdates[id] = append(data.ProjectUpdates[id], domain.ProjectUpdate{ID: fmt.Sprintf("u%05d", k), ProjectID: id, Body: "Report", User: user, CreatedAt: time.Unix(int64(k), 0).UTC()})
						}
					}
					data.InitiativeUpdates = nil
				}); err != nil {
					t.Fatal(err)
				}
				svc := &server{store: f.probe}
				defer f.probe.SetMetadataWorkLimitForTesting(40_000_000)()
				for _, view := range []string{"all", "created", "popular"} {
					r := f.literalRequest(user, nil, nil)
					r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, "/api/pulse/feed", "view="+view
					w := httptest.NewRecorder()
					svc.getPulseFeed(w, r)
					var page pulseFeedResponse
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 30 || page.NextCursor == "" || page.Items[0].ID != "project:u49999" {
						t.Fatalf("%s status=%d count=%d", view, w.Code, len(page.Items))
					}
					if f.probe.MetadataWorkUsedForTesting() != 0 {
						t.Fatal("page retained work")
					}
				}
				// The recorder reports 200 when a canceled request is left unanswered.
				for _, cancelled := range []bool{false, true} {
					r := f.literalRequest(user, nil, nil)
					r.Method, r.URL.Path = http.MethodGet, "/api/pulse/feed"
					ctx, cancel := context.WithCancel(r.Context())
					if cancelled {
						cancel()
					}
					restore := f.probe.SetMetadataWorkLimitForTesting(1 << 20)
					w := httptest.NewRecorder()
					svc.getPulseFeed(w, r.WithContext(ctx))
					restore()
					cancel()
					if cancelled {
						if w.Body.Len() != 0 {
							t.Fatalf("canceled feed wrote a response, status %d", w.Code)
						}
					} else if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
						t.Fatalf("expected a retryable work refusal, got %d", w.Code)
					}
					if f.probe.MetadataWorkUsedForTesting() != 0 {
						t.Fatal("feed retained work", cancelled, w.Code)
					}
				}
			}
		})
	}
}

func TestPulseLightSparseFollowing(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		user := f.principals[2].user
		workspace := f.data.Workspace.URLKey
		at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
		if err := f.probe.EditInstalledMetadataFixtureForTesting(t.Context(), workspace, []string{"workspaceSettings", "projects", "projectUpdates", "initiativeUpdates", "users", "userSettings"}, func(data *domain.Bootstrap) {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			data.Projects = []domain.Project{{ID: "sparse"}}
			for i := range data.Users {
				if data.Users[i].ID == user.ID {
					data.Users[i].Username = "beforeRename"
				}
			}
			settings := data.UserSettings[user.ID]
			settings.UserID = user.ID
			settings.FeedLastSeenTime = at.Add(-time.Second).Format(time.RFC3339Nano)
			data.UserSettings[user.ID] = settings
			updates := make([]domain.ProjectUpdate, 1200)
			for i := range updates {
				updates[i] = domain.ProjectUpdate{ID: fmt.Sprintf("u%04d", i), ProjectID: "sparse", Body: "Report", User: f.data.Viewer, CreatedAt: at.Add(time.Duration(i) * time.Second)}
				if i < 30 {
					updates[i].BodyData = map[string]any{"type": "userMention", "id": user.ID}
				}
			}
			updates[600].BodyData = map[string]any{"type": "userMention", "id": "another"}
			updates[1199].Body = "@beforeRename"
			updates[1198].Body = "@afterRename"
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{"sparse": updates}
			data.InitiativeUpdates = nil
		}); err != nil {
			t.Fatal(err)
		}
		svc := &server{store: f.probe}
		defer f.probe.SetMetadataWorkLimitForTesting(4 << 20)()
		request := func(path, query string, cancelAt int) *httptest.ResponseRecorder {
			t.Helper()
			r := f.literalRequest(user, nil, nil)
			r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, path, query
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			decoded := 0
			ctx = context.WithValue(ctx, store.PulseMentionDecodeForTesting{}, func() {
				decoded++
				if decoded == cancelAt {
					cancel()
				}
			})
			w := httptest.NewRecorder()
			if path == "/api/pulse/unread" {
				svc.getPulseUnread(w, r.WithContext(ctx))
			} else {
				svc.getPulseFeed(w, r.WithContext(ctx))
			}
			if f.probe.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("retained work", path, query)
			}
			if cancelAt > 0 {
				if decoded != cancelAt || w.Code == 200 && w.Body.Len() > 0 {
					t.Fatal("scan cancellation", decoded, w.Code)
				}
			} else if w.Code != 200 || decoded != 31 {
				t.Fatal(path, query, w.Code, decoded)
			}
			return w
		}
		for _, rename := range []bool{false, true} {
			newest := 1199
			if rename {
				if err := f.probe.EditInstalledMetadataFixtureForTesting(t.Context(), workspace, []string{"users"}, func(data *domain.Bootstrap) {
					for i := range data.Users {
						if data.Users[i].ID == user.ID {
							data.Users[i].Username = "afterRename"
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				newest--
			}
			w := request("/api/pulse/unread", "", 0)
			var unread struct {
				Count    int
				LatestAt time.Time
			}
			if err := json.Unmarshal(w.Body.Bytes(), &unread); err != nil || unread.Count != 31 || !unread.LatestAt.Equal(at.Add(time.Duration(newest)*time.Second)) {
				t.Fatal("recent sparse unread", err, unread)
			}
			for _, view := range []string{"all", "created", "popular"} {
				w := request("/api/pulse/feed", "view="+view, 0)
				var response pulseFeedResponse
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.UnreadCount != 31 {
					t.Fatal(view, err, response.UnreadCount)
				}
			}
			var cursor string
			for page := range 2 {
				w := request("/api/pulse/feed", "view=following&cursor="+url.QueryEscape(cursor), 0)
				var response pulseFeedResponse
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.UnreadCount != 31 {
					t.Fatal(err, response.UnreadCount)
				}
				ids := feedIDs(response)
				if page == 0 {
					if len(ids) != 30 || ids[0] != fmt.Sprintf("project:u%d", newest) || ids[29] != "project:u0001" || response.NextCursor == "" {
						t.Fatal("first page", ids)
					}
				} else if !slices.Equal(ids, []string{"project:u0000"}) || response.NextCursor != "" {
					t.Fatal("last page", ids)
				}
				cursor = response.NextCursor
			}
		}
		request("/api/pulse/feed", "view=following", 3)
	}
}

func TestPulseLightLargeBody(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		user := f.principals[2].user
		body := strings.Repeat("a", 3<<20-len(user.Email)-2) + " @" + user.Email
		if err := f.probe.EditInstalledMetadataFixtureForTesting(t.Context(), f.data.Workspace.URLKey, []string{"workspaceSettings", "projects", "projectUpdates", "initiativeUpdates"}, func(data *domain.Bootstrap) {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			data.Projects = []domain.Project{{ID: "large"}}
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{"large": {{ID: "big", ProjectID: "large", Body: body, User: f.data.Viewer, CreatedAt: time.Now().UTC()}}}
			data.InitiativeUpdates = nil
		}); err != nil {
			t.Fatal(err)
		}
		svc := &server{store: f.probe}
		page := func(limit int) int {
			defer f.probe.SetMetadataWorkLimitForTesting(limit)()
			r := f.literalRequest(user, nil, nil)
			r.Method, r.URL.Path = http.MethodGet, "/api/pulse/feed"
			w := httptest.NewRecorder()
			svc.getPulseFeed(w, r)
			if f.probe.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("retained work")
			}
			if w.Code == 200 {
				var response pulseFeedResponse
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.UnreadCount != 1 || !slices.Equal(feedIDs(response), []string{"project:big"}) {
					t.Fatal(err, response.UnreadCount)
				}
			}
			return w.Code
		}
		f.probe.MetadataWorkPeakForTesting()
		if status := page(64 << 20); status != 200 {
			t.Fatal(status)
		}
		peak := f.probe.MetadataWorkPeakForTesting()
		// Keeping a resolved author is optional and gives way first; the text itself must fit.
		if page(peak) != http.StatusOK || page(peak-4<<10) != http.StatusServiceUnavailable {
			t.Fatal("single-text room", peak)
		}
	}
}

func TestPulseLightViewerMentions(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		user := f.principals[2].user
		workspace := f.data.Workspace.URLKey
		at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
		if err := f.probe.EditInstalledMetadataFixtureForTesting(t.Context(), workspace, []string{"workspaceSettings", "projects", "projectUpdates", "initiativeUpdates", "users", "userSettings"}, func(data *domain.Bootstrap) {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			data.Projects = []domain.Project{{ID: "plain"}}
			for i := range data.Users {
				if data.Users[i].ID == user.ID {
					data.Users[i].Username = "viewer"
				}
			}
			settings := data.UserSettings[user.ID]
			settings.UserID = user.ID
			settings.FeedLastSeenTime = at.Add(-time.Second).Format(time.RFC3339Nano)
			data.UserSettings[user.ID] = settings
			updates := make([]domain.ProjectUpdate, 1200)
			for i := range updates {
				updates[i] = domain.ProjectUpdate{ID: fmt.Sprint(i), ProjectID: "plain", Body: "@someoneElse", User: f.data.Viewer, CreatedAt: at.Add(time.Second)}
			}
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{"plain": updates}
			data.InitiativeUpdates = nil
		}); err != nil {
			t.Fatal(err)
		}
		svc := &server{store: f.probe}
		for _, want := range []int{0, 5} {
			if want != 0 {
				if err := f.probe.EditInstalledMetadataFixtureForTesting(t.Context(), workspace, []string{"initiatives", "initiativeUpdates"}, func(data *domain.Bootstrap) {
					data.Initiatives = []domain.Initiative{{ID: "plan"}}
					data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
					var escaped string
					if err := json.Unmarshal([]byte(`"\u0040viewer"`), &escaped); err != nil {
						t.Fatal(err)
					}
					for i, body := range []string{"@Viewer", "@VIEWER", "@viewer.", escaped, "structured", "@viewer.more", "@viewer@example.test", "@other@viewer", "@viewer+more", "@viewer_2"} {
						u := domain.InitiativeUpdate{ID: fmt.Sprint("mention", i), InitiativeID: "plan", Body: body, User: f.data.Viewer, CreatedAt: at}
						if body == "structured" {
							u.BodyData = map[string]any{"type": "userMention", "id": user.ID}
						}
						data.InitiativeUpdates["plan"] = append(data.InitiativeUpdates["plan"], u)
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			for _, view := range []string{"unread", "all", "created", "popular", "following"} {
				r := f.literalRequest(user, nil, nil)
				r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, "/api/pulse/feed", "view="+view
				decoded := 0
				r = r.WithContext(context.WithValue(r.Context(), store.PulseMentionDecodeForTesting{}, func() { decoded++ }))
				w := httptest.NewRecorder()
				if view == "unread" {
					r.URL.Path = "/api/pulse/unread"
					svc.getPulseUnread(w, r)
				} else {
					svc.getPulseFeed(w, r)
				}
				var result struct{ Count, UnreadCount *int }
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				count := result.UnreadCount
				if view == "unread" {
					count = result.Count
				}
				if w.Code != 200 || count == nil || *count != want || decoded != want {
					t.Fatalf("%s status=%d want unread=%d decodes=%d want=%d", view, w.Code, want, decoded, want)
				}
			}
		}
	}
}

func TestPulseLightOldSidebar(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		if err := f.probe.EditInstalledMetadataFixtureForTesting(t.Context(), f.data.Workspace.URLKey, []string{"workspaceSettings", "projects", "projectUpdates", "initiativeUpdates"}, func(data *domain.Bootstrap) {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			data.Projects = nil
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
			for i := range 300 {
				id := fmt.Sprintf("old%d", i)
				data.Projects = append(data.Projects, domain.Project{ID: id})
				for j := range 10 {
					data.ProjectUpdates[id] = append(data.ProjectUpdates[id], domain.ProjectUpdate{ID: fmt.Sprintf("%d-%d", i, j), ProjectID: id, User: f.data.Viewer, CreatedAt: time.Unix(int64(j), 0).UTC()})
				}
			}
			data.InitiativeUpdates = nil
		}); err != nil {
			t.Fatal(err)
		}
		defer f.probe.SetMetadataWorkLimitForTesting(512 << 10)()
		r := f.literalRequest(f.principals[2].user, nil, nil)
		r.Method, r.URL.Path = http.MethodGet, "/api/pulse/unread"
		w := httptest.NewRecorder()
		(&server{store: f.probe}).getPulseUnread(w, r)
		var result struct{ Count *int }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Count == nil || *result.Count != 0 || f.probe.MetadataWorkUsedForTesting() != 0 {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestPulseLightEqualCursor(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		user := f.data.Viewer
		at := time.Now().UTC().Truncate(time.Second)
		if err := f.probe.EditInstalledMetadataFixtureForTesting(t.Context(), f.data.Workspace.URLKey, []string{"workspaceSettings", "projects", "projectUpdates", "initiativeUpdates"}, func(data *domain.Bootstrap) {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			data.Projects = []domain.Project{{ID: "one"}, {ID: "two"}}
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{}
			for _, project := range data.Projects {
				data.ProjectUpdates[project.ID] = []domain.ProjectUpdate{{ID: "same", ProjectID: project.ID, User: user, CreatedAt: at}}
			}
			data.InitiativeUpdates = nil
		}); err != nil {
			t.Fatal(err)
		}
		svc := &server{store: f.probe}
		for _, view := range []string{"all", "created", "popular", "following"} {
			var cursor, first string
			for page := range 2 {
				r := f.literalRequest(user, nil, nil)
				r.Method, r.URL.Path, r.URL.RawQuery = http.MethodGet, "/api/pulse/feed", "limit=1&view="+view+"&cursor="+url.QueryEscape(cursor)
				w := httptest.NewRecorder()
				svc.getPulseFeed(w, r)
				var result pulseFeedResponse
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || !slices.Equal(feedIDs(result), []string{"project:same"}) || result.Items[0].Source.ID == first || (result.NextCursor != "") != (page == 0) {
					t.Fatal(view, page, w.Code, w.Body)
				}
				cursor, first = result.NextCursor, result.Items[0].Source.ID
			}
		}
	}
}
