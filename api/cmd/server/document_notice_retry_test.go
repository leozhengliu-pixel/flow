package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The first subscriber already has an unread notice outside the quiet period.
// The edit should coalesce it and create notices for the remaining subscribers.
type noticeSaveFixture struct {
	initiativeLinkFixture
	reader   scaleDatabase
	notice   domain.Notification
	delivery domain.NotificationDelivery
}

func newNoticeSaveFixture(t *testing.T, count int, change func(*domain.NotificationDelivery)) *noticeSaveFixture {
	t.Helper()
	f := newInitiativeLinkFixture(t)
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]any{"title": "Plan", "content": "Initial"}, f.key, http.StatusCreated)
	f.repository.SeedAgentBudgetMembersForTesting(t, f.key, f.data.Workspace.ID, count)
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s-member%d", f.key, i)
	}
	at := time.Now().UTC().Add(-time.Hour)
	n := domain.Notification{ID: doc.ID + "-before", SourceID: doc.ID, SourceType: "document", RecipientID: ids[0],
		Type: notificationDocumentChanges, GroupKey: ids[0] + ":document:" + doc.ID + ":" + notificationDocumentChanges,
		Actor: f.data.Viewer, OccurrenceCount: 1, CreatedAt: at, UpdatedAt: at}
	d := domain.NotificationDelivery{ID: "delivery_" + n.ID + "_desktop", NotificationID: n.ID, RecipientID: ids[0], Channel: "desktop", Status: "delivered", CreatedAt: at, UpdatedAt: at}
	if change != nil {
		change(&d)
	}
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.subscribers", doc.ID, nil, func(data *domain.Bootstrap) error {
		document, err := documentByID(data, doc.ID)
		if err != nil {
			return err
		}
		document.SubscriberIDs = ids
		document.Permissions = append(document.Permissions, domain.DocumentPermission{SubjectType: "workspace", SubjectID: f.data.Workspace.ID, Role: "viewer"})
		data.Notifications = append(data.Notifications, n)
		data.NotificationDeliveries = append(data.NotificationDeliveries, d)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	prepareDocumentSample(t, f)
	fixture := &noticeSaveFixture{initiativeLinkFixture: f, notice: n, delivery: d, reader: scaleDatabase{config: platformDatabaseFixtureScaleDatabaseConfig(t), repo: f.repository}}
	db := fixture.reader.sqlDB(t)
	t.Cleanup(func() { _ = db.Close() })
	return fixture
}

func (f *noticeSaveFixture) save(t *testing.T, observe func(string)) int {
	t.Helper()
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithSQLStatementObserver(t.Context(), observe)
	r := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/documents/"+f.notice.SourceID, strings.NewReader(`{"content":"Edited"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Workspace-Key", f.key)
	for _, cookie := range f.admin.Jar.Cookies(origin) {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	return w.Code
}

const noticeAttempt = "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1"
const noticeEpochRead = "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs"
const noticePageRead = "SELECT id,data,record_version FROM workspace_content_records"

func TestDocumentNoticeMemberRemoval(t *testing.T) {
	if platformDatabaseFixtureScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires concurrent row writers")
	}
	f := newNoticeSaveFixture(t, 200, nil)
	// Erasure now owns the content rows before changing membership.
	// Finish it when the first edit checks its prepared epoch.
	paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	erase := store.WithSQLStatementObserver(ctx, func(query string) {
		if strings.HasPrefix(query, "DELETE FROM scim_group_memberships WHERE workspace_id=") {
			close(paused)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	})
	go func() { done <- f.repository.ErasePersonFromWorkspace(erase, f.key, f.notice.RecipientID) }()
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("removal ended before pause: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var attempts, epochs, pages, early, final atomic.Int32
	var removalErr error
	code := f.save(t, func(query string) {
		switch {
		case strings.HasPrefix(query, noticeAttempt):
			attempts.Add(1)
		case attempts.Load() > epochs.Load() && strings.HasPrefix(query, noticeEpochRead):
			if epochs.Add(1) == 1 {
				release()
				select {
				case removalErr = <-done:
				case <-ctx.Done():
					removalErr = ctx.Err()
				}
			}
		case pages.Load() > 0 && strings.HasPrefix(query, "SELECT epoch,(SELECT generation"):
			final.Add(1)
		case strings.HasPrefix(query, noticePageRead):
			pages.Add(1)
			if epochs.Load() != 2 {
				early.Add(1)
			}
		}
	})
	release()
	if epochs.Load() == 0 {
		removalErr = <-done
	}
	if removalErr != nil {
		t.Fatalf("removal: %v", removalErr)
	}
	if attempts.Load() != 2 || final.Load() != 1 {
		t.Fatalf("commit attempts=%d final checks=%d", attempts.Load(), final.Load())
	}
	if code != http.StatusOK || epochs.Load() != 2 || pages.Load() == 0 || early.Load() != 0 {
		t.Fatalf("save HTTP %d, epoch checks %d, pages %d before epoch %d", code, epochs.Load(), pages.Load(), early.Load())
	}
	rows := f.reader.query(t, `SELECT owner_id FROM workspace_content_records WHERE kind='notification' AND resource_id=?`, f.notice.SourceID)
	defer rows.Close()
	owners := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		if owners[id] || id == f.notice.RecipientID {
			t.Fatal("unexpected recipient")
		}
		owners[id] = true
	}
	if err := rows.Err(); err != nil || len(owners) != 199 {
		t.Fatalf("remaining recipients=%d err=%v", len(owners), err)
	}
}

func TestDocumentNoticeParentRetry(t *testing.T) { checkNoticeDeliveryRetry(t, false) }

func TestDocumentNoticeInsertRetry(t *testing.T) {
	if platformDatabaseFixtureScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires a second writer during the insert")
	}
	checkNoticeDeliveryRetry(t, true)
}

func checkNoticeDeliveryRetry(t *testing.T, concurrent bool) {
	t.Helper()
	f := newNoticeSaveFixture(t, 8, func(d *domain.NotificationDelivery) {
		d.NotificationID = "other"
		if concurrent {
			d.ID += "-seed"
		}
	})
	id := "delivery_" + f.notice.ID + "_desktop"
	// Each bounded scalar lookup measures its row before fetching a
	// versioned payload. Only the old notice and desktop delivery exist.
	length := "OCTET_LENGTH(data)"
	if f.reader.config.Driver == "sqlite" {
		length = "LENGTH(CAST(data AS BLOB))"
	}
	const where = " FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?"
	var attempts, scalar, payloads, strict atomic.Int32
	code := f.save(t, func(query string) {
		switch {
		case strings.HasPrefix(query, noticeAttempt):
			attempts.Add(1)
		case query == "SELECT "+length+where:
			if attempts.Load() == 2 {
				scalar.Add(1)
			}
		case query == "SELECT CASE WHEN "+length+"<=? THEN data ELSE NULL END,"+length+",record_version"+where:
			if attempts.Load() == 2 {
				payloads.Add(1)
			}
		case strings.HasPrefix(query, "INSERT INTO workspace_content_records(") && !strings.Contains(query, "ON CONFLICT"):
			if strict.Add(1) == 1 && concurrent {
				// Insert the same delivery key on another connection after the page read.
				if err := f.repository.MutateNotificationDelivery(t.Context(), f.key, f.delivery.ID, func(d *domain.NotificationDelivery) error {
					d.ID = id
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	var wantInserts int32
	if concurrent {
		wantInserts = 1
	}
	// The second attempt reads each of eight notices and both deliveries by key.
	if code != http.StatusOK || attempts.Load() != 2 || scalar.Load() != 24 || payloads.Load() != 2 || strict.Load() != wantInserts {
		t.Fatalf("save HTTP %d, attempts=%d scalar reads=%d payloads=%d strict inserts=%d", code, attempts.Load(), scalar.Load(), payloads.Load(), strict.Load())
	}
	rows := f.reader.query(t, `SELECT n.data,d.data,d.owner_id,d.parent_id,d.status FROM workspace_content_records n
 JOIN workspace_content_records d ON d.workspace_key=n.workspace_key AND d.parent_id=n.id AND d.kind='delivery'
 WHERE n.kind='notification' AND n.id=?`, f.notice.ID)
	defer rows.Close()
	found := false
	for rows.Next() {
		var raw, delivery []byte
		var owner, parent, status string
		if err := rows.Scan(&raw, &delivery, &owner, &parent, &status); err != nil {
			t.Fatal(err)
		}
		var n domain.Notification
		var d domain.NotificationDelivery
		if err := json.Unmarshal(raw, &n); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(delivery, &d); err != nil {
			t.Fatal(err)
		}
		if d.ID != id {
			continue
		}
		want := domain.NotificationDelivery{ID: id, NotificationID: f.notice.ID, RecipientID: f.notice.RecipientID, Channel: "desktop", Status: "pending", CreatedAt: n.UpdatedAt, UpdatedAt: n.UpdatedAt}
		if found || n.OccurrenceCount != 2 || d != want || owner != want.RecipientID || parent != want.NotificationID || status != want.Status {
			t.Fatal("expected one coalesced notice and its replacement desktop delivery")
		}
		found = true
	}
	if err := rows.Err(); err != nil || !found {
		t.Fatalf("desktop delivery found=%t err=%v", found, err)
	}
}
