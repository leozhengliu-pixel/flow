package main

import (
	"fmt"
	"net/http"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

// A CI credential acts inside its pipeline's scope: an issue of a team the
// pipeline does not cover (or a closed team when it has no teams) is reported
// as unknown, never linked or unlinked, and never as "skipped".
func TestReleaseCIOutOfScopeIssuesAreUnknown(t *testing.T) {
	for _, bounded := range []string{"off", "on"} {
		t.Run("bounded_"+bounded, func(t *testing.T) {
			t.Setenv("FLOW_BOUNDED_METADATA", bounded)
			t.Setenv("FLOW_RECORD_HYDRATION", "on")
			t.Setenv("FLOW_RECORD_JOURNAL", "on")
			for _, repo := range scaleServerTestStores(t) {
				f := resourceAccessScaleFixture(t, repo)
				workspace := f.data.Workspace.URLKey
				teams := f.host.URL + "/api/workspaces/" + workspace + "/teams"
				open := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Open", "key": "RCO"}, "", http.StatusCreated).ID
				closed := authRequest[domain.Team](t, f.admin, http.MethodPost, teams, map[string]any{"name": "Closed", "key": "RCC", "private": true}, "", http.StatusCreated).ID
				openIssue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Open issue", "teamId": open}, workspace, http.StatusCreated)
				secretIssue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Closed issue", "teamId": closed}, workspace, http.StatusCreated)
				ci := func(key, path string, input any, status int) releaseCIResult {
					t.Helper()
					return releaseCICall[releaseCIResult](t, f.host.Config.Handler, http.MethodPost, path, key, input, status)
				}
				for _, teamIDs := range [][]string{nil, {open}} {
					body := map[string]any{"name": fmt.Sprintf("Scoped %d", len(teamIDs)), "type": "scheduled"}
					if teamIDs != nil {
						body["teamIds"] = teamIDs
					}
					pipeline := authRequest[domain.ReleasePipeline](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines", body, workspace, http.StatusCreated)
					if teamIDs != nil && !slices.Equal(pipeline.TeamIDs, teamIDs) {
						authRequest[domain.ReleasePipeline](t, f.admin, http.MethodPatch, f.host.URL+"/api/release-pipelines/"+pipeline.ID, map[string]any{"teamIds": teamIDs}, workspace, http.StatusOK)
					}
					key := authRequest[releasePipelineAccessKey](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines/"+pipeline.ID+"/access-key", nil, workspace, http.StatusCreated)
					result := ci(key.Secret, "/api/release-ci/sync", map[string]any{
						"version":         "1.0.0",
						"issueReferences": []map[string]string{{"identifier": secretIssue.Identifier}, {"identifier": openIssue.Identifier}, {"identifier": "NOPE-999"}},
					}, http.StatusCreated)
					if result.Release.IssueCount != 1 || !slices.Equal(result.UnknownIssueIdentifiers, []string{secretIssue.Identifier, "NOPE-999"}) || len(result.SkippedIssueIdentifiers) != 0 {
						t.Fatalf("teams %v sync = %#v", teamIDs, result)
					}
					done := ci(key.Secret, "/api/release-ci/complete", map[string]any{"version": "1.0.0", "issueReferences": []map[string]string{{"identifier": secretIssue.Identifier}}}, http.StatusOK)
					if slices.Contains(authRequest[domain.Release](t, f.admin, http.MethodGet, f.host.URL+"/api/releases/"+done.Release.ID, nil, workspace, http.StatusOK).IssueIDs, secretIssue.ID) || !slices.Equal(done.UnknownIssueIdentifiers, []string{secretIssue.Identifier}) {
						t.Fatalf("teams %v complete = %#v", teamIDs, done)
					}
				}
				// A revert naming an out-of-scope issue unlinks nothing.
				pipeline := authRequest[domain.ReleasePipeline](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines", map[string]any{"name": "Revert", "type": "scheduled"}, workspace, http.StatusCreated)
				key := authRequest[releasePipelineAccessKey](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines/"+pipeline.ID+"/access-key", nil, workspace, http.StatusCreated)
				created := ci(key.Secret, "/api/release-ci/sync", map[string]any{"version": "2.0.0"}, http.StatusCreated)
				authRequest[domain.Release](t, f.admin, http.MethodPatch, f.host.URL+"/api/releases/"+created.Release.ID, map[string]any{"issueIds": []string{secretIssue.ID}}, workspace, http.StatusOK)
				reverted := ci(key.Secret, "/api/release-ci/sync", map[string]any{"version": "2.0.0", "revertedIssueReferences": []map[string]string{{"identifier": secretIssue.Identifier}}}, http.StatusOK)
				if reverted.Release.IssueCount != 1 {
					t.Fatalf("an out-of-scope revert changed the release: %#v", reverted)
				}
			}
		})
	}
}

// Release CI credentials, automations (status transitions, rollover) and
// outputs (release notes, event payloads) must all stay inside the pipeline's
// authorized scope: out-of-scope private issues are never mutated, rolled over,
// or disclosed, while in-scope issues work normally.
func TestReleaseCIAutomationsAndOutputsIsolatePrivateIssues(t *testing.T) {
	for _, bounded := range []string{"off", "on"} {
		t.Run("bounded_"+bounded, func(t *testing.T) {
			t.Setenv("FLOW_BOUNDED_METADATA", bounded)
			t.Setenv("FLOW_RECORD_HYDRATION", "on")
			t.Setenv("FLOW_RECORD_JOURNAL", "on")
			for _, repo := range scaleServerTestStores(t) {
				f := resourceAccessScaleFixture(t, repo)
				workspace := f.data.Workspace.URLKey
				teamsURL := f.host.URL + "/api/workspaces/" + workspace + "/teams"
				openTeam := authRequest[domain.Team](t, f.admin, http.MethodPost, teamsURL, map[string]any{"name": "Open Auto", "key": "ROA"}, "", http.StatusCreated).ID
				closedTeam := authRequest[domain.Team](t, f.admin, http.MethodPost, teamsURL, map[string]any{"name": "Closed Auto", "key": "RCA", "private": true}, "", http.StatusCreated).ID

				// Configure release status automations on both teams (trigger "*" -> Done state).
				var openDoneState, closedDoneState, openBacklogState, closedBacklogState string
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.release_auto_rules", "", nil, func(data *domain.Bootstrap) error {
					if st := stateForTeamByType(data, openTeam, "completed"); st != nil {
						openDoneState = st.ID
					}
					if st := stateForTeamByType(data, openTeam, "backlog"); st != nil {
						openBacklogState = st.ID
					}
					if st := stateForTeamByType(data, closedTeam, "completed"); st != nil {
						closedDoneState = st.ID
					}
					if st := stateForTeamByType(data, closedTeam, "backlog"); st != nil {
						closedBacklogState = st.ID
					}
					for _, pair := range []struct{ team, done string }{{openTeam, openDoneState}, {closedTeam, closedDoneState}} {
						settings := data.TeamSettings[pair.team]
						settings.ReleaseAutomations = []domain.TeamAutomationRule{{Trigger: "*", Action: pair.done, Enabled: true}}
						data.TeamSettings[pair.team] = settings
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if openDoneState == "" || closedDoneState == "" {
					t.Fatalf("missing completed states: open=%q closed=%q", openDoneState, closedDoneState)
				}

				// Workspace-wide production pipeline (teamIds empty) with auto release notes and rollover enabled.
				pipeline := authRequest[domain.ReleasePipeline](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines", map[string]any{
					"name":                        "Prod Workspace Pipeline",
					"type":                        "scheduled",
					"production":                  true,
					"autoGenerateReleaseNotes":    true,
					"moveOpenIssuesToNextRelease": true,
				}, workspace, http.StatusCreated)
				otherPipeline := authRequest[domain.ReleasePipeline](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines", map[string]any{
					"name": "Other Pipeline",
					"type": "scheduled",
				}, workspace, http.StatusCreated)
				key := authRequest[releasePipelineAccessKey](t, f.admin, http.MethodPost, f.host.URL+"/api/release-pipelines/"+pipeline.ID+"/access-key", nil, workspace, http.StatusCreated)

				// CI key must not work on regular workspace endpoints or another pipeline's events endpoint.
				releaseCICall[map[string]any](t, f.host.Config.Handler, http.MethodGet, "/api/bootstrap", key.Secret, nil, http.StatusUnauthorized)
				releaseCICall[map[string]any](t, f.host.Config.Handler, http.MethodPost, "/api/release-pipelines/"+otherPipeline.ID+"/events", key.Secret, map[string]any{"version": "9.9.9"}, http.StatusUnauthorized)

				// Create in-scope and out-of-scope issues.
				openShipped := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Open shipped", "teamId": openTeam, "stateId": openBacklogState}, workspace, http.StatusCreated)
				secretBacklog := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Secret backlog", "teamId": closedTeam, "stateId": closedBacklogState}, workspace, http.StatusCreated)
				secretCompleted := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Secret completed", "teamId": closedTeam, "stateId": closedDoneState}, workspace, http.StatusCreated)

				// Sync release via CI, then admin links the private issues directly to the release.
				synced := releaseCICall[releaseCIResult](t, f.host.Config.Handler, http.MethodPost, "/api/release-ci/sync", key.Secret, map[string]any{
					"version":         "3.0.0",
					"issueReferences": []map[string]string{{"identifier": openShipped.Identifier}, {"identifier": secretBacklog.Identifier}, {"identifier": "NOPE-404"}},
				}, http.StatusCreated)
				if !slices.Equal(synced.UnknownIssueIdentifiers, []string{secretBacklog.Identifier, "NOPE-404"}) {
					t.Fatalf("sync unknown = %v, want private issue indistinguishable from missing", synced.UnknownIssueIdentifiers)
				}
				authRequest[domain.Release](t, f.admin, http.MethodPatch, f.host.URL+"/api/releases/"+synced.Release.ID, map[string]any{
					"issueIds": []string{openShipped.ID, secretBacklog.ID, secretCompleted.ID},
				}, workspace, http.StatusOK)

				// Event endpoint must not disclose out-of-scope private issue IDs in its response.
				eventRelease := releaseCICall[domain.Release](t, f.host.Config.Handler, http.MethodPost, "/api/release-pipelines/"+pipeline.ID+"/events", key.Secret, map[string]any{
					"version": "3.0.0",
					"stage":   "completed",
				}, http.StatusOK)
				if slices.Contains(eventRelease.IssueIDs, secretBacklog.ID) || slices.Contains(eventRelease.IssueIDs, secretCompleted.ID) {
					t.Fatalf("CI event response leaked out-of-scope private issue IDs: %v", eventRelease.IssueIDs)
				}
				if !slices.Contains(eventRelease.IssueIDs, openShipped.ID) {
					t.Fatalf("CI event response dropped in-scope issue: %v", eventRelease.IssueIDs)
				}

				// In-scope issue MUST be moved to Done by status automation; private issue MUST remain in backlog.
				gotOpen := authRequest[domain.Issue](t, f.admin, http.MethodGet, f.host.URL+"/api/issue-records/"+openShipped.ID, nil, workspace, http.StatusOK)
				if gotOpen.State.ID != openDoneState {
					t.Fatalf("in-scope issue state = %q, want %q", gotOpen.State.ID, openDoneState)
				}
				gotSecret := authRequest[domain.Issue](t, f.admin, http.MethodGet, f.host.URL+"/api/issue-records/"+secretBacklog.ID, nil, workspace, http.StatusOK)
				if gotSecret.State.ID != closedBacklogState {
					t.Fatalf("out-of-scope private issue was mutated by release automation: state=%q, want %q", gotSecret.State.ID, closedBacklogState)
				}

				// Auto-generated release notes must include openShipped and MUST NOT include secretCompleted or secretBacklog.
				if !slices.Contains([]string{eventRelease.ReleaseNotes}, eventRelease.ReleaseNotes) || eventRelease.ReleaseNotes == "" {
					t.Fatalf("expected auto-generated release notes on completed release")
				}
				if contains := func(s, sub string) bool { return len(sub) > 0 && slices.ContainsFunc([]string{s}, func(v string) bool { return len(v) >= len(sub) && stringContains(v, sub) }) }; !contains(eventRelease.ReleaseNotes, openShipped.Identifier) || contains(eventRelease.ReleaseNotes, secretCompleted.Identifier) || contains(eventRelease.ReleaseNotes, secretCompleted.Title) || contains(eventRelease.ReleaseNotes, secretBacklog.Identifier) {
					t.Fatalf("release notes leaked private issue or missed open issue: %q", eventRelease.ReleaseNotes)
				}

				// Rollover must NOT have moved the out-of-scope open private issue to a follow-up release or recorded it in history.
				allReleases := authRequest[[]domain.Release](t, f.admin, http.MethodGet, f.host.URL+"/api/releases?pipelineId="+pipeline.ID, nil, workspace, http.StatusOK)
				if len(allReleases) != 1 {
					t.Fatalf("out-of-scope open private issue triggered a rollover release: %#v", allReleases)
				}
				history := authRequest[struct {
					Items []domain.ReleaseHistory `json:"items"`
				}](t, f.admin, http.MethodGet, f.host.URL+"/api/releases/"+synced.Release.ID+"/history", nil, workspace, http.StatusOK)
				for _, entry := range history.Items {
					if entry.Action == "issues_rolled_over" {
						t.Fatalf("out-of-scope private issue produced rollover history: %#v", entry)
					}
				}
			}
		})
	}
}

func stringContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
