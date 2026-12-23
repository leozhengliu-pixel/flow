package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// documentNoticeFixture reads the notices of documents from the database.
type documentNoticeFixture struct {
	initiativeLinkFixture
	database *scaleDatabase
}

func newDocumentNoticeFixture(t *testing.T) documentNoticeFixture {
	f := newInitiativeLinkFixture(t)
	return documentNoticeFixture{f, &scaleDatabase{config: platformDatabaseFixtureScaleDatabaseConfig(t)}}
}

func storedContent[T any](t *testing.T, f documentNoticeFixture, kind string) []T {
	t.Helper()
	rows := f.database.query(t, "SELECT data FROM workspace_content_records WHERE kind='"+kind+"' AND workspace_key=?", f.key)
	defer rows.Close()
	var result []T
	for rows.Next() {
		var raw []byte
		var item T
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatal(err)
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func (f documentNoticeFixture) notices(t *testing.T, document string) []domain.Notification {
	t.Helper()
	return slices.DeleteFunc(storedContent[domain.Notification](t, f, "notification"), func(n domain.Notification) bool {
		return n.SourceType != "document" || n.SourceID != document
	})
}

// document creates a document that everyone on its team can edit.
func (f documentNoticeFixture) document(t *testing.T, team string, subscribers ...string) documentSaves {
	t.Helper()
	document := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
		map[string]any{"title": "Before", "teamIds": []string{team}, "subscriberIds": subscribers}, f.key, http.StatusCreated)
	authRequest[[]domain.DocumentPermission](t, f.admin, http.MethodPut, f.host.URL+"/api/documents/"+document.ID+"/permissions",
		map[string]any{"permissions": []map[string]string{{"subjectType": "team", "subjectId": team, "role": "editor"}}}, f.key, http.StatusOK)
	return documentSaves{f.admin, f.host, f.key, "/api/documents/" + document.ID}
}

// prepare makes the next save take its inputs from the installed copy, or read
// the records with SQL. It returns a check of what the save did.
func (f documentNoticeFixture) prepare(t *testing.T, installed bool) func(name string) {
	t.Helper()
	if err := f.peers.stores[0].ReloadWorkspaceFromSQLForTesting(t.Context(), f.key); err != nil {
		t.Fatal(err)
	}
	if !installed {
		if err := f.peers.stores[0].ForgetInstalledMetadataRevisionForTesting(f.key); err != nil {
			t.Fatal(err)
		}
	}
	before := store.ResidentWriteStatsForTesting()["installed-copy.used"]
	return func(name string) {
		t.Helper()
		if used := store.ResidentWriteStatsForTesting()["installed-copy.used"] > before; used != installed {
			t.Errorf("%s: prepared from the copy %t, want %t", name, used, installed)
		}
	}
}

// A notice can be read, and sent by mail, while a save that would add to it is
// prepared. The save must not store the notice as it was before.
func TestDocumentSaveKeepsAReadNotice(t *testing.T) {
	f := newDocumentNoticeFixture(t)
	reader, readerUser := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Reader", "notice-reader@example.test", "member", f.public)
	writer, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Writer", "notice-writer@example.test", "member", f.public)
	for _, way := range []string{"installed copy", "SQL", "create"} {
		t.Run(way, func(t *testing.T) {
			d := f.document(t, f.public, readerUser.ID)
			id := strings.TrimPrefix(d.path, "/api/documents/")
			admin, _ := d.session(f.admin)
			if w := d.save(t.Context(), admin, `{"title":"First"}`); w.Code != http.StatusOK {
				t.Fatalf("first save: %d %s", w.Code, w.Body)
			}
			first := slices.DeleteFunc(f.notices(t, id), func(n domain.Notification) bool { return n.Type != notificationDocumentChanges })
			if len(first) != 1 || first[0].ReadAt != nil || first[0].RecipientID != readerUser.ID {
				t.Fatalf("notices of the first save: %+v", first)
			}
			sent := map[string]bool{}
			interrupted := false
			check := f.prepare(t, way != "SQL")
			restore := store.SetResidentWriteBeforeCommitForTesting(func() {
				if interrupted {
					return
				}
				interrupted = true
				authRequest[any](t, reader, http.MethodPatch, f.host.URL+"/api/notifications/"+first[0].ID, map[string]any{"read": true}, f.key, http.StatusOK)
				for _, delivery := range storedContent[domain.NotificationDelivery](t, f, "delivery") {
					if delivery.NotificationID != first[0].ID {
						continue
					}
					sent[delivery.ID] = true
					if err := f.peers.stores[0].MutateNotificationDelivery(t.Context(), f.key, delivery.ID, func(d *domain.NotificationDelivery) error {
						d.Status = "sent"
						return nil
					}); err != nil {
						t.Error(err)
					}
				}
			})
			defer restore()
			sign, _ := d.session(writer)
			if way == "create" {
				created := authRequest[domain.Document](t, writer, http.MethodPost, f.host.URL+"/api/documents",
					map[string]any{"title": "Another", "teamIds": []string{f.public}, "content": "Hello",
						"contentData": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "mention", "attrs": map[string]any{"id": readerUser.ID, "label": "Reader"}}}}}}}, f.key, http.StatusCreated)
				id = created.ID
			} else {
				if w := d.save(t.Context(), sign, `{"title":"Second"}`); w.Code != http.StatusOK {
					t.Fatalf("second save: %d %s", w.Code, w.Body)
				}
				check(way)
			}
			if !interrupted || len(sent) == 0 {
				t.Fatalf("nothing happened between the preparation and the commit: %t, %d deliveries", interrupted, len(sent))
			}
			kept, added := false, 0
			for _, notice := range storedContent[domain.Notification](t, f, "notification") {
				if notice.ID == first[0].ID {
					kept = notice.ReadAt != nil && notice.OccurrenceCount == 1 && notice.Actor.ID == first[0].Actor.ID
				} else if notice.SourceID == id && notice.ReadAt == nil && (notice.Type == notificationDocumentChanges || notice.Type == notificationDocumentMention) {
					added++
				}
			}
			if !kept || added != 1 {
				t.Errorf("the read notice is kept: %t, new notices: %d", kept, added)
			}
			for _, delivery := range storedContent[domain.NotificationDelivery](t, f, "delivery") {
				if sent[delivery.ID] && delivery.Status != "sent" {
					t.Errorf("delivery %s was sent and is %s again", delivery.ID, delivery.Status)
				}
			}
		})
	}
}

// A save prepared from the installed copy has no member list of its own. It
// must reach the same people as a save that reads all records with SQL.
func TestDocumentSaveReachesTheSamePeople(t *testing.T) {
	f := newDocumentNoticeFixture(t)
	person := func(name, role string, teams ...string) string {
		_, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, name, strings.ReplaceAll(strings.ToLower(name), " ", "-")+"@people.example.test", role, teams...)
		return user.ID
	}
	names := map[string]string{
		person("Member", "member", f.private): "member",
		// Mentioned, but never in the workspace's stored user list before.
		person("Quiet member", "member", f.private):   "quiet member",
		person("Guest", "guest", f.private):           "guest",
		person("Outside guest", "guest", f.public):    "outside guest",
		person("Outsider", "member", f.public):        "outsider",
		person("Closed account", "member", f.private): "closed account",
		person("Suspended", "member", f.private):      "suspended",
	}
	ids := map[string]string{}
	subscribers := []string{}
	for id, name := range names {
		ids[name] = id
		if name != "quiet member" {
			subscribers = append(subscribers, id)
		}
	}
	key := signedByKey(scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.private}))
	otherKey := signedByKey(scaleKey(t, f.scalePlatformFixture, []string{"read", "write"}, []string{f.public}))
	type way struct {
		name      string
		installed bool
		saves     documentSaves
	}
	var ways []way
	for _, credential := range []string{"session", "key"} {
		ways = append(ways, way{credential, true, f.document(t, f.private, subscribers...)}, way{credential, false, f.document(t, f.private, subscribers...)})
	}
	// Another workspace can close an account and leave the membership here.
	query := "UPDATE auth_users SET active=0 WHERE id=?"
	if strings.HasPrefix(f.database.config.Driver, "postgres") {
		query = strings.Replace(query, "?", "$1", 1)
	}
	if _, err := f.database.sqlDB(t).ExecContext(t.Context(), query, ids["closed account"]); err != nil {
		t.Fatal(err)
	}
	if err := f.peers.stores[0].SuspendMember(t.Context(), f.data.Workspace.ID, ids["suspended"]); err != nil {
		t.Fatal(err)
	}
	mentions := []any{}
	for _, id := range ids {
		mentions = append(mentions, map[string]any{"type": "mention", "attrs": map[string]any{"id": id, "label": names[id]}})
	}
	content := string(mustJSON(t, map[string]any{"content": "All", "contentData": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": mentions}}}}))
	want := []string{
		"documentChanges to guest", "documentChanges to member",
		"documentMention to guest", "documentMention to member", "documentMention to quiet member",
	}
	for _, way := range ways {
		label := way.name + " with SQL"
		if way.installed {
			label = way.name + " from the copy"
		}
		sign, _ := way.saves.session(f.admin)
		if way.name == "key" {
			sign = key
		}
		var answer *httptest.ResponseRecorder
		check := f.prepare(t, way.installed)
		if answer = way.saves.save(t.Context(), sign, content); answer.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", label, answer.Code, answer.Body)
		}
		check(label)
		var got []string
		for _, notice := range f.notices(t, strings.TrimPrefix(way.saves.path, "/api/documents/")) {
			if notice.Type == notificationDocumentChanges || notice.Type == notificationDocumentMention {
				got = append(got, notice.Type+" to "+names[notice.RecipientID])
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", label, got, want)
		}
		if way.name == "key" {
			f.prepare(t, way.installed)
			if answer = way.saves.save(t.Context(), otherKey, `{"title":"Outside the key's teams"}`); answer.Code != http.StatusForbidden && answer.Code != http.StatusNotFound {
				t.Errorf("%s: key of another team: %d %s", label, answer.Code, answer.Body)
			}
		}
	}
}
