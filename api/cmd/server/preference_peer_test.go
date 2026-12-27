package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestExplicitAccountSettingsDuringPeerLag(t *testing.T) {
	checkPeerPreferences(t, "/api/account/settings")
}

func TestWorkspacePreferencesDuringPeerLag(t *testing.T) {
	checkPeerPreferences(t, "/api/workspace/preferences")
}

func checkPeerPreferences(t *testing.T, path string) {
	t.Helper()
	p := newBrowserPeer(t)
	key, team := p.data.Workspace.URLKey, p.data.Teams[0].ID
	join := func(name, role string) (*http.Client, domain.User) {
		return resourceAccessScaleJoin(t, p.scalePlatformFixture, name, idgen.New("reader-")+"@example.test", role, team)
	}
	role := "member"
	if path == "/api/workspace/preferences" {
		role = "admin"
	}
	reader, user := join("Reader", role)
	guest, guestUser := join("Guest", "guest")
	signingOut, _ := join("Leaving", role)
	clients := []*http.Client{p.admin, reader, guest}
	if role == "admin" {
		member, _ := join("Member", "member")
		clients = append(clients, member)
	}
	if err := p.peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	handle, want := p.peer.getUserSettings, `"interfaceTheme":"Dark"`
	if path == "/api/workspace/preferences" {
		handle, want = p.peer.getWorkspacePreferences, `"invitePermission":"members"`
		authRequest[domain.WorkspaceSettings](t, p.admin, "PATCH", p.host.URL+path, map[string]string{"invitePermission": "members"}, key, 200)
	} else {
		authRequest[domain.UserSettings](t, guest, "PATCH", p.host.URL+path, map[string]string{"interfaceTheme": "Light"}, key, 200)
		authRequest[domain.UserSettings](t, reader, "PATCH", p.host.URL+path, map[string]string{"interfaceTheme": "Dark"}, key, 200)
	}
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, reader, path, want)
	for _, client := range clients {
		base := browserPeerGET(t, p, p.host.Config.Handler, client, path)
		page := browserPeerGET(t, p, handler, client, path)
		status := http.StatusOK
		if role == "admin" && client != p.admin && client != reader {
			status = http.StatusForbidden
		}
		if base.Code != status || page.Code != base.Code || !bytes.Equal(page.Body.Bytes(), base.Body.Bytes()) {
			t.Fatalf("%s differs from installed response (%d, %d)", path, page.Code, base.Code)
		}
	}
	retryPreferenceRead(t, p, reader, path, handle, func() error {
		return p.repository.UpdateMemberRole(t.Context(), p.data.Workspace.ID, guestUser.ID, role)
	})
	checkPreferenceDenials(t, p, path, handle, guest, guestUser, signingOut)
	revokeBrowserPeerRead(t, p, reader, user, path, path, handle, want)
	if used := p.peer.store.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("settings retained %d work bytes", used)
	}
}

func TestPickerIdentitiesDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	key, team := p.data.Workspace.URLKey, p.data.Teams[0].ID
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "member", team)
	guest, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Guest", idgen.New("guest-")+"@example.test", "guest", team)
	private, privateUser := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Private", idgen.New("private-")+"@example.test", "member", p.private)
	former := authRequest[domain.Team](t, p.admin, "POST", p.host.URL+"/api/workspaces/"+key+"/teams", map[string]any{"name": "Former", "key": "FORM", "private": true}, "", 201)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.directory", "", nil, func(data *domain.Bootstrap) error {
		stamp := time.Now().UTC()
		for i := range data.Teams {
			if data.Teams[i].ID == former.ID {
				data.Teams[i].ArchivedAt = &stamp
				return nil
			}
		}
		t.Fatal("missing private team")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.repository.SeedAgentBudgetMembersForTesting(t, key, p.data.Workspace.ID, 51)
	handler := holdBrowserPeer(t, p)
	const route = "/api/resource-windows/members"
	const prefix = route + "?collection="
	const members = prefix + "members&limit=50"
	for _, collection := range []string{"users", "teamMembers", "invitations", "departedMembers"} {
		checkBrowserPeerPage(t, p, handler, p.admin, prefix+collection+"&limit=50", `"items":`)
	}
	first := decodeRecorder[store.RecordPage](t, checkBrowserPeerPage(t, p, handler, p.admin, members, `"hasMore":true`), 200)
	if len(first.Items) != 50 || first.Next == "" {
		t.Fatal("expected a full page and a continuation")
	}
	checkBrowserPeerPage(t, p, handler, p.admin, members+"&cursor="+first.Next, `"hasMore":false`)
	if w := browserPeerGET(t, p, handler, member, members+"&cursor="+first.Next); w.Code != http.StatusConflict || strings.Contains(w.Body.String(), "items") {
		t.Fatalf("cursor from another viewer: %d", w.Code)
	}
	for role, client := range map[string]*http.Client{"admin": p.admin, "public member": member, "private member": private, "guest": guest} {
		for _, collection := range []string{"users", "members", "teamMembers", "invitations", "departedMembers"} {
			path := prefix + collection + "&limit=50"
			for i := 0; ; i++ {
				if i > 2 {
					t.Fatal("unexpected continuation")
				}
				want := decodeRecorder[store.RecordPage](t, browserPeerGET(t, p, p.host.Config.Handler, client, path), 200)
				got := decodeRecorder[store.RecordPage](t, browserPeerGET(t, p, handler, client, path), 200)
				if client == guest && (collection == "members" || collection == "users") && (got.HasMore || got.Next != "" || len(got.Items) >= 50) {
					t.Fatal("guest page includes accounts outside the shared team")
				}
				if client == guest {
					for _, item := range got.Items {
						if bytes.Contains(item.Data, []byte(privateUser.Email)) || bytes.Contains(item.Data, []byte(privateUser.ID)) {
							t.Fatal("guest picker returned a private identity")
						}
					}
				}
				cursor := got.Next
				if (cursor != "") != got.HasMore || (want.Next != "") != want.HasMore {
					t.Fatal("cursor and visible rows disagree")
				}
				got.Next, want.Next = "", ""
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s: %s page %d differs from installed response", role, collection, i)
				}
				if collection == "teamMembers" && (client == member || client == guest) {
					for _, item := range got.Items {
						if strings.HasPrefix(item.Key.ID, p.private+":") || strings.HasPrefix(item.Key.ID, former.ID+":") {
							t.Fatal("unexpected team membership")
						}
					}
				}
				if !got.HasMore {
					break
				}
				path = prefix + collection + "&limit=50&cursor=" + cursor
			}
		}
	}
	const path = prefix + "users&limit=50"
	mux := http.NewServeMux()
	reads := 0
	removed := false
	mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
		reads++
		// Change membership at the credential check after scalePage has built the page.
		ctx := store.WithSQLStatementObserver(r.Context(), func(query string) {
			if !removed && strings.Contains(query, "SELECT s.user_id,s.expires_at,u.active FROM auth_sessions") {
				removed = true
				if err := p.repository.RemoveMember(t.Context(), p.data.Workspace.ID, user.ID); err != nil {
					t.Fatal(err)
				}
			}
		})
		p.peer.scaleMembers(w, r.WithContext(ctx))
	})
	w := browserPeerGET(t, p, p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux)), member, path)
	if !removed || reads != 1 || w.Code != 403 || strings.Contains(w.Body.String(), "items") {
		t.Fatalf("picker after removal: %d, reads %d", w.Code, reads)
	}
	if used := p.peer.store.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("picker retained %d work bytes", used)
	}
	p.assertBehind(t)
}

func TestUnstoredAccountSettingsDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	key := p.data.Workspace.URLKey
	guest, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Guest", idgen.New("guest-")+"@example.test", "guest", p.data.Teams[0].ID)
	handler := holdBrowserPeer(t, p)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.defaults", "", nil, func(data *domain.Bootstrap) error {
		delete(data.UserSettings, user.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read := func(h http.Handler) domain.UserSettings {
		settings := decodeRecorder[domain.UserSettings](t, browserPeerGET(t, p, h, guest, "/api/account/settings"), 200)
		if settings.UserID != user.ID || settings.InterfaceTheme == "" {
			t.Fatal("missing guest defaults")
		}
		settings.UpdatedAt = time.Time{}
		return settings
	}
	if !reflect.DeepEqual(read(p.host.Config.Handler), read(handler)) {
		t.Fatal("guest defaults differ during refresh")
	}
	p.assertBehind(t)
}

func TestPickerLargeCoreDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	key := p.data.Workspace.URLKey
	p.repository.SeedAgentBudgetMembersForTesting(t, key, p.data.Workspace.ID, 51)
	handler := holdBrowserPeer(t, p)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.templates", "", nil, func(data *domain.Bootstrap) error {
		for range 33 {
			data.DocumentTemplates = append(data.DocumentTemplates, domain.DocumentTemplate{ID: idgen.New("template-"), Name: "Unrelated", Description: strings.Repeat("x", 64<<10)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const path = "/api/resource-windows/members?collection=users&limit=50"
	read := func(h http.Handler, target string) store.RecordPage {
		return decodeRecorder[store.RecordPage](t, browserPeerGET(t, p, h, p.admin, target), 200)
	}
	want, got := read(p.host.Config.Handler, path), read(handler, path)
	if len(want.Items) != 50 || !want.HasMore || want.Next == "" || got.Next == "" {
		t.Fatal("expected 50 people and a continuation")
	}
	// The cursor seals are randomized. Use each on the other server.
	next := read(p.host.Config.Handler, path+"&cursor="+got.Next)
	if !reflect.DeepEqual(next, read(handler, path+"&cursor="+want.Next)) || next.HasMore || len(next.Items) == 0 {
		t.Fatal("picker continuations differ")
	}
	want.Next, got.Next = "", ""
	if !reflect.DeepEqual(want, got) {
		t.Fatal("picker page differs during refresh")
	}
	if used := p.peer.store.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("picker retained %d work bytes", used)
	}
	p.assertBehind(t)
}

func checkPreferenceDenials(t *testing.T, p syncChangesPair, path string, handle http.HandlerFunc, suspend *http.Client, user domain.User, signingOut *http.Client) {
	t.Helper()
	route, _, _ := strings.Cut(path, "?")
	field := map[string]string{"/api/account/settings": "interfaceTheme", "/api/workspace/preferences": "invitePermission", "/api/resource-windows/members": "items"}[route]
	changeBrowserPeerRead(t, p, suspend, route, path, handle, field, func() error {
		return p.repository.SuspendMember(t.Context(), p.data.Workspace.ID, user.ID)
	})
	changeBrowserPeerRead(t, p, signingOut, route, path, handle, field, func() error {
		authRequest[any](t, signingOut, "POST", p.host.URL+"/api/auth/logout", nil, "", http.StatusNoContent)
		return nil
	})
}

func retryPreferenceRead(t *testing.T, p syncChangesPair, client *http.Client, path string, handle http.HandlerFunc, change func() error) *httptest.ResponseRecorder {
	t.Helper()
	route, _, _ := strings.Cut(path, "?")
	mux := http.NewServeMux()
	calls := 0
	mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Context().Value(issueReadSnapshotKey{}) == nil {
			t.Fatal("expected snapshot on both attempts")
		}
		if calls == 1 {
			if err := change(); err != nil {
				t.Fatal(err)
			}
		}
		handle(w, r)
	})
	got := browserPeerGET(t, p, p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux)), client, path)
	want := browserPeerGET(t, p, p.host.Config.Handler, client, path)
	if calls != 2 || got.Code != 200 || want.Code != 200 || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
		t.Fatalf("%s retry differs from installed response, attempts=%d status=%d installed=%d", path, calls, got.Code, want.Code)
	}
	p.assertBehind(t)
	return got
}

func TestPickerPolicyChangesDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	id := p.data.Workspace.ID
	team := p.data.Teams[0].ID
	join := func(name, team string) (*http.Client, domain.User) {
		return resourceAccessScaleJoin(t, p.scalePlatformFixture, name, idgen.New("picker-")+"@example.test", "member", team)
	}
	viewer, user := join("Viewer", team)
	other, otherUser := join("Other", team)
	signingOut, _ := join("Leaving", team)
	_, private := join("Private", p.private)
	if err := p.repository.SetTeamMembership(t.Context(), id, p.private, user.ID, "member", true); err != nil {
		t.Fatal(err)
	}
	const users = "/api/resource-windows/members?collection=users&limit=50"
	const teams = "/api/resource-windows/members?collection=teamMembers&limit=50"
	// End the session at the same point on the idle server, after admission.
	idle, _ := join("Leaving at rest", team)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/resource-windows/members", func(w http.ResponseWriter, r *http.Request) {
		authRequest[any](t, idle, "POST", p.host.URL+"/api/auth/logout", nil, "", http.StatusNoContent)
		p.service.scaleMembers(w, r)
	})
	if w := browserPeerGET(t, p, p.service.withColdMetadataRouteMux(mux, p.service.authenticate(mux)), idle, users); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "items") {
		t.Fatalf("idle picker after sign-out: status %d", w.Code)
	}
	handler := holdBrowserPeer(t, p)
	retryPreferenceRead(t, p, viewer, users, p.peer.scaleMembers, func() error {
		return p.repository.UpdateMemberRole(t.Context(), id, otherUser.ID, "admin")
	})
	if w := browserPeerGET(t, p, handler, viewer, teams); w.Code != 200 || !strings.Contains(w.Body.String(), p.private+":"+private.ID) {
		t.Fatal("expected shared private team")
	}
	removed := retryPreferenceRead(t, p, viewer, teams, p.peer.scaleMembers, func() error {
		return p.repository.SetTeamMembership(t.Context(), id, p.private, user.ID, "member", false)
	})
	if strings.Contains(removed.Body.String(), p.private) {
		t.Fatal("team removal retained private memberships")
	}
	if w := browserPeerGET(t, p, handler, viewer, users); w.Code != 200 || !strings.Contains(w.Body.String(), private.Email) {
		t.Fatal("missing member directory witness")
	}
	demoted := retryPreferenceRead(t, p, viewer, users, p.peer.scaleMembers, func() error {
		return p.repository.UpdateMemberRole(t.Context(), id, user.ID, "guest")
	})
	if strings.Contains(demoted.Body.String(), private.Email) || strings.Contains(demoted.Body.String(), private.ID) || !strings.Contains(demoted.Body.String(), user.ID) {
		t.Fatal("unexpected guest directory after demotion")
	}
	checkPreferenceDenials(t, p, users, p.peer.scaleMembers, other, otherUser, signingOut)
	if used := p.peer.store.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("picker retained %d work bytes", used)
	}
}

func TestPickerLargeSettingsDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	p := newBrowserPeer(t)
	key := p.data.Workspace.URLKey
	client, viewer := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Viewer", idgen.New("viewer-")+"@example.test", "member", p.data.Teams[0].ID)
	p.repository.SeedAgentBudgetMembersForTesting(t, key, p.data.Workspace.ID, 40)
	handler := holdBrowserPeer(t, p)
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.pickerSettings", "", nil, func(data *domain.Bootstrap) error {
		if data.UserSettings == nil {
			data.UserSettings = make(map[string]domain.UserSettings)
		}
		if data.Settings == nil {
			data.Settings = make(map[string]any)
		}
		data.UserSettings[viewer.ID] = domain.UserSettings{UserID: viewer.ID, JobTitle: "Picker viewer"}
		data.Settings["calendarAvailability"] = map[string]any{viewer.ID: until}
		// Each 64 KiB string costs at least 128 KiB in the logical source.
		for i := range 40 {
			id := key + "-member" + strconv.Itoa(i)
			data.UserSettings[id] = domain.UserSettings{UserID: id, JobTitle: strings.Repeat("x", 64<<10)}
			data.Settings["unrelated-"+id] = strings.Repeat("y", 64<<10)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const path = "/api/resource-windows/members?collection=users&limit=50"
	if err := p.repository.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if state, err := p.repository.WorkspacePeerState(t.Context(), key); err != nil || !state.Current {
		t.Fatalf("picker fixture not installed: %v", err)
	}
	want := browserPeerGET(t, p, p.host.Config.Handler, client, path)
	got := browserPeerGET(t, p, handler, client, path)
	if want.Code != 200 || got.Code != 200 || !bytes.Equal(want.Body.Bytes(), got.Body.Bytes()) {
		t.Fatalf("picker pages differ or failed (installed %d, snapshot %d)", want.Code, got.Code)
	}
	if !strings.Contains(got.Body.String(), "Picker viewer") || !strings.Contains(got.Body.String(), until) {
		t.Fatal("picker omitted viewer settings or calendar availability")
	}
	p.assertBehind(t)
}
