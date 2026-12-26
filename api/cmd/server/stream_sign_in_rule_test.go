package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A stream ends when its session no longer satisfies the workspace's sign-in
// rules, as the same session's requests are refused from then on.
func TestStreamFollowsSignInRules(t *testing.T) {
	const age = 10 * 24 * time.Hour
	for _, rule := range []struct {
		name  string
		apply func(*domain.Bootstrap)
	}{
		{"single sign-on", func(data *domain.Bootstrap) {
			data.IdentityProviders = []domain.IdentityProvider{{ID: "idp", Issuer: "https://sso.example.test", Enabled: true, Enforced: true}}
		}},
		{"sign-in method withdrawn", func(data *domain.Bootstrap) { data.WorkspaceSettings.EmailAuthEnabled = false }},
		{"second factor", func(data *domain.Bootstrap) { data.WorkspaceSettings.RequireTwoFactor = true }},
		{"shorter duration", func(data *domain.Bootstrap) { data.WorkspaceSettings.SessionDurationDays = 7 }},
	} {
		t.Run(rule.name, func(t *testing.T) {
			f := newStreamCredentialFixture(t)
			repo := f.peers.stores[0]
			token := func(client *http.Client) string {
				origin, _ := url.Parse(f.peers.first.URL)
				for _, cookie := range client.Jar.Cookies(origin) {
					if cookie.Name == sessionCookieName {
						return cookie.Value
					}
				}
				t.Fatal("missing session")
				return ""
			}
			// The administrator keeps satisfying every rule.
			if err := repo.SetSessionAuthentication(t.Context(), token(f.admin), "password", "", true); err != nil {
				t.Fatal(err)
			}
			client := f.signIn(t, f.member(t))
			if err := repo.SetSessionAuthentication(t.Context(), token(client), "password", "", false); err != nil {
				t.Fatal(err)
			}
			if err := repo.BackdateSessionForTesting(t.Context(), token(client), age); err != nil {
				t.Fatal(err)
			}
			modes := []string{"", "?sync=2"}
			streams, watches, before := []*credentialStream{}, []*credentialStream{}, []int{}
			for _, mode := range modes {
				streams = append(streams, f.open(t, client, f.peers.first.URL, mode, ""))
				watches = append(watches, f.open(t, f.admin, f.peers.first.URL, mode, ""))
			}
			frames := func(stream *credentialStream) int { _, n, _ := stream.state(); return n }
			opened, since := frames(streams[0]), f.cursor(t, modes[0])
			f.edit(t)
			streams[0] = f.receives(t, "a change under the old rules", client, streams[0], modes[0], since, opened)
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
				rule.apply(data)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(streamCredentialAge + 100*time.Millisecond)
			cursors := []string{}
			for i, stream := range streams {
				before = append(before, frames(stream), frames(watches[i]))
				cursors = append(cursors, f.cursor(t, modes[i]))
			}
			title := f.edit(t)
			for i, watch := range watches {
				f.receives(t, "the change on the administrator's stream", f.admin, watch, modes[i], cursors[i], before[2*i+1])
			}
			for i, stream := range streams {
				for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
					if _, _, closed := stream.state(); closed {
						break
					}
				}
				text, after, closed := stream.state()
				if after != before[2*i] {
					t.Errorf("stream %q: %d frames after the rule changed; new title sent: %v", modes[i], after-before[2*i], strings.Contains(text, title))
				}
				if !closed {
					t.Errorf("stream %q is still open", modes[i])
				}
			}
			// Last, because a request deletes a session that is too old.
			if status := authRequestStatus(t, client, http.MethodGet, f.peers.first.URL+"/api/issue-records", nil, f.workspace); status != http.StatusForbidden && status != http.StatusUnauthorized {
				t.Errorf("the session's own request: %d", status)
			}
		})
	}
}

// A stream that opens without a cursor is admitted from the session's own
// snapshot. The check that follows must read the rules of its workspace.
func TestStreamStaysOpenUnderItsSignInRules(t *testing.T) {
	f := newStreamCredentialFixture(t)
	client := f.signIn(t, f.member(t))
	stream := f.open(t, client, f.peers.first.URL, "", "")
	_, opened, _ := stream.state()
	f.peers.servers[0].recheckStreamCredentials(func(*streamCredential) bool { return true })
	f.edit(t)
	streamWait(t, "the change or the end of the stream", func() bool {
		_, frames, closed := stream.state()
		return closed || frames > opened
	})
	if _, frames, closed := stream.state(); closed || frames <= opened {
		t.Fatalf("a member's stream ended although the rules still allow it: %d new frames", frames-opened)
	}
}
