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
	result.UnreadCount, _ = rules.pulseUnread(viewer, result.LastSeenAt, q.Now)
	search := strings.ToLower(q.Search)
	refs := rules.comparisonReferences(r, viewer)
	var last *store.PulseFeedEntry
	for _, e := range entries {
		if !rules.sourceShown(viewer, e) || q.View == "created" && e.AuthorID != viewer.ID {
			continue
		}
		if !rules.pulseSearchMatch(e, search) {
			ok, err := read.MatchSearch(r.Context(), e, search)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				continue
			}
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
		at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.pulse_pages", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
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
			read, found, err := repo.BeginPulseRead(t.Context(), workspace, true)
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
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		user := f.data.Viewer
		workspace := f.data.Workspace.URLKey
		if err := f.probe.EditInstalledMetadataFixtureForTesting(t.Context(), workspace, []string{"workspaceSettings", "projects", "projectUpdates"}, func(data *domain.Bootstrap) {
			data.WorkspaceSettings.FeatureFlags["pulse"] = true
			data.Projects = []domain.Project{{ID: "large", TeamIDs: []string{f.public}}}
			updates := make([]domain.ProjectUpdate, 50000)
			for i := range updates {
				updates[i] = domain.ProjectUpdate{ID: fmt.Sprintf("u%05d", i), ProjectID: "large", Body: "Report", User: user, CreatedAt: time.Unix(int64(i), 0).UTC()}
			}
			data.ProjectUpdates = map[string][]domain.ProjectUpdate{"large": updates}
		}); err != nil {
			t.Fatal(err)
		}
		svc := &server{store: f.probe}
		defer f.probe.SetMetadataWorkLimitForTesting(64 << 20)()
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
			if w.Code == 200 || f.probe.MetadataWorkUsedForTesting() != 0 {
				t.Fatal("expected failure and released work", cancelled, w.Code)
			}
		}
	}
}
