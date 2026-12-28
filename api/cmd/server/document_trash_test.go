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
)

func TestDocumentTrashStatements(t *testing.T) {
	directoryCosts(t, false, func(t *testing.T, n int, c directoryCounts) {
		if c.statements["recipients"] != (n+99)/100 || c.rows["recipients"] != n {
			t.Errorf("subscriber reads: %d statements and %d rows for %d people", c.statements["recipients"], c.rows["recipients"], n)
		}
	})
	// Missing subscribers still count toward both bounds. A large individual
	// key takes the original point path.
	f := seedReferenceLists(t, 2, 1, 3)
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
	f := seedReferenceWorkspace(t, 4, 2, 8, func(d *domain.Bootstrap, _ domain.User, _ []string) {
		d.Teams = append(d.Teams, domain.Team{ID: private, Name: "Private", Key: "PRI", Private: true}, domain.Team{ID: archived, Name: "Archived", Key: "ARC"})
		d.TeamSettings[private] = domain.TeamSettings{TeamID: private, Access: "private"}
		d.TeamSettings[archived] = domain.TeamSettings{TeamID: archived, Access: "public"}
	})
	repo, ws := f.repository, f.data.Workspace
	ctx := store.ContextWithActor(t.Context(), f.data.Viewer)
	app, err := repo.InstallApplication(ctx, ws.URLKey, domain.ApplicationInstallation{
		ClientID: idgen.New("trash-client-"), Name: "Directory app", InstalledBy: f.data.Viewer.ID, Active: true, AllPublicTeams: true, Scopes: []string{"read"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{ws.URLKey, app.UserID})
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
	if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("metadata: %v", err)
	}
	if err := repo.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	outputs, closeOutputs := beginMetadataOutputReads(t.Context())
	defer closeOutputs()
	probe := append(slices.Clone(ids), strings.ToUpper(member), member+" ", member+"\x00")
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
	var events int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='document.deleted'", ws.ID, doc).Scan(&events); err != nil || events != 1 {
		t.Fatalf("delete events %d: %v", events, err)
	}
	var raw []byte
	if err := f.db.QueryRow("SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='trash'", ws.URLKey).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var entry domain.TrashEntry
	if json.Unmarshal(raw, &entry) != nil || entry.ResourceID != doc || !reflect.DeepEqual(entry.Payload, payload) {
		t.Fatal("trash payload or revision history changed")
	}
	var actual []string
	for _, notice := range reader.notices(t, doc) {
		if notice.Type != notificationDocumentDeleted || notice.Actor.ID != f.viewer.ID || notice.OccurrenceCount != 1 {
			t.Fatal("unexpected deletion notice")
		}
		actual = append(actual, notice.RecipientID)
	}
	slices.Sort(actual)
	slices.Sort(recipients)
	if !slices.Equal(actual, recipients) {
		t.Fatalf("recipients %v want %v", actual, recipients)
	}
}
