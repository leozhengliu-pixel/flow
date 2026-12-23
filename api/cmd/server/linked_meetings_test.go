package main

import (
	"context"
	"encoding/json"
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

// linkedMeetingFixture adds an issue of the public and one of the private team,
// and returns meetings that name them.
func linkedMeetingFixture(data *domain.Bootstrap, f policyDifferentialFixture, prefix, private string, author domain.User, now time.Time) []domain.Meeting {
	open, closed := prefix+"open-issue", prefix+"closed-issue"
	for index, spec := range [][2]string{{open, f.public}, {closed, private}} {
		data.Issues = append(data.Issues, domain.Issue{
			ID: spec[0], Identifier: spec[1] + "-9" + string(rune('0'+index)), Number: 90 + index, Title: "Linked issue", Team: domain.Team{ID: spec[1], Key: spec[1], Private: spec[1] == private},
			State: domain.WorkflowState{ID: prefix + "state", Type: "backlog"}, Creator: author, CreatedAt: now, UpdatedAt: now,
		})
	}
	meeting := func(name string, teams []string, issues ...string) domain.Meeting {
		return domain.Meeting{ID: prefix + name, Title: "Current " + name, OrganizerID: author.ID, TeamIDs: teams, IssueIDs: issues, StartsAt: now}
	}
	return []domain.Meeting{
		meeting("linked-open", nil, open), meeting("linked-both", nil, open, closed), meeting("linked-closed", nil, closed),
		meeting("linked-removed", nil, open, prefix+"removed-issue"), meeting("linked-team", []string{f.public}, open, closed),
	}
}

// A meeting without teams is listed for the people who read all its issues,
// as in the projection that has the issues loaded.
func TestMeetingListFollowsLinkedIssues(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		author, outsider, insider := f.principals[1].user, f.principals[2].user, f.principals[4].user
		now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
		private, prefix := "", idgen.New("linked-")
		directory, _ := repo.WorkspaceMetadata(workspace)
		for _, team := range directory.Teams {
			if team.Private {
				private = team.ID
			}
		}
		limited := func(teams ...string) *domain.APIKey {
			return &domain.APIKey{ID: "meeting-key", Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: teams}
		}
		var meetings []domain.Meeting
		save := func(values []domain.Meeting) {
			t.Helper()
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "content.meeting_fixture", prefix, nil, func(data *domain.Bootstrap) error {
				if values == nil {
					meetings = linkedMeetingFixture(data, f, prefix, private, author, now)
					values = meetings
				}
				saveSettingCollection(data, meetingsSettingsKey, values)
				entries := []domain.FeedItem{}
				for _, item := range values {
					entries = append(entries, domain.FeedItem{ID: "entry-" + item.ID, Type: "meeting.created", ActorID: author.ID, ResourceType: "meeting", ResourceID: item.ID, CreatedAt: now})
				}
				saveSettingCollection(data, feedSettingsKey, entries)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		save(nil)
		readers := []struct {
			name string
			user domain.User
			key  *domain.APIKey
			want []string
		}{
			{"member of both teams", author, nil, []string{"linked-open", "linked-both", "linked-closed", "linked-team"}},
			{"member of the private team", insider, nil, []string{"linked-open", "linked-both", "linked-closed", "linked-team"}},
			{"member outside the private team", outsider, nil, []string{"linked-open", "linked-team"}},
			{"key limited to the public team", author, limited(f.public), []string{"linked-open"}},
			{"key limited to the private team", author, limited(private), []string{"linked-closed"}},
			{"key limited to both teams", author, limited(f.public, private), []string{"linked-open", "linked-both", "linked-closed", "linked-team"}},
			{"key without teams", author, limited(), []string{}},
		}
		names := func(items []domain.Meeting) []string {
			result := []string{}
			for _, item := range items {
				result = append(result, strings.TrimPrefix(item.ID, prefix))
			}
			return result
		}
		list := func(t *testing.T, source *store.SQLiteStore, r *http.Request) []string {
			t.Helper()
			r.Method, r.URL.Path = http.MethodGet, "/api/meetings"
			if _, err := (&server{store: source}).workspaceDataWithError(r); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			(&server{store: source}).listMeetings(w, r)
			var page contentPage[domain.Meeting]
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil {
				t.Fatalf("meetings status=%d body=%.200s", w.Code, w.Body.String())
			}
			return names(page.Items)
		}
		modes := map[string]*store.SQLiteStore{"complete": repo, "bounded": f.probe}
		for mode, source := range modes {
			for _, reader := range readers {
				t.Run(mode+"/"+reader.name, func(t *testing.T) {
					r := f.request(reader.user, reader.key, nil)
					r = r.WithContext(store.WithColdWork(r.Context(), "request"))
					loaded, _, err := repo.BootstrapForUser(r.Context(), workspace, reader.user.ID)
					if err != nil {
						t.Fatal(err)
					}
					filterBootstrapForAPIKey(&loaded, r)
					if got := names(settingCollection[domain.Meeting](loaded, meetingsSettingsKey)); !slices.Equal(got, reader.want) {
						t.Errorf("with loaded issues = %v, want %v", got, reader.want)
					}
					if got := list(t, source, r); !slices.Equal(got, reader.want) {
						t.Errorf("listed = %v, want %v", got, reader.want)
					}
				})
			}
		}

		// A read that fails on the way is an error, never a list with gaps.
		for mode, source := range modes {
			for _, reader := range []int{0, 3} {
				for path, list := range map[string]func(*server, http.ResponseWriter, *http.Request){"/api/meetings": (*server).listMeetings, "/api/feed": (*server).listFeedItems} {
					read := func(failAt int) (*httptest.ResponseRecorder, int) {
						r := f.request(readers[reader].user, readers[reader].key, nil)
						ctx, cancel := context.WithCancel(store.WithColdWork(r.Context(), "request"))
						defer cancel()
						count := 0
						r = r.WithContext(store.WithSQLStatementObserver(ctx, func(string) {
							if count++; count == failAt {
								cancel()
							}
						}))
						r.Method, r.URL.Path = http.MethodGet, path
						w := httptest.NewRecorder()
						list(&server{store: source}, w, r)
						return w, count
					}
					complete, statements := read(0)
					if complete.Code != http.StatusOK || !strings.Contains(complete.Body.String(), prefix+"linked-open") {
						t.Fatalf("%s %s: status=%d %.200s", mode, path, complete.Code, complete.Body.String())
					}
					for failAt := 1; failAt <= statements; failAt++ {
						if w, _ := read(failAt); w.Code == http.StatusOK && w.Body.String() != complete.Body.String() {
							t.Errorf("%s %s %s: statement %d of %d failed and the list is %.200s", mode, readers[reader].name, path, failAt, statements, w.Body.String())
						}
					}
				}
			}
		}

		// The issues of all meetings are looked up together.
		counts := map[string][]int{}
		for _, size := range []int{1, 50} {
			values := []domain.Meeting{}
			for index := range size {
				item := meetings[0]
				item.ID += "-" + string(rune('a'+index/26)) + string(rune('a'+index%26))
				values = append(values, item)
			}
			save(values)
			for mode, source := range modes {
				for _, reader := range []int{0, 3} {
					r := f.request(readers[reader].user, readers[reader].key, nil)
					r = r.WithContext(store.WithColdWork(r.Context(), "request"))
					list(t, source, r.Clone(r.Context()))
					count := 0
					r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { count++ }))
					if got := list(t, source, r); len(got) == 0 {
						t.Fatalf("%s: no meeting of %d listed", mode, size)
					}
					name := mode + "/" + readers[reader].name
					counts[name] = append(counts[name], count)
				}
			}
		}
		for name, count := range counts {
			t.Logf("%s: %d statements for 1 meeting, %d for 50", name, count[0], count[1])
			if count[0] != count[1] {
				t.Errorf("%s: statements grow with the meetings: %v", name, count)
			}
		}
	}
}
