package main

import (
	"bytes"
	"net/http"
	"reflect"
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
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "member", team)
	guest, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Guest", idgen.New("guest-")+"@example.test", "guest", team)
	if err := p.peer.store.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	handle, want := p.peer.getUserSettings, `"interfaceTheme":"Dark"`
	if path == "/api/workspace/preferences" {
		handle, want = p.peer.getWorkspacePreferences, `"invitePermission":"members"`
		authRequest[domain.WorkspaceSettings](t, p.admin, "PATCH", p.host.URL+path, map[string]string{"invitePermission": "members"}, key, 200)
	} else {
		authRequest[domain.UserSettings](t, member, "PATCH", p.host.URL+path, map[string]string{"interfaceTheme": "Dark"}, key, 200)
	}
	handler := holdBrowserPeer(t, p)
	checkBrowserPeerPage(t, p, handler, member, path, want)
	for _, client := range []*http.Client{p.admin, member, guest} {
		base := browserPeerGET(t, p, p.host.Config.Handler, client, path)
		page := browserPeerGET(t, p, handler, client, path)
		if base.Code != 200 || page.Code != base.Code || !bytes.Equal(page.Body.Bytes(), base.Body.Bytes()) {
			t.Fatalf("%s differs from installed response (%d, %d)", path, page.Code, base.Code)
		}
	}
	revokeBrowserPeerRead(t, p, member, user, path, path, handle, want)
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
	private, _ := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Private", idgen.New("private-")+"@example.test", "member", p.private)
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
	mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
		reads++
		data, _, _, ok := p.peer.resourceReadsScaleMetadata(w, r, "users")
		if !ok || len(data.Users) == 0 {
			t.Fatal("missing picker rows")
		}
		if err := p.repository.RemoveMember(t.Context(), p.data.Workspace.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		p.peer.writeSyncJSON(w, r, map[string]any{"items": data.Users}, store.MetadataRecordPageMaxBytes)
	})
	w := browserPeerGET(t, p, p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux)), member, path)
	if reads != 1 || w.Code != 403 || strings.Contains(w.Body.String(), "items") {
		t.Fatalf("picker after removal: %d, reads %d", w.Code, reads)
	}
	if used := p.peer.store.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatalf("picker retained %d work bytes", used)
	}
	p.assertBehind(t)
}
