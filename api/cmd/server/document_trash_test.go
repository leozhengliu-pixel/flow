package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestDocumentTrashStatements(t *testing.T) {
	directoryCosts(t, false, func(t *testing.T, n int, c directoryCounts) {
		if c.statements["recipients"] != (n+99)/100 || c.rows["recipients"] != n {
			t.Errorf("subscriber reads: %d statements and %d rows for %d people", c.statements["recipients"], c.rows["recipients"], n)
		}
	})
	const doc = "trash-suspended"
	var suspended string
	f := seedReferenceRows(t, 2, 1, 4, referenceSeedOptions{seedWorkspace: func(d *domain.Bootstrap, viewer domain.User, _ []string) {
		directoryTeams(d, 51)
		suspended = d.Workspace.URLKey + "-member0"
		at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		d.Documents = append(d.Documents, domain.Document{ID: doc, SlugID: doc, Title: doc, Creator: viewer, Version: 1,
			CreatedAt: at, UpdatedAt: at, SubscriberIDs: []string{suspended, d.Workspace.URLKey + "-member1"}})
	}})
	// Missing subscribers still count toward both bounds. A large individual
	// key takes the original point path.
	ids := []string{strings.Repeat("a", 8193), strings.Repeat("b", 8192), strings.Repeat("c", 16385)}
	var reads int
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if directorySQLGroup(q, args) == "recipients" {
			reads++
		}
	})
	if _, err := f.service.documentTrashRecipients(ctx, f.data.Workspace.ID, f.viewer.ID, ids); err != nil || reads != 3 {
		t.Fatalf("key byte boundary: %d reads: %v", reads, err)
	}

	ws := f.data.Workspace
	links := scaleInserter{t: t, db: f.db, prefix: `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin)`, columns: 6}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	for i := 1; i <= 50; i++ {
		links.add(ws.ID, fmt.Sprintf("directory-%03d", i), suspended, "member", stamp, domain.TeamMemberOriginInvitation)
	}
	links.flush()
	prepareTrashMetadata(t, f)
	if err := f.repository.SuspendMember(store.ContextWithActor(t.Context(), f.data.Viewer), ws.ID, suspended); err != nil {
		t.Fatal(err)
	}
	var grants int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM team_memberships WHERE workspace_id=? AND user_id=?", ws.ID, suspended).Scan(&grants); err != nil || grants != 50 {
		t.Fatalf("suspended subscriber has %d grants: %v", grants, err)
	}
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(context.Background())
	w, c, _, _, _ := directoryMeasure(t, rec, f, f.request(t, http.MethodDelete, "/api/documents/"+doc, nil), true)
	if w.Code != 204 || c.statements["recipients"] != 1 || c.rows["recipients"] != 1 {
		t.Fatalf("one active and one suspended subscriber: HTTP %d, %d reads, %d rows", w.Code, c.statements["recipients"], c.rows["recipients"])
	}
}

func prepareTrashMetadata(t *testing.T, f referenceFixture) {
	t.Helper()
	if report, err := f.repository.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("metadata: %v", err)
	}
	if err := f.repository.RefreshInstalledMetadataSource(t.Context(), f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
}

// Resolve one subscriber at a time, including a non-nil empty grant list.
func individualTrashRecipients(ctx context.Context, repo *store.SQLiteStore, ws, actor string, ids []string) (memberDirectory, error) {
	d := memberDirectory{loaded: true, activeOnly: true, users: map[string]domain.User{}, roles: map[string]string{}, teams: map[string][]string{}}
	for _, id := range ids {
		if _, seen := d.roles[id]; seen || id == "" || id == actor {
			continue
		}
		one, err := (&server{store: repo}).documentTrashRecipients(ctx, ws, actor, []string{id})
		if err != nil {
			return memberDirectory{}, err
		}
		d.roles[id] = one.roles[id]
		if user, ok := one.users[id]; ok {
			d.users[id], d.teams[id] = user, one.teams[id]
		}
	}
	return d, nil
}

func TestDocumentTrashDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	const private, archived, doc = "trash-private", "trash-archived", "trash-subscribed"
	f := seedReferenceRows(t, 4, 2, 8, referenceSeedOptions{seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
		d.Teams = append(d.Teams, domain.Team{ID: private, Name: "Private", Key: "PRI", Private: true}, domain.Team{ID: archived, Name: "Archived", Key: "ARC"})
		d.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		d.TeamSettings[archived] = domain.TeamSettings{TeamID: archived, Access: "public"}
	}})
	repo, ws := f.repository, f.data.Workspace
	ctx := store.ContextWithActor(t.Context(), f.data.Viewer)
	app := installTrashApp(t, f, ctx)
	var people []string
	for _, id := range f.people {
		if id != f.viewer.ID && id != f.data.Viewer.ID {
			people = append(people, id)
		}
	}
	member, guest, archivedOnly, suspended, outsider := people[0], people[1], people[2], people[3], people[4]
	for _, pair := range [][2]string{{private, member}, {archived, member}, {archived, archivedOnly}, {private, suspended}, {f.data.Teams[0].ID, guest}} {
		if err := repo.SetTeamMembership(ctx, ws.ID, pair[0], pair[1], "member", true); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.UpdateMemberRole(ctx, ws.ID, guest, "guest"); err != nil {
		t.Fatal(err)
	}
	if err := repo.SuspendMember(ctx, ws.ID, suspended); err != nil {
		t.Fatal(err)
	}
	ids := []string{member, guest, archivedOnly, suspended, outsider, app.UserID, "missing", "", member, f.viewer.ID}
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.trash", "", nil, func(d *domain.Bootstrap) error {
		for i := range d.Teams {
			if d.Teams[i].ID == archived {
				d.Teams[i].ArchivedAt = &at
			}
		}
		item := domain.Document{ID: doc, SlugID: doc, Title: doc, Creator: f.viewer, CreatedAt: at, UpdatedAt: at, Version: 3, Restricted: true, SubscriberIDs: ids,
			Revisions: []domain.DocumentRevision{{ID: "prior", DocumentID: doc, Title: "Before", Author: f.viewer, CreatedAt: at}}}
		for i, grant := range [][2]string{{"team", private}, {"team", archived}, {"user", guest}, {"user", app.UserID}, {"user", suspended}} {
			item.Permissions = append(item.Permissions, domain.DocumentPermission{ID: fmt.Sprint(i), DocumentID: doc, SubjectType: grant[0], SubjectID: grant[1], Role: "viewer", CreatedAt: at, UpdatedAt: at})
		}
		d.Documents = append(d.Documents, item)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	prepareTrashMetadata(t, f)
	outputs, closeOutputs := beginMetadataOutputReads(t.Context())
	defer closeOutputs()
	probe := append(slices.Clone(ids), strings.ToUpper(member), member+" ", member+"\x00", strings.ToUpper(app.UserID))
	want, err := individualTrashRecipients(outputs, repo, ws.ID, f.viewer.ID, probe)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.service.documentTrashRecipients(outputs, ws.ID, f.viewer.ID, probe)
	if err != nil || !reflect.DeepEqual(got, want) || !got.users[app.UserID].App || got.roles[guest] != "guest" || got.roles[suspended] != "" || len(got.teams[member]) != 2 {
		t.Fatalf("live users, roles or grants differ: %v", err)
	}
	cancelled, cancel := context.WithCancel(outputs)
	cancel()
	_, oldErr := individualTrashRecipients(cancelled, repo, ws.ID, f.viewer.ID, ids)
	if _, err := f.service.documentTrashRecipients(cancelled, ws.ID, f.viewer.ID, ids); !errors.Is(err, context.Canceled) || !errors.Is(oldErr, context.Canceled) {
		t.Fatalf("cancellation: %v vs %v", err, oldErr)
	}

	// Run the original preparation and delete callback in the same writer.
	// Roll back the successful control so the real request sees its preimage.
	reader := documentNoticeFixture{database: &scaleDatabase{config: store.DatabaseConfig{Driver: f.db.driver}, reader: f.db.DB}}
	reader.key = ws.URLKey
	snapshot := func() any {
		return []any{f.directoryState(t), reader.notices(t, doc), storedContent[domain.NotificationDelivery](t, reader, "delivery")}
	}
	before := snapshot()
	rollback := errors.New("rollback control")
	var payload json.RawMessage
	var recipients []string
	for _, actor := range []domain.User{want.users[outsider], f.viewer} {
		r := policyDifferentialFixture{scalePlatformFixture: f.scalePlatformFixture}.literalRequest(actor, nil, nil)
		r.Method, r.URL.Path = http.MethodDelete, "/api/documents/"+doc
		r.SetPathValue("id", doc)
		write, finish := beginMetadataOutputReads(r.Context())
		var d memberDirectory
		prepare := func(ctx context.Context, workspace string, subscribers []string) (err error) {
			d, err = individualTrashRecipients(ctx, repo, workspace, actor.ID, subscribers)
			return err
		}
		err := repo.DeletePortfolioDocument(write, ws.URLKey, doc, prepare, func(data *domain.Bootstrap, id string) error {
			var workspace, removed string
			if err := f.service.documentDeleteCallback(write, id, d, &workspace, &removed)(data); err != nil {
				return err
			}
			payload = slices.Clone(data.Trash[0].Payload)
			for _, notice := range data.Notifications {
				if notice.SourceID == doc {
					recipients = append(recipients, notice.RecipientID)
				}
			}
			return rollback
		})
		finish()
		if actor.ID == outsider {
			if !errors.Is(err, store.ErrAuthForbidden) {
				t.Fatalf("control refusal: %v", err)
			}
			old, current := httptest.NewRecorder(), httptest.NewRecorder()
			respondMutation(old, err, 204, nil)
			f.service.deletePortfolioDocument(current, r)
			if current.Code != 403 || current.Code != old.Code || current.Body.String() != old.Body.String() {
				t.Fatalf("refusal HTTP %d", current.Code)
			}
		} else if !errors.Is(err, rollback) {
			t.Fatalf("control delete: %v", err)
		}
		if !reflect.DeepEqual(before, snapshot()) {
			t.Fatal("refusal or rollback changed rows or events")
		}
	}
	if !slices.Equal(recipients, []string{member, guest}) {
		t.Fatalf("control recipients %v", recipients)
	}
	key := store.RecordKey{Kind: "documents", ID: doc}
	version, deleted, err := repo.RecordVersion(ctx, ws.URLKey, key)
	if err != nil || deleted {
		t.Fatalf("preimage version %s: %v", version, err)
	}
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, f.request(t, http.MethodDelete, "/api/documents/"+doc, nil))
	if w.Code != 204 || w.Body.Len() != 0 {
		t.Fatalf("delete HTTP %d", w.Code)
	}
	if after, deleted, err := repo.RecordVersion(ctx, ws.URLKey, key); err != nil || !deleted || after == version {
		t.Fatalf("tombstone %s: %v", after, err)
	}
	var id string
	if err := f.db.QueryRow("SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='trash'", ws.URLKey).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// A revision with the current body stores a reference to it. Read the
	// committed row with that reference expanded, as in the delete callback.
	saved, err := repo.HydrateWorkspaceMetadata(ctx, ws.URLKey, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "trash", ID: id}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Data.Trash) != 1 || saved.Data.Trash[0].ID != id || saved.Data.Trash[0].ResourceID != doc || !reflect.DeepEqual(saved.Data.Trash[0].Payload, payload) {
		t.Fatal("trash payload or revision history changed")
	}
	checkTrashCommit(t, f, doc, recipients)
}

func installTrashApp(t *testing.T, f referenceFixture, ctx context.Context) domain.ApplicationInstallation {
	t.Helper()
	app, err := f.repository.InstallApplication(ctx, f.data.Workspace.URLKey, domain.ApplicationInstallation{
		ClientID: idgen.New("trash-client-"), Name: "Directory app", InstalledBy: f.data.Viewer.ID, Active: true, AllPublicTeams: true, Scopes: []string{"read"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{f.data.Workspace.URLKey, app.UserID})
	return app
}

func checkTrashCommit(t *testing.T, f referenceFixture, doc string, recipients []string) {
	t.Helper()
	ws := f.data.Workspace
	var events int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='document.deleted'", ws.ID, doc).Scan(&events); err != nil || events != 1 {
		t.Fatalf("delete events %d: %v", events, err)
	}
	reader := documentNoticeFixture{database: &scaleDatabase{config: f.config, reader: f.db.DB}}
	reader.key = ws.URLKey
	// The ID contains a monotonic creation stamp before the recipient.
	notices := reader.notices(t, doc)
	slices.SortFunc(notices, func(a, b domain.Notification) int { return strings.Compare(a.ID, b.ID) })
	var actual []string
	var expected domain.Bootstrap
	for _, notice := range notices {
		if notice.Type != notificationDocumentDeleted || notice.Actor.ID != f.viewer.ID || notice.OccurrenceCount != 1 {
			t.Fatal("unexpected deletion notice")
		}
		actual = append(actual, notice.RecipientID)
		enqueueNotificationDeliveries(&expected, notice, defaultPreferences(notice.RecipientID))
	}
	if !slices.Equal(actual, recipients) {
		t.Fatalf("recipients %v want %v", actual, recipients)
	}
	deliveries := slices.DeleteFunc(storedContent[domain.NotificationDelivery](t, reader, "delivery"), func(d domain.NotificationDelivery) bool {
		return !strings.HasPrefix(d.NotificationID, "notification_"+notificationDocumentDeleted+"_")
	})
	byID := func(a, b domain.NotificationDelivery) int { return strings.Compare(a.ID, b.ID) }
	slices.SortFunc(deliveries, byID)
	slices.SortFunc(expected.NotificationDeliveries, byID)
	if len(deliveries) != 2*len(recipients) || !reflect.DeepEqual(deliveries, expected.NotificationDeliveries) {
		t.Fatalf("unexpected deletion deliveries: got %+v want %+v", deliveries, expected.NotificationDeliveries)
	}
}

func TestDocumentTrashPeerChanges(t *testing.T) {
	useProductionAggregateLookups(t)
	for _, change := range []string{"application", "team"} {
		t.Run(change, func(t *testing.T) {
			const team, doc = "trash-peers", "trash-peer-document"
			people := 4
			if change == "team" {
				people = 104
			}
			f := seedReferenceRows(t, 2, 1, people, referenceSeedOptions{seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
				d.Teams = append(d.Teams, domain.Team{ID: team, Name: "Private", Key: "PRI", Private: true})
				d.TeamSettings[team] = domain.TeamSettings{TeamID: team, Access: "private"}
			}})
			repo, ws := f.repository, f.data.Workspace
			admin := store.ContextWithActor(t.Context(), f.data.Viewer)
			member := func(i int) string { return fmt.Sprintf("%s-member%d", ws.URLKey, i) }
			want := []string{member(1), member(0)}
			var first, second domain.ApplicationInstallation
			var ids []string
			if change == "application" {
				first, second = installTrashApp(t, f, admin), installTrashApp(t, f, admin)
				ids = []string{first.UserID, want[0], second.UserID, want[1], want[0]}
			} else {
				if err := repo.SetTeamMembership(admin, ws.ID, team, member(2), "member", true); err != nil {
					t.Fatal(err)
				}
				ids = []string{member(2), want[0]}
				for i := 3; i <= 101; i++ {
					ids = append(ids, member(i))
				}
				ids = append(ids, want[1])
			}
			at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
			if err := repo.MutateWorkspace(workspaceFixtureContext(admin), ws.URLKey, "test.trash", "", nil, func(d *domain.Bootstrap) error {
				item := domain.Document{ID: doc, SlugID: doc, Title: doc, Creator: f.viewer, Version: 1, Restricted: true, CreatedAt: at, UpdatedAt: at, SubscriberIDs: ids}
				for i, grant := range [][2]string{{"user", want[0]}, {"user", want[1]}, {"team", team}} {
					item.Permissions = append(item.Permissions, domain.DocumentPermission{ID: fmt.Sprint(i), DocumentID: doc, SubjectType: grant[0], SubjectID: grant[1], Role: "viewer", CreatedAt: at, UpdatedAt: at})
				}
				d.Documents = append(d.Documents, item)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			prepareTrashMetadata(t, f)
			peer := openScaleServerTestStore(t, f.config)
			var changed, firstPage, checkedSecond, groupedPeople bool
			var peerErr error
			// The observer runs synchronously before the SQL statement starts.
			pause := func(q string, args []any) {
				if change == "application" {
					if directorySQLGroup(q, args) == "recipients" {
						if len(args) == 3 && args[0] == want[0] && args[1] == want[1] {
							groupedPeople = true
						}
						if changed && len(args) == 2 && args[1] == second.UserID {
							checkedSecond = true
						}
					}
					if !changed && strings.Contains(q, "FROM application_installations WHERE user_id=?") && len(args) == 2 && args[1] == first.UserID {
						changed = true
						_, peerErr = peer.UninstallApplication(admin, ws.URLKey, second.ID)
					}
				} else if !changed && directorySQLGroup(q, args) == "recipients" {
					if len(args) == 101 && args[0] == member(2) {
						firstPage = true
					}
					if firstPage && len(args) == 3 && args[1] == want[1] {
						changed = true
						peerErr = peer.SetTeamMembership(admin, ws.ID, team, member(2), "member", false)
					}
				}
			}
			r := policyDifferentialFixture{scalePlatformFixture: f.scalePlatformFixture}.literalRequest(f.viewer, nil, nil)
			write, finish := beginMetadataOutputReads(r.Context())
			defer finish()
			var directory memberDirectory
			var attempts int
			prepare := func(ctx context.Context, workspace string, subscribers []string) (err error) {
				attempts++
				directory, err = f.service.documentTrashRecipients(store.WithSQLStatementArgsObserverForTesting(ctx, pause), workspace, f.viewer.ID, subscribers)
				if err == nil && attempts == 1 && change == "application" {
					if !changed || !checkedSecond || !groupedPeople || !directory.users[first.UserID].App || directory.roles[second.UserID] != "" {
						t.Errorf("first lookup: uninstall=%t second membership=%t grouped people=%t", changed, checkedSecond, groupedPeople)
					}
				}
				if err == nil && attempts == 1 && change == "team" && !slices.Contains(directory.teams[member(2)], team) {
					t.Error("first page did not see the original grant")
				}
				return err
			}
			// SQLite reserves its only writer before preparing subscribers.
			// Interleave the peer with the same reader just before the write.
			if f.db.driver == "sqlite" {
				if err := prepare(write, ws.ID, ids); err != nil {
					t.Fatal(err)
				}
			}
			var order []string
			err := repo.DeletePortfolioDocument(write, ws.URLKey, doc, prepare, func(data *domain.Bootstrap, id string) error {
				var workspace, removed string
				if err := f.service.documentDeleteCallback(write, id, directory, &workspace, &removed)(data); err != nil {
					return err
				}
				order = nil
				for _, delivery := range data.NotificationDeliveries {
					order = append(order, delivery.RecipientID+"/"+delivery.Channel)
				}
				return nil
			})
			if err != nil || peerErr != nil || !changed || change == "application" && !checkedSecond || change == "team" && attempts < 2 {
				t.Fatalf("delete: %v, peer: %v, changed=%t checkedSecond=%t attempts=%d", err, peerErr, changed, checkedSecond, attempts)
			}
			control, err := individualTrashRecipients(write, repo, ws.ID, f.viewer.ID, ids)
			if err != nil || !reflect.DeepEqual(directory, control) {
				t.Fatalf("committed recipients differ from individual reads: %v", err)
			}
			if !slices.Equal(order, []string{want[0] + "/email", want[0] + "/desktop", want[1] + "/email", want[1] + "/desktop"}) {
				t.Fatalf("delivery order %v", order)
			}
			checkTrashCommit(t, f, doc, want)
		})
	}
}
