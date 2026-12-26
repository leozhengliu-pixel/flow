package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The first context lookup in sqlDatabase.BeginTx precedes the acquisition
// of any connection. Arm only after the native history preflight. Blocking a
// SQL observer instead would pin the writer connection on SQLite.
type commentCommitGate struct {
	context.Context
	probes  atomic.Int32
	waiting atomic.Bool
	ready   chan struct{}
	resume  chan struct{}
}

func (g *commentCommitGate) Value(key any) any {
	if g.probes.Load() == 1 && !g.waiting.Load() {
		var pcs [32]uintptr
		n := runtime.Callers(2, pcs[:])
		frames := runtime.CallersFrames(pcs[:n])
		began := false
		for {
			frame, more := frames.Next()
			if strings.HasSuffix(frame.Function, ".(*sqlDatabase).BeginTx") {
				began = true
			}
			if began && strings.HasSuffix(frame.File, "/bounded_discussion_write.go") && g.waiting.CompareAndSwap(false, true) {
				close(g.ready)
				select {
				case <-g.resume:
				case <-g.Done():
				}
				break
			}
			if !more {
				break
			}
		}
	}
	return g.Context.Value(key)
}

// A finishes the business callback first. B commits while A holds no SQL
// transaction. A must refresh its timestamp and merge the new group without
// losing an intervening delivery worker update or replaying the callback.
func TestIssueCommentCreationHTTPReversedCommits(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws, wid, actor, team := f.data.Workspace.URLKey, f.data.Workspace.ID, f.data.Viewer.ID, f.data.Teams[0].ID
	_, recipient := resourceAccessScaleJoin(t, f, "Subscriber", idgen.New("overlap-")+"@example.test", "member", team)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Overlapping native comments", "teamId": team}, ws, http.StatusCreated)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.discussion_subscribers", "", nil, func(data *domain.Bootstrap) error {
		target, err := issueByID(data, issue.ID)
		if err == nil {
			target.SubscriberIDs = []string{actor, recipient.ID}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	scope := store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "notificationPreferences", ID: recipient.ID}}}
	if err := repo.MutateWorkspaceScoped(t.Context(), ws, "notification_preferences.updated", recipient.ID, nil, scope, func(data *domain.Bootstrap) error {
		if data.NotificationPreferences == nil {
			data.NotificationPreferences = map[string]domain.NotificationPreferences{}
		}
		on := domain.NotificationChannelPreferences{Enabled: true, Categories: map[string]bool{"comments": true}}
		data.NotificationPreferences[recipient.ID] = domain.NotificationPreferences{UserID: recipient.ID, Inbox: on, Desktop: on, Email: on, EmailFormat: "digest", UpdatedAt: time.Now().UTC()}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer := openScaleServerTestStore(t, config)
	service := &server{store: peer, uploadPath: t.TempDir()}
	host := httptest.NewServer(newTestHandler(t, service))
	t.Cleanup(host.Close)
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	db := &scaleDatabase{config: config}
	t.Cleanup(func() {
		if db.reader != nil {
			_ = db.reader.Close()
		}
	})
	read := func() commentAuthorityState {
		return readCommentAuthorityState(t, db, ws, wid, issue.ID)
	}
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	before := read()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	gate := &commentCommitGate{Context: ctx, ready: make(chan struct{}), resume: make(chan struct{})}
	observed := store.WithSQLStatementObserver(gate, func(q string) {
		if strings.Contains(q, "kind='notification' AND resource_id=? ORDER BY id LIMIT 65") {
			if config.Driver == "postgres" && strings.Contains(q, "FOR UPDATE") && !strings.HasSuffix(q, `ORDER BY id COLLATE "C" FOR UPDATE OF workspace_content_records`) {
				t.Errorf("unexpected notification lock %s", q)
			}
			gate.probes.Add(1)
		}
	})
	path := "/api/issue-records/" + issue.ID + "/comments"
	request := httptest.NewRequestWithContext(observed, http.MethodPost, path, strings.NewReader(`{"body":"First callback"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Workspace-Key", ws)
	for _, cookie := range f.admin.Jar.Cookies(origin) {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	holds := commentAuthorityDiscussionHolds()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.host.Config.Handler.ServeHTTP(response, request)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("first request did not finish after cancellation")
		}
	}()
	select {
	case <-gate.ready:
	case <-done:
		t.Fatalf("first request missed commit boundary, status=%d probes=%d", response.Code, gate.probes.Load())
	case <-ctx.Done():
		t.Fatal("first request did not reach commit boundary")
	}
	b := authRequest[domain.Comment](t, f.admin, http.MethodPost, host.URL+path,
		map[string]string{"body": "First commit"}, ws, http.StatusCreated)
	check := func(old, state commentAuthorityState, saved domain.Comment, prior domain.Notification, count int) domain.Notification {
		t.Helper()
		var comment domain.Comment
		if saved.ID == "" || saved.CreatedAt.IsZero() || json.Unmarshal([]byte(state.comments[saved.ID]), &comment) != nil ||
			!comment.CreatedAt.Equal(saved.CreatedAt) {
			t.Fatal("response and committed comment disagree on creation time")
		}
		var item domain.Notification
		for key, raw := range state.notices {
			var n domain.Notification
			if err := json.Unmarshal([]byte(raw), &n); err != nil {
				t.Fatal(err)
			}
			if n.RecipientID != recipient.ID || n.CommentID != saved.ID {
				continue
			}
			if item.ID != "" || n.ID == "" || key != issue.ID+"\x00"+n.ID || n.SourceID != saved.ID ||
				n.OccurrenceCount != count || !n.UpdatedAt.Equal(saved.CreatedAt) || n.ReadAt != nil {
				t.Fatal("duplicate, stale or misrouted notification")
			}
			if count == 1 && !n.CreatedAt.Equal(saved.CreatedAt) || count == 2 && (n.ID != prior.ID || !n.CreatedAt.Equal(prior.CreatedAt)) {
				t.Fatal("notification group or creation time changed across commits")
			}
			var event domain.ActivityEvent
			if json.Unmarshal([]byte(state.activities[n.ActivityID]), &event) != nil || event.Metadata["commentId"] != saved.ID ||
				!event.CreatedAt.Equal(saved.CreatedAt) {
				t.Fatal("activity and committed comment disagree")
			}
			item = n
			delete(old.notices, key)
			delete(state.notices, key)
		}
		if item.ID == "" {
			t.Fatal("missing notification")
		}
		for _, channel := range []string{"desktop", "email"} {
			key := "\x00delivery_" + item.ID + "_" + channel
			var d domain.NotificationDelivery
			if json.Unmarshal([]byte(state.deliveries[key]), &d) != nil || d.NotificationID != item.ID || d.RecipientID != recipient.ID ||
				d.Channel != channel || !d.CreatedAt.Equal(item.CreatedAt) || !d.UpdatedAt.Equal(saved.CreatedAt) {
				t.Fatalf("invalid %s delivery identity or timestamp", channel)
			}
			if channel == "desktop" && (d.Status != "pending" || d.Attempts != 2*(count-1)) ||
				channel == "email" && (d.Status != "digest" || d.NextAttemptAt == nil || !d.NextAttemptAt.Equal(saved.CreatedAt.Add(time.Hour))) {
				t.Fatal("lost worker progress or incorrect digest deadline")
			}
			delete(old.deliveries, key)
			delete(state.deliveries, key)
		}
		checkCommentAuthorityDelta(t, old, state, actor, saved, 1)
		return item
	}
	first := check(before, read(), b, domain.Notification{}, 1)
	if err := peer.MutateNotificationDelivery(ctx, ws, "delivery_"+first.ID+"_desktop", func(d *domain.NotificationDelivery) error {
		d.Status, d.Attempts = "sent", 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	middle := read()
	close(gate.resume)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("first request did not commit")
	}
	var a domain.Comment
	if response.Code != http.StatusCreated || json.Unmarshal(response.Body.Bytes(), &a) != nil ||
		a.Body != "First callback" || b.Body != "First commit" || a.ID == b.ID || a.CreatedAt.Before(b.CreatedAt) {
		t.Fatalf("reordered responses do not follow commit order, status=%d", response.Code)
	}
	check(middle, read(), a, first, 2)
	if delta := commentAuthorityDiscussionHolds() - holds; delta != 0 || gate.probes.Load() != 2 {
		t.Fatalf("unexpected discussion lock or replay: holds=%d probes=%d", delta, gate.probes.Load())
	}
}
