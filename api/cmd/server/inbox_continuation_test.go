package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestInboxContinuationSkipUnreadCount(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		ids := []string{}
		now := time.Now().UTC()
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.inbox", "", nil, func(data *domain.Bootstrap) error {
			data.Notifications = nil
			ids = nil
			for i := range 5 {
				at := now.Add(-time.Duration(i) * time.Minute)
				id := idgen.New("notice_")
				ids = append(ids, id)
				data.Notifications = append(data.Notifications, domain.Notification{ID: id, RecipientID: f.data.Viewer.ID, Actor: f.data.Viewer, Type: "integration", SourceType: "integration", SourceID: "connection", CreatedAt: at, UpdatedAt: at})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		read := func(params string, count bool) store.NotificationPage {
			t.Helper()
			counted := false
			ctx := store.WithSQLStatementObserver(t.Context(), func(sql string) {
				if strings.Contains(sql, "UNION ALL SELECT 0,n.id,n.created_at,") {
					counted = true
				}
			})
			r := draftRequest(ctx, f, f.admin, http.MethodGet, "/api/notifications?limit=2"+params, "")
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			var fields map[string]json.RawMessage
			var page store.NotificationPage
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &fields) != nil || json.Unmarshal(w.Body.Bytes(), &page) != nil {
				t.Fatalf("invalid page, status %d", w.Code)
			}
			_, present := fields["unreadCount"]
			if counted != count || present != count || count && page.UnreadCount != len(ids) {
				t.Fatalf("count query=%v field=%v count=%d, want count enabled=%v", counted, present, page.UnreadCount, count)
			}
			return page
		}
		first := read("", true)
		if !reflect.DeepEqual(first, read("&skipUnreadCount=true", true)) {
			t.Fatal("first page changed")
		}
		if !first.HasMore || first.NextCursor == "" {
			t.Fatal("missing first cursor")
		}
		cursor := "&cursor=" + url.QueryEscape(first.NextCursor)
		defaultPage := read(cursor, true)
		if !defaultPage.HasMore || defaultPage.NextCursor == "" || len(defaultPage.Notifications) != 2 || defaultPage.Notifications[0].ID != ids[2] || defaultPage.Notifications[1].ID != ids[3] {
			t.Fatal("wrong second page")
		}
		if !reflect.DeepEqual(defaultPage, read(cursor+"&skipUnreadCount=false", true)) {
			t.Fatal("explicit false changed the page")
		}
		defaultPage.UnreadCount = 0
		if !reflect.DeepEqual(defaultPage, read(cursor+"&skipUnreadCount=true", false)) {
			t.Fatal("items, order or next cursor changed")
		}
	}
}
