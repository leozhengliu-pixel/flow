package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A state of a team the person cannot see answers like a state that does not
// exist, in the order the issue writer checks its input: an empty title is
// reported first, an unknown state only for an otherwise valid issue.
func TestIssueCreateHiddenTeamStateAnswersLikeUnknown(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			ws := f.data.Workspace.URLKey
			team := ""
			for _, candidate := range f.data.Teams {
				if !candidate.Private && candidate.ArchivedAt == nil && candidate.RetiredAt == nil {
					team = candidate.ID
					break
				}
			}
			if team == "" {
				t.Fatal("missing public team")
			}
			member, _ := resourceAccessScaleJoin(t, f, "State prober", idgen.New("state-prober-")+"@example.test", "member", team)
			private := authRequest[domain.Team](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+ws+"/teams",
				map[string]any{"name": "Hidden workflow", "key": "HIDW", "private": true}, ws, http.StatusCreated)
			if !private.Private || private.ID == "" {
				t.Fatal("missing private team")
			}
			hidden := idgen.New("hidden-state-")
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.hidden_state", "", nil, func(data *domain.Bootstrap) error {
				data.States = append(data.States, domain.WorkflowState{ID: hidden, TeamID: private.ID, Name: "Hidden", Type: "unstarted", Position: 99})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			origin, err := url.Parse(f.host.URL)
			if err != nil {
				t.Fatal(err)
			}
			create := func(title, state string) (int, string) {
				t.Helper()
				raw, err := json.Marshal(map[string]string{"title": title, "teamId": team, "stateId": state})
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, "/api/issue-records", bytes.NewReader(raw))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Workspace-Key", ws)
				for _, cookie := range member.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				return w.Code, w.Body.String()
			}
			for _, tc := range []struct{ title, want string }{{"", "title is required"}, {"Probe", "unknown state"}} {
				hiddenStatus, hiddenBody := create(tc.title, hidden)
				missingStatus, missingBody := create(tc.title, idgen.New("missing-state-"))
				if hiddenStatus != http.StatusBadRequest || missingStatus != http.StatusBadRequest || hiddenBody != missingBody || !strings.Contains(hiddenBody, tc.want) {
					t.Errorf("title %q: hidden team state %d %s, missing state %d %s; want both 400 %q",
						tc.title, hiddenStatus, hiddenBody, missingStatus, missingBody, tc.want)
				}
			}
		})
	}
}
