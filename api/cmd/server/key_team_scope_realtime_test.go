package main

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"

	"github.com/coder/websocket"
)

type bearerTransport struct {
	secret string
	next   http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.secret)
	return b.next.RoundTrip(r)
}

func TestAPIKeyTeamListPatch(t *testing.T) {
	testPrivateTeamReference(t, func(t *testing.T, f scalePlatformFixture) {
		workspace, base := f.data.Workspace.URLKey, f.host.URL
		inside := f.data.Teams[0].ID
		outside := createReferenceTeam(t, f, "OTHER", false)
		private := createReferenceTeam(t, f, "PRIVATE", true)
		member, owner := resourceAccessScaleJoin(t, f, "Key owner", "key-owner-"+workspace+"@example.test", "member", inside)
		created := authRequest[struct {
			Key    domain.APIKey
			Secret string
		}](t, member, http.MethodPost, base+"/api/api-keys", map[string]any{"name": "Reader", "scopes": []string{"read"}}, workspace, http.StatusCreated)
		if created.Key.TeamRestriction != "all" {
			t.Fatal("expected an unrestricted key")
		}
		scaleWarmCredential(t, f.repository, workspace, created.Secret)
		patch := func(t *testing.T, body map[string]any, status int) domain.APIKey {
			t.Helper()
			return authRequest[domain.APIKey](t, member, http.MethodPatch, base+"/api/api-keys/"+created.Key.ID, body, workspace, status)
		}
		client := &http.Client{Transport: bearerTransport{created.Secret, http.DefaultTransport}, Timeout: 5 * time.Second}
		epoch := func() string {
			return authRequest[syncManifestResponse](t, client, http.MethodGet, base+"/api/sync/manifest", nil, workspace, http.StatusOK).AuthzEpoch
		}
		bearer(t, http.MethodGet, base+"/api/teams/"+outside.ID, created.Secret, nil, http.StatusOK)
		before := epoch()
		socketURL := "ws" + strings.TrimPrefix(base, "http") + "/api/realtime/socket?workspace=" + workspace + "&clientId=key-reader"
		socket, _, err := websocket.Dial(t.Context(), socketURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + created.Secret}}})
		if err != nil {
			t.Fatal(err)
		}
		defer socket.CloseNow()
		waitForEvents(t, func() bool {
			return len(f.service.realtime.socketAccessWork(workspace, socketAccessScope{all: true})) > 0
		})
		stream, err := client.Get(base + "/api/realtime/events?workspace=" + workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Body.Close()
		if stream.StatusCode != http.StatusOK {
			t.Fatalf("opening event stream returned %d", stream.StatusCode)
		}
		teams := []string{inside}
		updated := patch(t, map[string]any{"teamIds": teams}, http.StatusOK)
		t.Run("team reads", func(t *testing.T) {
			bearer(t, http.MethodGet, base+"/api/teams/"+outside.ID, created.Secret, nil, http.StatusForbidden)
			bearer(t, http.MethodGet, base+"/api/teams/"+inside, created.Secret, nil, http.StatusOK)
		})
		if updated.TeamRestriction != "selected" || !slices.Equal(updated.TeamIDs, teams) {
			t.Errorf("updated team access = %q %v", updated.TeamRestriction, updated.TeamIDs)
		}
		if after := epoch(); before == "" || after == "" || before == after {
			t.Error("team selection did not change the key's access epoch")
		}
		if _, err := io.Copy(io.Discard, stream.Body); err != nil {
			t.Errorf("expected the server to close the previous event stream: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, _, err := socket.Read(ctx); err == nil || ctx.Err() != nil {
			t.Errorf("expected the server to close the previous collaboration socket: %v", err)
		}
		t.Run("private team", func(t *testing.T) {
			patch(t, map[string]any{"teamIds": []string{inside, private.ID}}, http.StatusBadRequest)
		})
		for _, clear := range []map[string]any{
			{"teamIds": []string{}},
			{"teamIds": teams, "teamRestriction": "all"},
		} {
			patch(t, map[string]any{"teamIds": teams, "teamRestriction": "selected"}, http.StatusOK)
			all := patch(t, clear, http.StatusOK)
			if all.TeamRestriction != "all" || len(all.TeamIDs) != 0 {
				t.Errorf("expected all teams after %v", clear)
			}
			bearer(t, http.MethodGet, base+"/api/teams/"+outside.ID, created.Secret, nil, http.StatusOK)
		}
		t.Run("keep a team after leaving", func(t *testing.T) {
			admin, _ := resourceAccessScaleJoin(t, f, "Other admin", "key-admin-"+workspace+"@example.test", "admin", inside)
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, base+"/api/issues",
				map[string]any{"title": "Private issue", "teamId": private.ID}, workspace, http.StatusCreated)
			save := func(t *testing.T, editor *http.Client, name string, ids []string, status int) {
				t.Helper()
				key := authRequest[domain.APIKey](t, editor, http.MethodPatch, base+"/api/api-keys/"+created.Key.ID, map[string]any{
					"name": name, "scopes": []string{"read"}, "teamIds": ids, "teamRestriction": "selected",
				}, workspace, status)
				if status == http.StatusOK && (key.Name != name || key.TeamRestriction != "selected" || !slices.Equal(key.TeamIDs, ids)) {
					t.Errorf("saved name %q, team access %q %v", key.Name, key.TeamRestriction, key.TeamIDs)
				}
			}
			both := []string{inside, private.ID}
			save(t, member, "Reader", both, http.StatusBadRequest)
			if err := f.repository.SetTeamMembership(t.Context(), f.data.Workspace.ID, private.ID, owner.ID, "member", true); err != nil {
				t.Fatal(err)
			}
			save(t, member, "Reader", both, http.StatusOK)
			if err := f.repository.SetTeamMembership(t.Context(), f.data.Workspace.ID, private.ID, owner.ID, "member", false); err != nil {
				t.Fatal(err)
			}
			t.Run("owner rename", func(t *testing.T) {
				save(t, member, "Renamed by owner", both, http.StatusOK)
			})
			t.Run("admin rename", func(t *testing.T) {
				save(t, admin, "Renamed by admin", both, http.StatusOK)
			})
			bearer(t, http.MethodGet, base+"/api/issue-records/"+issue.ID, created.Secret, nil, http.StatusNotFound)
			save(t, member, "Public only", teams, http.StatusOK)
			save(t, member, "Reader", both, http.StatusBadRequest)
		})
	})
}

// TestKeyTeamScopeRealtimeDocuments: a key restricted to the public team,
// owned by the admin who created a document in a private team, receives no
// event of that document over the realtime stream (created, edited,
// commented), while the admin's session and an unrestricted key of the same
// owner receive them all. The public team's document reaches all three.
func TestKeyTeamScopeRealtimeDocuments(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	// The bounded-store frames (the shared event source) are covered through
	// the sync change pages of TestSyncChangesPulsePagesDifferential, whose
	// store pair this HTTP fixture cannot build.
	fixture := newEntityPayloadFixture(t, nil)
	workspace, base := "test-workspace", fixture.host.URL
	type created struct {
		Secret string `json:"secret"`
	}
	restrictedKey := authRequest[created](t, fixture.admin, http.MethodPost, base+"/api/api-keys", map[string]any{"name": "Restricted", "scopes": []string{"read"}, "teamIds": []string{"team_test"}}, workspace, http.StatusCreated)
	openKey := authRequest[created](t, fixture.admin, http.MethodPost, base+"/api/api-keys", map[string]any{"name": "Unrestricted", "scopes": []string{"read"}}, workspace, http.StatusCreated)
	restricted := collectSSE(t, &http.Client{Transport: bearerTransport{restrictedKey.Secret, http.DefaultTransport}}, base+"/api/realtime/events")
	unrestricted := collectSSE(t, &http.Client{Transport: bearerTransport{openKey.Secret, http.DefaultTransport}}, base+"/api/realtime/events")
	public := authRequest[domain.Document](t, fixture.admin, http.MethodPost, base+"/api/documents", map[string]any{"title": "Public", "content": "start", "teamIds": []string{"team_test"}}, workspace, http.StatusCreated)
	hidden := authRequest[domain.Document](t, fixture.admin, http.MethodPost, base+"/api/documents", map[string]any{"title": "Hidden", "content": "secret", "teamIds": []string{fixture.private.ID}}, workspace, http.StatusCreated)
	authRequest[domain.Document](t, fixture.admin, http.MethodPatch, base+"/api/documents/"+public.ID, map[string]any{"content": "edited"}, workspace, http.StatusOK)
	authRequest[domain.Document](t, fixture.admin, http.MethodPatch, base+"/api/documents/"+hidden.ID, map[string]any{"content": "secret edit"}, workspace, http.StatusOK)
	authRequest[domain.Comment](t, fixture.admin, http.MethodPost, base+"/api/documents/"+hidden.ID+"/comments", map[string]any{"body": "secret comment"}, workspace, http.StatusCreated)
	waitForEvents(t, func() bool {
		return restricted.has("document.updated", public.ID) && unrestricted.has("document.comment_created", hidden.ID) && fixture.adminSSE.has("document.comment_created", hidden.ID)
	})
	for _, eventType := range []string{"document.created", "document.updated", "document.comment_created"} {
		if len(restricted.findFor(eventType, hidden.ID)) != 0 {
			t.Fatalf("restricted key received %s of a document outside its teams", eventType)
		}
	}
	for _, name := range []struct {
		who    string
		stream *sseCollector
	}{{"session", fixture.adminSSE}, {"unrestricted key", unrestricted}} {
		for _, eventType := range []string{"document.created", "document.updated", "document.comment_created"} {
			if len(name.stream.findFor(eventType, hidden.ID)) == 0 {
				t.Fatalf("%s lost %s of the owner's private document", name.who, eventType)
			}
		}
	}
}

func (c *sseCollector) findFor(eventType, aggregate string) []domain.RealtimeEvent {
	out := []domain.RealtimeEvent{}
	for _, event := range c.find(eventType) {
		if event.AggregateID == aggregate {
			out = append(out, event)
		}
	}
	return out
}
