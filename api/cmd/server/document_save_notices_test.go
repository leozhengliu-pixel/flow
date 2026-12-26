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

// expect refreshes the installed copy. It returns a check of whether the next
// save took its inputs from it. One that also sets the icon reads them with SQL.
func (f documentNoticeFixture) expect(t *testing.T, installed bool) func(name string) {
	t.Helper()
	if err := f.peers.stores[0].ReloadWorkspaceFromSQLForTesting(t.Context(), f.key); err != nil {
		t.Fatal(err)
	}
	before := store.ResidentWriteStatsForTesting()["installed-copy.used"]
	return func(name string) {
		t.Helper()
		if used := store.ResidentWriteStatsForTesting()["installed-copy.used"] > before; used != installed {
			t.Errorf("%s: prepared from the copy %t, want %t", name, used, installed)
		}
	}
}

// mentions is a document's text that names people.
func mentions(t *testing.T, icon string, ids ...string) string {
	t.Helper()
	people := []any{map[string]any{"type": "text", "text": "Hello"}}
	for _, id := range ids {
		people = append(people, map[string]any{"type": "mention", "attrs": map[string]any{"id": id, "label": "Person"}})
	}
	input := map[string]any{"content": strings.Repeat("Hello ", 1+len(ids)), "contentData": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": people}}}}
	if icon != "" {
		input["icon"] = icon
	}
	return string(mustJSON(t, input))
}

// A notice can be read, and sent by mail, while a save that would add to it is
// prepared. The save must not store the notice as it was before.
func TestDocumentSaveKeepsAReadNotice(t *testing.T) {
	f := newDocumentNoticeFixture(t)
	reader, readerUser := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Reader", "notice-reader@example.test", "member", f.public)
	writer, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Writer", "notice-writer@example.test", "member", f.public)
	for _, way := range []string{"installed copy", "SQL", "create"} {
		t.Run(way, func(t *testing.T) {
			d := f.document(t, f.public)
			id := strings.TrimPrefix(d.path, "/api/documents/")
			admin, _ := d.session(f.admin)
			// A person who is mentioned again is told in the unread notice.
			for _, body := range []string{mentions(t, "", readerUser.ID), mentions(t, "")} {
				if w := d.save(t.Context(), admin, body); w.Code != http.StatusOK {
					t.Fatalf("first save: %d %s", w.Code, w.Body)
				}
			}
			first := slices.DeleteFunc(f.notices(t, id), func(n domain.Notification) bool { return n.Type != notificationDocumentMention })
			if len(first) != 1 || first[0].ReadAt != nil || first[0].RecipientID != readerUser.ID {
				t.Fatalf("notices of the first save: %+v", first)
			}
			sent := map[string]bool{}
			interrupted := false
			check := f.expect(t, way != "SQL")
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
			want := 1
			if way == "create" {
				// A new document tells nobody, and leaves all notices alone.
				want = 0
				created := authRequest[domain.Document](t, writer, http.MethodPost, f.host.URL+"/api/documents",
					map[string]any{"title": "Another", "teamIds": []string{f.public}}, f.key, http.StatusCreated)
				id = created.ID
			} else {
				icon := ""
				if way == "SQL" {
					icon = "Document"
				}
				if w := d.save(t.Context(), sign, mentions(t, icon, readerUser.ID)); w.Code != http.StatusOK {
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
				} else if notice.SourceID == id && notice.ReadAt == nil && notice.Type == notificationDocumentMention {
					added++
				}
			}
			if !kept || added != want {
				t.Errorf("the read notice is kept: %t, new notices: %d, want %d", kept, added, want)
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
	_, app := f.applicationIn(t, []string{f.private}, "read", "write")
	person := func(name, role string, teams ...string) string {
		_, user := resourceAccessScaleJoin(t, f.scalePlatformFixture, name, strings.ReplaceAll(strings.ToLower(name), " ", "-")+"@people.example.test", role, teams...)
		return user.ID
	}
	names := map[string]string{
		// Subscribed and mentioned, but applications receive neither notice.
		app.SubjectUserID:                     "application",
		person("Member", "member", f.private): "member",
		// Mentioned, but not subscribed.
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
	for _, way := range []way{{name: "session", installed: true}, {name: "session"}, {name: "key", installed: true}} {
		way.saves = f.document(t, f.private, subscribers...)
		ways = append(ways, way)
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
	// Nobody can mention an account that is closed or suspended.
	var mentioned []string
	for name, id := range ids {
		if name != "closed account" && name != "suspended" {
			mentioned = append(mentioned, id)
		}
	}
	want := []string{
		"documentChanges to guest", "documentChanges to member",
		"documentMention to guest", "documentMention to member", "documentMention to quiet member",
	}
	for _, way := range ways {
		label, icon := way.name+" with SQL", "Document"
		if way.installed {
			label, icon = way.name+" from the copy", ""
		}
		sign, _ := way.saves.session(f.admin)
		if way.name == "key" {
			sign = key
		}
		var answer *httptest.ResponseRecorder
		check := f.expect(t, way.installed)
		if answer = way.saves.save(t.Context(), sign, mentions(t, icon, mentioned...)); answer.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", label, answer.Code, answer.Body)
		}
		check(label)
		var saved domain.Document
		if err := json.Unmarshal(answer.Body.Bytes(), &saved); err != nil || saved.UpdatedBy == nil || saved.UpdatedBy.ID != f.data.Viewer.ID {
			t.Fatalf("%s: unexpected editor %+v: %v", label, saved.UpdatedBy, err)
		}
		var got []string
		for _, notice := range f.notices(t, strings.TrimPrefix(way.saves.path, "/api/documents/")) {
			if notice.Type == notificationDocumentChanges || notice.Type == notificationDocumentMention {
				if notice.Actor.ID != saved.UpdatedBy.ID || notice.Actor.App {
					t.Errorf("%s: notice actor %q, want editor %q", label, notice.Actor.ID, saved.UpdatedBy.ID)
				}
				got = append(got, notice.Type+" to "+names[notice.RecipientID])
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", label, got, want)
		}
		if way.name == "key" {
			if answer = way.saves.save(t.Context(), otherKey, `{"title":"Outside the key's teams"}`); answer.Code != http.StatusForbidden && answer.Code != http.StatusNotFound {
				t.Errorf("%s: key of another team: %d %s", label, answer.Code, answer.Body)
			}
		}
	}

	// Both readers can see both documents. Repeated subscription IDs keep
	// their subscriptions inline, with a different reader for each document.
	d := f.document(t, f.private)
	id := strings.TrimPrefix(d.path, "/api/documents/")
	other := strings.TrimPrefix(ways[0].saves.path, "/api/documents/")
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.subscribers", id, nil, func(data *domain.Bootstrap) error {
		data.Subscriptions = append(data.Subscriptions,
			domain.Subscription{ID: "repeated", ResourceType: "document", ResourceID: other, UserID: ids["quiet member"]},
			domain.Subscription{ID: "repeated", ResourceType: "document", ResourceID: id, UserID: ids["member"]})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	storedInline(t, f.initiativeLinkFixture, f.database.sqlDB(t), "subscriptions")
	check := f.expect(t, false)
	sign, _ := d.session(f.admin)
	if w := d.save(t.Context(), sign, `{"title":"Edited","icon":"Document"}`); w.Code != http.StatusOK {
		t.Fatalf("inline subscriptions: %d %s", w.Code, w.Body)
	}
	check("inline subscriptions")
	if got := f.notices(t, id); len(got) != 1 || got[0].Type != notificationDocumentChanges || got[0].RecipientID != ids["member"] {
		t.Errorf("expected one change notice for this document's subscriber, got %+v", got)
	}
}

// The actor query is the first read of the document snapshot. Make both
// changes after the copy comparison and before that query executes.
func TestDocumentSaveStampSnapshot(t *testing.T) {
	f := newDocumentNoticeFixture(t)
	client, reader := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Reader", "stamp-reader@example.test", "member", f.public)
	// A new member can have derived defaults and no preference row. Use
	// the first-settings writer before the peer edits that row.
	authRequest[domain.NotificationPreferences](t, client, http.MethodPatch, f.host.URL+"/api/notification-preferences", map[string]any{"emailFormat": "immediate"}, f.key, http.StatusOK)
	db := scaleDB{f.database.sqlDB(t), f.database.config.Driver}
	peer := f.peers.stores[1]
	change := func(edit func(*domain.Bootstrap)) {
		t.Helper()
		if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.save_inputs", "", nil, func(data *domain.Bootstrap) error {
			edit(data)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{"SQL", "copy", "settings"} {
		d := f.document(t, f.public)
		id := strings.TrimPrefix(d.path, "/api/documents/")
		sign, _ := d.session(f.admin)
		if err := peer.ReloadWorkspaceFromSQLForTesting(t.Context(), f.key); err != nil {
			t.Fatal(err)
		}
		inbox := func(enabled bool) {
			change(func(data *domain.Bootstrap) {
				if data.NotificationPreferences == nil {
					data.NotificationPreferences = map[string]domain.NotificationPreferences{}
				}
				prefs := defaultPreferences(reader.ID)
				prefs.Inbox.Enabled = enabled
				data.NotificationPreferences[reader.ID] = prefs
			})
			var raw []byte
			if err := db.QueryRow("SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='notificationPreferences' AND record_key=?", f.key, reader.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var stored domain.NotificationPreferences
			if err := json.Unmarshal(raw, &stored); err != nil || stored.UserID != reader.ID || stored.Inbox.Enabled != enabled {
				t.Fatalf("%s: stored inbox=%t, want %t, decode=%v", mode, stored.Inbox.Enabled, enabled, err)
			}
		}
		inbox(true)
		check := f.expect(t, mode == "settings")
		changed := false
		apply := func() {
			changed = true
			if mode == "settings" {
				change(func(data *domain.Bootstrap) {
					data.WorkspaceSettings.FeatureFlags = map[string]bool{"documents": false}
				})
				return
			}
			inbox(false)
			change(func(data *domain.Bootstrap) {
				i := slices.IndexFunc(data.Documents, func(doc domain.Document) bool { return doc.ID == id })
				if i < 0 {
					t.Fatal("missing document")
				}
				data.Documents[i].SubscriberIDs = []string{reader.ID}
			})
		}
		stamp := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "FROM workspace_states CROSS JOIN record_journal_mode") && strings.Contains(q, "record_journal_event_pending") && strings.Contains(q, "workspaceSettings") {
				stamp = true
			}
			if stamp && !changed && strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
				apply()
			}
		})
		body := `{"title":"Edited"}`
		if mode == "SQL" {
			apply()
			body = `{"title":"Edited","icon":"Document"}`
		}
		w := d.save(ctx, sign, body)
		check(mode)
		if !changed {
			t.Fatalf("%s: missed stamp", mode)
		}
		if mode == "settings" {
			if w.Code != http.StatusForbidden {
				t.Fatalf("switched off: %d %s", w.Code, w.Body)
			}
			break
		}
		var saved domain.Document
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.Title != "Edited" || !slices.Contains(saved.SubscriberIDs, reader.ID) {
			t.Fatalf("%s: %d %s", mode, w.Code, w.Body)
		}
		for _, n := range f.notices(t, id) {
			if n.RecipientID == reader.ID && n.Type == notificationDocumentChanges {
				t.Errorf("%s: notice to reader with inbox off", mode)
			}
		}
	}
}
