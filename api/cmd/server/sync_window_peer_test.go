package main

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestSyncWindowChangesDuringPeerLag(t *testing.T) {
	p := newBrowserPeer(t)
	ws := p.data.Workspace
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("window-")+"@example.test", "member", p.data.Teams[0].ID)
	head := func() int64 {
		t.Helper()
		n, err := p.repository.WorkspaceChangeHeadByID(t.Context(), ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	handler := holdBrowserPeer(t, p)
	check := func(client *http.Client, after int64, reset, own bool) string {
		t.Helper()
		path := "/api/sync/changes?surface=resource-window&after=" + strconv.FormatInt(after, 10) + "&settings=1"
		want := browserPeerGET(t, p, p.host.Config.Handler, client, path)
		got := browserPeerGET(t, p, handler, client, path)
		page := decodeRecorder[syncV2ChangesResponse](t, got, http.StatusOK)
		if want.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) ||
			page.Head != strconv.FormatInt(head(), 10) || page.Next != page.Head || page.ResyncRequired != reset ||
			strings.Contains(got.Body.String(), `"viewerSettingsChanged":true`) != own {
			t.Fatalf("window recovery differs at cursor %d, reset=%t own=%t", after, reset, own)
		}
		return path
	}
	start := head()
	check(member, start, false, false)
	if err := p.repository.MutateUserSettings(store.ContextWithActor(t.Context(), user), ws.URLKey, user.ID, map[string]string{"language": "en"}, func(data *domain.Bootstrap) error {
		settings := data.UserSettings[user.ID]
		settings.UserID, settings.Language, settings.UpdatedAt = user.ID, "en", time.Now().UTC()
		data.UserSettings[user.ID] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(member, start, false, true)
	check(p.admin, start, false, false)
	// A missed issue event requires a reload even after a settings-only page.
	before := head()
	authRequest[domain.Issue](t, p.admin, http.MethodPost, p.host.URL+"/api/issue-records",
		map[string]string{"title": "Missed issue", "teamId": p.data.Teams[0].ID}, ws.URLKey, http.StatusCreated)
	path := check(member, before, true, false)
	check(member, head()+1, true, false)
	revokeBrowserPeerRead(t, p, member, user, "/api/sync/changes", path, p.peer.syncChanges, "authzEpoch")
}
