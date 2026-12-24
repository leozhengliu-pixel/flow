package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func scalePresenceRequest(t *testing.T, client *http.Client, base, workspace string, input map[string]any, minimal bool, secret string) (int, []byte) {
	t.Helper()
	raw, _ := json.Marshal(input)
	r, err := http.NewRequest(http.MethodPost, base+"/api/realtime/presence", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", workspace)
	if minimal {
		r.Header.Set("X-Flow-Presence", "minimal")
	}
	if secret != "" {
		r.Header.Set("Authorization", "Bearer "+secret)
	}
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, body
}

func equalSingleRealtimeFrame(left, right string) bool {
	if left == right {
		return true
	}
	// The shared encoder and the legacy writer order JSON keys differently.
	// Compare the entire payload and keep the event ID and SSE framing exact.
	leftHeader, leftData, leftOK := strings.Cut(left, "\ndata: ")
	rightHeader, rightData, rightOK := strings.Cut(right, "\ndata: ")
	if !leftOK || !rightOK || leftHeader != rightHeader {
		return false
	}
	leftData, leftOK = strings.CutSuffix(leftData, "\n\n")
	rightData, rightOK = strings.CutSuffix(rightData, "\n\n")
	return leftOK && rightOK && json.Valid([]byte(leftData)) && json.Valid([]byte(rightData)) &&
		canonicalJSON([]byte(leftData)) == canonicalJSON([]byte(rightData))
}

func TestScaleQueuedAndReplayPermissionDifferential(t *testing.T) {
	f := newRealtimePolicyFixture(t)
	project := authRequest[domain.Project](t, f.admin, "POST", f.host.URL+"/api/projects", map[string]any{"name": "Queued private project", "teamIds": []string{f.private.ID}}, "test-workspace", 201)
	viewer := authRequest[domain.Bootstrap](t, f.insider, "GET", f.host.URL+"/api/bootstrap", nil, "test-workspace", 200).Viewer
	request := httptest.NewRequest("GET", "/api/realtime/events?workspace=test-workspace", nil)
	request = request.WithContext(context.WithValue(request.Context(), authUserContextKey{}, viewer))
	event := domain.RealtimeEvent{ID: "p06_queued", Type: "project.updated", AggregateID: project.ID, Payload: json.RawMessage(`{"hiddenReference":"hidden-input-secret","actor":"hidden-actor-secret","count":999}`)}
	for _, revoke := range []bool{false, true} {
		subscriber, stop := f.srv.realtime.subscribeTransport("test-workspace", "", "", false, f.srv.realtime.budget.acquire)
		f.srv.realtime.publish("test-workspace", event)
		queued := <-subscriber.channel
		if revoke {
			authRequest[any](t, f.admin, "PUT", f.host.URL+"/api/workspaces/test-workspace/teams/"+f.private.ID+"/members/"+viewer.ID, map[string]any{"member": false}, "", http.StatusNoContent)
		}
		want := httptest.NewRecorder()
		projected, visible, err := f.srv.pagedRealtimeEvent(request, queued)
		if err != nil {
			t.Fatal(err)
		}
		if visible {
			writeSSE(want, projected, f.srv.realtime.node)
		}
		got := httptest.NewRecorder()
		if !f.srv.writeRealtimeBatch(got, request, subscriber, []domain.RealtimeEvent{queued}, false, 0) {
			t.Fatal("budgeted batch failed")
		}
		if !equalSingleRealtimeFrame(got.Body.String(), want.Body.String()) || strings.Contains(got.Body.String(), "hidden-input-secret") || strings.Contains(got.Body.String(), "hidden-actor-secret") {
			t.Fatal("queue changed permission projection or exposed hidden fields")
		}
		stop()
		f.srv.realtime.publish("test-workspace", domain.RealtimeEvent{ID: "p06_replay_cursor"})
		f.srv.realtime.publish("test-workspace", event)
		replay, stopReplay := f.srv.realtime.subscribeTransport("test-workspace", "", "p06_replay_cursor", false, f.srv.realtime.budget.acquire)
		replayed := <-replay.channel
		got = httptest.NewRecorder()
		if !f.srv.writeRealtimeBatch(got, request, replay, []domain.RealtimeEvent{replayed}, false, 0) || !equalSingleRealtimeFrame(got.Body.String(), want.Body.String()) {
			t.Fatal("replay reused pre-revocation permissions")
		}
		stopReplay()
	}
}

func TestScaleMinimalPresenceCompatibilityAndNoRosterScan(t *testing.T) {
	s := &server{store: pulseTestRepo(t), uploadPath: t.TempDir(), authDisabled: true}
	host := httptest.NewServer(newHandler(s))
	defer host.Close()
	input := map[string]any{"clientId": "minimal", "route": "/test-workspace/inbox"}
	if status, body := scalePresenceRequest(t, host.Client(), host.URL, "test-workspace", input, false, ""); status != 200 || len(body) == 0 {
		t.Fatal("headerless heartbeat lost its roster")
	}
	s.realtime.mu.Lock()
	s.realtime.presence["test-workspace"]["expired-sentinel"] = domain.Presence{ClientID: "expired-sentinel", LastSeenAt: time.Now().Add(-2 * presenceTTL)}
	s.realtime.mu.Unlock()
	for range 100 {
		if status, body := scalePresenceRequest(t, host.Client(), host.URL, "test-workspace", input, true, ""); status != 204 || len(body) != 0 {
			t.Fatalf("minimal response status=%d bytes=%d", status, len(body))
		}
	}
	s.realtime.mu.Lock()
	_, stillPresent := s.realtime.presence["test-workspace"]["expired-sentinel"]
	s.realtime.mu.Unlock()
	if !stillPresent {
		t.Fatal("stable minimal heartbeats scanned/cleaned the full roster")
	}
	input["active"] = false
	if status, _ := scalePresenceRequest(t, host.Client(), host.URL, "test-workspace", input, true, ""); status != 204 {
		t.Fatal("minimal leave failed")
	}
}

func TestScaleMinimalPresenceNegotiation(t *testing.T) {
	r := httptest.NewRequest("POST", "/api/realtime/presence", nil)
	for header, want := range map[string]bool{"": false, "roster": false, "minimal": true, " Minimal ": true} {
		r.Header.Set("X-Flow-Presence", header)
		if got := minimalPresenceRequest(r); got != want {
			t.Errorf("X-Flow-Presence %q: minimal=%t, want %t", header, got, want)
		}
	}
}

func TestScalePresencePermissionGolden(t *testing.T) {
	f := newRealtimePolicyFixture(t)
	base, workspace := f.host.URL, "test-workspace"
	issue := authRequest[domain.Issue](t, f.admin, "POST", base+"/api/issues", map[string]any{"title": "Private presence", "teamId": f.private.ID}, workspace, 201)
	guest := authRequest[domain.Bootstrap](t, f.guest, "GET", base+"/api/bootstrap", nil, workspace, 200).Viewer
	authRequest[[]domain.IssuePermission](t, f.admin, "PUT", base+"/api/issues/"+issue.ID+"/permissions", map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": guest.ID, "role": "viewer"}}}, workspace, 200)
	adminOutside, adminUser := verifiedAuthClient(t, base, "Outside admin", "p06-admin@example.test")
	if err := f.repo.EnsureWorkspaceMembership(t.Context(), "workspace_test", adminUser.ID); err != nil {
		t.Fatal(err)
	}
	authRequest[domain.WorkspaceMember](t, f.admin, "PATCH", base+"/api/workspaces/"+workspace+"/members/"+adminUser.ID, map[string]string{"role": "admin"}, "", 200)
	child := authRequest[domain.Team](t, f.admin, "POST", base+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "Presence child", "key": "PCH", "parentTeamId": f.private.ID}, "", 201)
	childIssue := authRequest[domain.Issue](t, f.admin, "POST", base+"/api/issues", map[string]any{"title": "Inherited presence", "teamId": child.ID}, workspace, 201)
	document := authRequest[domain.Document](t, f.admin, "POST", base+"/api/documents", map[string]any{"title": "Original presence title", "content": "body"}, workspace, 201)
	authRequest[domain.Document](t, f.admin, "PATCH", base+"/api/documents/"+document.ID, map[string]string{"title": "Renamed presence title"}, workspace, 200)
	authRequest[domain.Bootstrap](t, f.admin, "POST", base+"/api/workspaces", map[string]string{"name": "Other presence workspace", "urlKey": "p06-other"}, "", 201)

	type scenario struct {
		name       string
		client     *http.Client
		workspace  string
		issueID    string
		documentID string
		secret     string
		status     int
	}
	cases := []scenario{
		{name: "admin", client: f.admin, issueID: issue.ID, status: 200},
		{name: "admin outside private team", client: adminOutside, issueID: issue.ID, status: 403},
		{name: "member", client: f.insider, issueID: issue.ID, status: 200},
		{name: "guest explicit grant", client: f.guest, issueID: issue.ID, status: 200},
		{name: "private outsider", client: f.outsider, issueID: issue.ID, status: 403},
		{name: "sub-team inheritance", client: f.insider, issueID: childIssue.ID, status: 200},
		{name: "cross workspace", client: f.outsider, workspace: "p06-other", issueID: issue.ID, status: 403},
		{name: "old document slug", client: f.admin, documentID: document.SlugID, status: 403},
		{name: "canonical document ID", client: f.admin, documentID: document.ID, status: 200},
	}
	var unrestrictedKeyID, unrestrictedSecret string
	for _, policy := range []struct {
		name, restriction string
		teams             []string
	}{
		{"unrestricted", "all", []string{}},
		{"selected empty", "selected", []string{}},
		{"selected set", "selected", []string{f.private.ID}},
	} {
		teams := policy.teams
		if policy.restriction == "selected" && len(teams) == 0 {
			teams = []string{f.private.ID}
		}
		key := authRequest[struct {
			Key    domain.APIKey `json:"key"`
			Secret string        `json:"secret"`
		}](t, f.admin, "POST", base+"/api/api-keys", map[string]any{"name": "Presence " + policy.name, "scopes": []string{"read", "write"}, "teamRestriction": policy.restriction, "teamIds": teams}, workspace, 201)
		if policy.restriction == "selected" && len(policy.teams) == 0 {
			if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "api_key.updated", key.Key.ID, nil, func(data *domain.Bootstrap) error {
				for i := range data.APIKeys {
					if data.APIKeys[i].ID == key.Key.ID {
						data.APIKeys[i].TeamIDs = []string{}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		status := http.StatusOK
		if policy.restriction == "selected" && len(policy.teams) == 0 {
			status = http.StatusForbidden
		}
		if policy.restriction == "all" {
			unrestrictedKeyID, unrestrictedSecret = key.Key.ID, key.Secret
		}
		cases = append(cases, scenario{name: "key " + policy.name, client: f.host.Client(), secret: key.Secret, issueID: issue.ID, status: status})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.workspace
			if key == "" {
				key = workspace
			}
			clientID := "p06-" + strings.ReplaceAll(tc.name, " ", "-")
			input := map[string]any{"clientId": clientID, "issueId": tc.issueID, "documentId": tc.documentID, "route": "/presence"}
			// The first use of a bearer key records activity after the roster
			// response. Follow it immediately with a minimal heartbeat.
			rosterStatus, rosterBody := scalePresenceRequest(t, tc.client, base, key, input, false, tc.secret)
			if rosterStatus != tc.status {
				t.Fatalf("roster status=%d, want %d: %s", rosterStatus, tc.status, rosterBody)
			}
			input["route"] = "/presence/updated"
			minimal, body := scalePresenceRequest(t, tc.client, base, key, input, true, tc.secret)
			if tc.status != http.StatusOK {
				if minimal != tc.status {
					t.Fatalf("minimal status=%d, want %d: %s", minimal, tc.status, body)
				}
				for _, item := range f.srv.realtime.snapshotPresence(key) {
					if item.ClientID == clientID {
						t.Fatal("refused heartbeat published presence")
					}
				}
				return
			}
			if minimal != http.StatusNoContent || len(body) != 0 {
				t.Fatalf("minimal status=%d body=%s", minimal, body)
			}
			assertEntry := func(roster []domain.Presence, route string) domain.Presence {
				t.Helper()
				for _, item := range roster {
					if item.ClientID == clientID && item.IssueID == tc.issueID && item.DocumentID == tc.documentID && item.Route == route && !item.LastSeenAt.IsZero() && item.User.ID != "" {
						return item
					}
				}
				t.Fatalf("roster missing %s at %s", clientID, route)
				return domain.Presence{}
			}
			prior := assertEntry(decodeInto[[]domain.Presence](t, rosterBody), "/presence")
			current := assertEntry(f.srv.realtime.snapshotPresence(key), "/presence/updated")
			if prior.User.ID != current.User.ID || current.LastSeenAt.Before(prior.LastSeenAt) {
				t.Fatal("minimal heartbeat changed the actor or moved the clock backwards")
			}
		})
	}
	waitForEvents(t, func() bool {
		for _, event := range f.insiderSSE.find("presence.updated") {
			if bytes.Contains(event.Payload, []byte(`"clientId":"p06-member"`)) && bytes.Contains(event.Payload, []byte(`/presence/updated`)) {
				return true
			}
		}
		return false
	})
	for _, event := range f.outsiderSSE.find("presence.updated") {
		if bytes.Contains(event.Payload, []byte(issue.ID)) {
			t.Fatal("presence delivery exposed the private issue")
		}
	}
	authRequest[any](t, f.admin, http.MethodDelete, base+"/api/api-keys/"+unrestrictedKeyID, nil, workspace, http.StatusNoContent)
	if status, _ := scalePresenceRequest(t, f.host.Client(), base, workspace, map[string]any{"clientId": "revoked", "issueId": issue.ID}, true, unrestrictedSecret); status != http.StatusUnauthorized {
		t.Fatalf("revoked key heartbeat status=%d", status)
	}
}
