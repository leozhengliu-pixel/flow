package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestNotificationListDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, writer)
	workspace, owner := f.data.Workspace.URLKey, f.data.Viewer
	member, user := resourceAccessScaleJoin(t, f, "Inbox member", idgen.New("inbox-")+"@example.test", "member", f.data.Teams[0].ID)
	peer := documentDetailPeer(t, config, workspace) // one connection, installation blocked
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := writer.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "test.notification_snapshot", "", nil, func(data *domain.Bootstrap) error {
		// Notification records alone need not change the metadata revision.
		data.Workspace.Name += " (updated)"
		data.Notifications = []domain.Notification{
			{ID: "first", RecipientID: user.ID, Actor: domain.User{ID: owner.ID}, CreatedAt: now, UpdatedAt: now},
			{ID: "second", RecipientID: user.ID, Actor: domain.User{ID: owner.ID}, CreatedAt: now.Add(-time.Minute), UpdatedAt: now},
			{ID: "private", RecipientID: owner.ID, Actor: domain.User{ID: user.ID}, CreatedAt: now, UpdatedAt: now},
		}
		data.NotificationDeliveries = []domain.NotificationDelivery{
			{ID: "pending", NotificationID: "first", RecipientID: user.ID, Channel: "desktop", Status: "pending", CreatedAt: now, UpdatedAt: now},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := peer.store.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
		t.Fatal(err)
	}
	lag, err := peer.store.WorkspacePeerState(t.Context(), workspace)
	if err != nil || lag.Current || lag.MetadataRevision <= lag.InstalledRevision {
		t.Fatalf("peer must start behind: %+v err=%v", lag, err)
	}
	base := f.host.URL + "/api/notifications"
	get := func(client *http.Client, query string, attempts int, during func(*http.Request, int)) *httptest.ResponseRecorder {
		t.Helper()
		mux := http.NewServeMux()
		dispatched, probes := 0, 0
		mux.HandleFunc("GET /api/notifications", func(w http.ResponseWriter, r *http.Request) {
			dispatched++
			if _, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); !ok {
				t.Fatal("missing notification authorization snapshot")
			}
			if during != nil {
				during(r, dispatched)
			}
			peer.listNotifications(w, r)
		})
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		ctx = store.WithSQLStatementObserver(ctx, func(query string) {
			if documentDetailPeerProbe(query) {
				probes++
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, base+query, nil)
		req.Header.Set("X-Workspace-Key", workspace)
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		before := peer.store.MetadataWorkUsedForTesting()
		peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)).ServeHTTP(w, req)
		if after := peer.store.MetadataWorkUsedForTesting(); after != before {
			t.Fatalf("notification work before=%d after=%d", before, after)
		}
		if dispatched != attempts || probes != 0 {
			t.Fatalf("status %d dispatches %d want %d peer probes %d want 0", w.Code, dispatched, attempts, probes)
		}
		return w
	}
	markRead := func(id string) {
		t.Helper()
		input := domain.NotificationBatchInput{Action: "markRead", IDs: []string{id}}
		if n, err := writer.BatchNotificationRecords(t.Context(), workspace, user.ID, input, nil); err != nil || n != 1 {
			t.Fatalf("mark read count=%d err=%v", n, err)
		}
	}
	func() {
		defer peer.store.SetMetadataWorkLimitForTesting(1 << 20)()
		refused := get(member, "", 0, nil)
		if refused.Code != http.StatusServiceUnavailable || refused.Header().Get("Retry-After") != "2" {
			t.Fatalf("snapshot admission refusal: status=%d Retry-After=%q", refused.Code, refused.Header().Get("Retry-After"))
		}
	}()
	// The post-authorization write must affect neither the count nor the rows.
	first := decodeRecorder[store.NotificationPage](t, get(member, "?limit=1", 1, func(*http.Request, int) {
		markRead("first")
	}), http.StatusOK)
	if !first.HasMore || first.NextCursor == "" || first.UnreadCount != 2 || len(first.Notifications) != 1 ||
		first.Notifications[0].ID != "first" || first.Notifications[0].ReadAt != nil || first.Notifications[0].Actor.Name != owner.Name {
		t.Fatal("first page did not match the authorized count, actor and row")
	}
	next := decodeRecorder[store.NotificationPage](t, get(member, "?limit=1&cursor="+first.NextCursor, 1, nil), http.StatusOK)
	if next.HasMore || next.NextCursor != "" || next.UnreadCount != 1 || len(next.Notifications) != 1 || next.Notifications[0].ID != "second" {
		t.Fatal("next page missed committed state or cursor")
	}
	for _, query := range []string{"?cursor=!", "?read=invalid"} {
		if w := get(member, query, 1, nil); w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "unreadCount") {
			t.Fatalf("invalid %s returned %d or partial data", query, w.Code)
		}
	}
	for _, query := range []string{"?read=true", "?id=first", "?id=private", "?pendingDesktop=true", "?includeArchived=true&includeDeleted=true&includeSnoozed=true"} {
		// Preserve the complete direct-handler response, including omitted fields.
		ctx := context.WithValue(t.Context(), authUserContextKey{}, user)
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, base+query, nil)
		req.Header.Set("X-Workspace-Key", workspace)
		want := httptest.NewRecorder()
		f.service.listNotifications(want, req)
		got := get(member, query, 1, nil)
		if got.Code != http.StatusOK || got.Body.String() != want.Body.String() || strings.Contains(got.Body.String(), "private") {
			t.Fatalf("%s diverged from the authorized inbox", query)
		}
	}
	other := decodeRecorder[store.NotificationPage](t, get(f.admin, "", 1, nil), http.StatusOK)
	if other.UnreadCount != 1 || len(other.Notifications) != 1 || other.Notifications[0].ID != "private" {
		t.Fatal("owner inbox mixed with member inbox")
	}

	setRole := func(role string) {
		t.Helper()
		if err := writer.UpdateMemberRole(t.Context(), f.data.Workspace.ID, user.ID, role); err != nil {
			t.Fatal(err)
		}
	}
	retried := decodeRecorder[store.NotificationPage](t, get(member, "?read=false", 2, func(_ *http.Request, n int) {
		if n == 1 {
			markRead("second")
			setRole("admin")
		}
	}), http.StatusOK)
	if retried.UnreadCount != 0 || len(retried.Notifications) != 0 {
		t.Fatal("authorization retry delivered the rejected page")
	}
	denied := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "notifications") {
			t.Fatalf("revoked inbox returned %d or partial data", w.Code)
		}
	}
	// The access policy moves during both attempts, but the reader keeps access.
	busy := get(member, "", 2, func(_ *http.Request, n int) {
		if n == 1 {
			setRole("member")
		} else {
			setRole("admin")
		}
	})
	if busy.Code != http.StatusServiceUnavailable || busy.Header().Get("Retry-After") == "" || strings.Contains(busy.Body.String(), "notifications") {
		t.Fatalf("inbox with moving access returned %d, Retry-After %q or partial data", busy.Code, busy.Header().Get("Retry-After"))
	}
	if again := decodeRecorder[store.NotificationPage](t, get(member, "", 1, nil), http.StatusOK); len(again.Notifications) != 2 {
		t.Fatalf("inbox after the changes has %d notifications", len(again.Notifications))
	}
	// The access is gone when the second attempt ends.
	denied(get(member, "", 2, func(_ *http.Request, n int) {
		if n == 1 {
			setRole("member")
		} else if err := writer.SuspendMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
			t.Fatal(err)
		}
	}))
	if err := writer.ResumeMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	denied(get(member, "", 1, func(*http.Request, int) {
		if err := writer.SuspendMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
			t.Fatal(err)
		}
	}))
	denied(get(f.admin, "", 1, func(r *http.Request, _ int) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Logout(t.Context(), cookie.Value); err != nil {
			t.Fatal(err)
		}
	}))
	if state, err := peer.store.WorkspacePeerState(t.Context(), workspace); err != nil || state.Current || state.InstalledRevision != lag.InstalledRevision {
		t.Fatalf("unexpected peer install current=%t err=%v", state.Current, err)
	}
}
