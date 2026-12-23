package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

type applicationTokenFixture struct {
	*streamCredentialFixture
	installation domain.ApplicationInstallation
	secret       string
	client       *http.Client
}

// newApplicationTokenFixture installs an application with a token that acts as
// the application itself.
func newApplicationTokenFixture(t *testing.T) *applicationTokenFixture {
	t.Helper()
	f := &applicationTokenFixture{streamCredentialFixture: newStreamCredentialFixture(t)}
	host := f.peers.first.URL
	app := authRequest[domain.OAuthApplication](t, f.admin, http.MethodPost, host+"/api/oauth-applications", map[string]any{"name": "Reader", "scopes": domain.ApplicationScopes()}, f.workspace, http.StatusCreated)
	f.secret = authRequest[struct {
		Token string `json:"access_token"`
	}](t, f.admin, http.MethodPost, host+"/api/oauth-applications/"+app.ID+"/developer-token", map[string]any{"actor": "app", "scopes": []string{"read"}}, f.workspace, http.StatusOK).Token
	f.client = &http.Client{Transport: bearerTransport{f.secret, http.DefaultTransport}}
	installed := authRequest[[]domain.ApplicationInstallation](t, f.admin, http.MethodGet, host+"/api/application-installations", nil, f.workspace, http.StatusOK)
	index := slices.IndexFunc(installed, func(a domain.ApplicationInstallation) bool { return a.ClientID == app.ClientID })
	if index < 0 {
		t.Fatalf("the application is not installed: %+v", installed)
	}
	f.installation = installed[index]
	return f
}

// giveTeams changes the teams the application can access.
func (f *applicationTokenFixture) giveTeams(t *testing.T, teams ...string) {
	t.Helper()
	authRequest[map[string]any](t, f.admin, http.MethodPatch, f.peers.first.URL+"/api/application-installations/"+f.installation.ID, map[string]any{"scopes": f.installation.Scopes, "teamIds": teams, "active": true}, f.workspace, http.StatusOK)
}

// request is an open stream's request of the application, signed in now.
func (f *applicationTokenFixture) request(t *testing.T) *http.Request {
	t.Helper()
	ctx := store.WithMetadataOutputOwner(t.Context(), func(release func()) bool { t.Cleanup(release); return true })
	signedIn, err := f.peers.stores[0].AuthenticateAPIKeyRecord(ctx, f.workspace, fmt.Sprintf("%x", sha256.Sum256([]byte(f.secret))), applicationApproved)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/realtime/events", nil)
	r.Header.Set("X-Workspace-Key", f.workspace)
	ctx = context.WithValue(ctx, authUserContextKey{}, signedIn.User)
	return r.WithContext(context.WithValue(ctx, apiKeyContextKey{}, signedIn.Key))
}

func (f *applicationTokenFixture) issueEvent() domain.RealtimeEvent {
	return domain.RealtimeEvent{ID: idgen.New("event-"), Type: "issue.updated", AggregateID: f.issue.ID, Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
}

// An application that acts as itself gets changes on its stream beside the
// streams of people, and finds the missed ones when it returns.
func TestApplicationStreamGetsChanges(t *testing.T) {
	f := newApplicationTokenFixture(t)
	f.giveTeams(t, f.issue.Team.ID)
	host := f.peers.first.URL
	since := f.cursor(t, "")
	f.open(t, f.admin, host, "", "")
	f.open(t, &http.Client{Transport: bearerTransport{scaleKey(t, f.scalePlatformFixture, []string{"read"}, nil), http.DefaultTransport}}, host, "", "")
	stream := f.open(t, f.client, host, "", "")
	title := f.edit(t)
	resourceAccessScaleJoin(t, f.scalePlatformFixture, "Newcomer", idgen.New("newcomer-")+"@example.test", "member")
	missing := func(stream *credentialStream) []string {
		text, _, _ := stream.state()
		return slices.DeleteFunc([]string{title, "workspace_member.joined"}, func(change string) bool { return strings.Contains(text, change) })
	}
	for name, stream := range map[string]*credentialStream{"open": stream, "returning": f.open(t, f.client, host, "", since)} {
		for deadline := time.Now().Add(5 * time.Second); len(missing(stream)) > 0 && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
		if left := missing(stream); len(left) > 0 {
			text, _, closed := stream.state()
			t.Errorf("the %s stream misses %q: closed=%v, %.600s", name, left, closed, text)
		}
	}
}

// A stream whose application has other teams than when it opened gets nothing
// more; its client is asked to connect again. So is one whose change found no
// room for its metadata.
func TestApplicationStreamReturnsWhenRefused(t *testing.T) {
	f := newApplicationTokenFixture(t)
	other := authRequest[domain.Team](t, f.admin, http.MethodPost, f.peers.first.URL+"/api/workspaces/"+f.workspace+"/teams", map[string]any{"name": "Other", "key": "OTH"}, "", http.StatusCreated)
	f.giveTeams(t, f.issue.Team.ID)
	service := f.peers.servers[0]
	send := func(r *http.Request) string {
		t.Helper()
		w := httptest.NewRecorder()
		handled, more := service.writeSharedEventFrame(w, r, f.issueEvent())
		if !handled || more != strings.Contains(w.Body.String(), f.issue.ID) {
			t.Fatalf("handled=%v, more=%v: %.400s", handled, more, w.Body.String())
		}
		return w.Body.String()
	}
	open := f.request(t)
	if text := send(open); !strings.Contains(text, f.issue.ID) {
		t.Fatalf("with the teams it opened with: %.400s", text)
	}
	f.giveTeams(t, other.ID)
	if text := send(open); strings.Contains(text, f.issue.ID) || !strings.HasPrefix(text, "retry: ") {
		t.Errorf("after its teams changed: %.400s", text)
	}
	f.giveTeams(t, f.issue.Team.ID, other.ID)
	fresh := f.request(t)
	if !f.peers.stores[0].BoundedMetadataEnabled() {
		t.Fatal("the fixture has no metadata budget")
	}
	restore := f.peers.stores[0].SetMetadataWorkLimitForTesting(1)
	text := send(fresh)
	restore()
	if !strings.HasPrefix(text, "retry: ") {
		t.Errorf("without room for metadata: %.400s", text)
	}
	if text := send(fresh); !strings.Contains(text, f.issue.ID) {
		t.Errorf("with room again: %.400s", text)
	}
}

// The first change under an access reads the installation twice, for the teams
// of the token and for the application as a user. Further changes read nothing.
func TestApplicationStreamReadsItsInstallationOnce(t *testing.T) {
	f := newApplicationTokenFixture(t)
	f.giveTeams(t, f.issue.Team.ID)
	r := f.request(t)
	reads := 0
	r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(statement string) {
		if strings.Contains(statement, "FROM application_installations") {
			reads++
		}
	}))
	for change, want := range []int{2, 0, 0, 0} {
		reads = 0
		if handled, more := f.peers.servers[0].writeSharedEventFrame(httptest.NewRecorder(), r, f.issueEvent()); !handled || !more {
			t.Fatalf("change %d: handled=%v, more=%v", change, handled, more)
		}
		if reads != want {
			t.Errorf("change %d: %d reads of the installation, want %d", change, reads, want)
		}
	}
}
