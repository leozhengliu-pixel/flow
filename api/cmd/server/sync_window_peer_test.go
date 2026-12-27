package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func TestSyncLocalIssueChangesDuringPeerLag(t *testing.T) {
	enableLocalStoreShadowTest(t)
	p := newBrowserPeer(t)
	ws := p.data.Workspace
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("local-")+"@example.test", "member", p.data.Teams[0].ID, p.private)
	issue := authRequest[domain.Issue](t, p.admin, http.MethodPost, p.host.URL+"/api/issue-records",
		map[string]string{"title": "Initial", "teamId": p.private}, ws.URLKey, http.StatusCreated)
	handler := holdBrowserPeer(t, p)
	edit := func(title string) {
		t.Helper()
		issue = authRequest[domain.Issue](t, p.admin, http.MethodPatch, p.host.URL+"/api/issue-records/"+issue.ID,
			map[string]any{"title": title, "expectedVersion": issue.Version}, ws.URLKey, http.StatusOK)
	}
	id, epoch, start, err := p.repository.ReadMemberJournalStamp(t.Context(), ws.URLKey, user.ID)
	if err != nil || id != ws.ID || epoch == "" {
		t.Fatalf("missing initial issue checkpoint: %v", err)
	}
	query := func(workspaceID, after, authz string) string {
		return "surface=local-store&mode=issues&workspaceId=" + workspaceID + "&after=" + after + "&authzEpoch=" + url.QueryEscape(authz)
	}
	get := func(h http.Handler, q string) *httptest.ResponseRecorder {
		t.Helper()
		return browserPeerGET(t, p, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set(localStoreHeader, user.ID)
			h.ServeHTTP(w, r)
		}), member, "/api/sync/changes?"+q)
	}
	check := func(q string) localStoreIssueDelta {
		t.Helper()
		want, got := get(p.host.Config.Handler, q), get(handler, q)
		if want.Code != http.StatusOK || got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
			t.Fatalf("local changes differ from installed response: status %d, installed %d", got.Code, want.Code)
		}
		return decodeRecorder[localStoreIssueDelta](t, got, http.StatusOK)
	}
	edit("Missed edit")
	first := p.head(t)
	q := query(id, start, epoch)
	page := check(q)
	if page.ResyncRequired || page.Head != first || page.Next != first || page.Revision == "" || page.EventCursor == "" ||
		len(page.Transactions) != 1 || len(page.Transactions[0].Upserts) != 1 || page.Transactions[0].Upserts[0].Key.ID != issue.ID {
		t.Fatal("missing the committed issue or its checkpoint")
	}
	// A later edit belongs to the next poll, including its record version and event cursor.
	reader := p
	reader.data.Viewer = user
	before := get(p.host.Config.Handler, q)
	during := reader.read(t, member, "", q, 1, func(*http.Request) { edit("Next edit") })
	if during.Code != http.StatusOK || !bytes.Equal(during.Body.Bytes(), before.Body.Bytes()) || !strings.Contains(during.Body.String(), "Missed edit") {
		t.Fatal("the issue and checkpoint did not come from the same read")
	}
	next := check(query(id, first, epoch))
	if next.ResyncRequired || next.Next != p.head(t) || next.Next == first || next.EventCursor == page.EventCursor ||
		len(next.Transactions) != 1 || len(next.Transactions[0].Upserts) != 1 || !bytes.Contains(next.Transactions[0].Upserts[0].Data, []byte("Next edit")) {
		t.Fatal("the next poll missed the concurrent issue edit")
	}
	if empty := check(query(id, next.Next, epoch)); empty.Next != next.Next || empty.ResyncRequired || len(empty.Transactions) != 0 {
		t.Fatal("resuming at the head repeated an edit")
	}
	for _, invalid := range []string{query(ws.URLKey, start, epoch), query(id, start, "obsolete"), query(id, "9223372036854775807", epoch)} {
		args, _ := url.ParseQuery(invalid)
		if reset := check(invalid); !reset.ResyncRequired || len(reset.Transactions) != 0 || reset.Next != args.Get("after") {
			t.Fatal("a refused checkpoint must signal a reload without advancing")
		}
	}
	// Recovery was authorized for a previous workspace at this address.
	recovered := get(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), checkpointReadAttemptKey{}, "previous-workspace")))
	}), q)
	if recovered.Code != http.StatusForbidden || strings.Contains(recovered.Body.String(), "transactions") {
		t.Fatalf("checkpoint recovery changed workspace: %d", recovered.Code)
	}
	revoked := reader.read(t, member, "", q, 2, func(*http.Request) {
		if err := p.repository.SetTeamMembership(t.Context(), id, p.private, user.ID, "member", false); err != nil {
			t.Fatal(err)
		}
	})
	reset := decodeRecorder[localStoreIssueDelta](t, revoked, http.StatusOK)
	if !reset.ResyncRequired || reset.Next != start || reset.AuthzEpoch == epoch || len(reset.Transactions) != 0 || strings.Contains(revoked.Body.String(), issue.ID) {
		t.Fatal("expected a fresh reset after team access changed")
	}
	denied := reader.read(t, member, "", query(id, start, reset.AuthzEpoch), 1, func(*http.Request) {
		if err := p.repository.RemoveMember(t.Context(), id, user.ID); err != nil {
			t.Fatal(err)
		}
	})
	if denied.Code != http.StatusForbidden || strings.Contains(denied.Body.String(), "authzEpoch") {
		t.Fatalf("delivered an issue checkpoint after membership ended: %d", denied.Code)
	}
	signedOut := p.read(t, p.admin, "", query(id, start, "obsolete"), 1, func(*http.Request) {
		authRequest[any](t, p.admin, http.MethodPost, p.host.URL+"/api/auth/logout", nil, "", http.StatusNoContent)
	})
	if signedOut.Code != http.StatusForbidden || strings.Contains(signedOut.Body.String(), "authzEpoch") {
		t.Fatalf("delivered a reset after logout: %d", signedOut.Code)
	}
	p.assertBehind(t)
}
