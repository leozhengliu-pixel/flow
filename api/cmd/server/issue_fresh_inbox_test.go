package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestIssueFreshInboxStatements(t *testing.T) {
	sizes := []discussionSize{{recipients: 5}, {recipients: 50}, {recipients: 800}}
	for i := range sizes {
		sizes[i].status, sizes[i].fresh = true, true
	}
	f, db := discussionFixture(t, sizes, false)
	limit := 200
	if db.driver == "sqlite" {
		limit = 90
	}
	var signals []string
	var mu sync.Mutex
	f.repository.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
		if e.Type == "notification.created" {
			mu.Lock()
			signals = append(signals, e.AggregateID)
			mu.Unlock()
		}
		f.service.publishRealtime(key, e)
	})
	defer f.repository.SetRealtimeSink(f.service.publishRealtime)
	for _, size := range sizes {
		mu.Lock()
		signals = nil
		mu.Unlock()
		s := discussionRequest(t, f, nil, db.driver, size, "status", 0)
		n := size.recipients
		pages := (n+limit-1)/limit + (2*n+limit-1)/limit
		t.Logf("%s %s n=%d sql=%d length=%d writes=%d", db.driver, f.repository.RecordJournalCapture(), n, s.sql, s.lengthPages, s.inboxWrites)
		maxSQL := 200
		if n == 5 {
			maxSQL = 102
		}
		if s.probes != 0 || s.lengthPages != pages || s.inboxWrites != pages || s.sql > maxSQL {
			t.Errorf("n=%d point reads=%d length=%d writes=%d want %d pages, total=%d limit=%d", n, s.probes, s.lengthPages, s.inboxWrites, pages, s.sql, maxSQL)
		}
		mu.Lock()
		if len(signals) != n || !slices.IsSorted(signals) || len(slices.Compact(signals)) != n {
			t.Errorf("n=%d expected one ordered event per notification", n)
		}
		mu.Unlock()
	}
}

func TestIssueFreshInboxConcurrentEdits(t *testing.T) {
	p := newIssueUpdatePeers(t)
	var subscribers []string
	channel := domain.NotificationChannelPreferences{Enabled: true}
	prefs := domain.NotificationPreferences{Inbox: channel, Desktop: channel}
	for i := range 3 {
		client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, fmt.Sprintf("Subscriber %d", i), idgen.New("subscriber-")+"@example.test", "member", "edit-private")
		// The settings route creates the first stored row for a new member's defaults.
		authRequest[domain.NotificationPreferences](t, client, http.MethodPatch, p.host.URL+"/api/notification-preferences", prefs, p.workspace, http.StatusOK)
		subscribers = append(subscribers, user.ID)
	}
	ids := []string{"notice-first", "notice-left", "notice-right"}
	p.seed(t, "edit-private", [2]string{ids[0]}, [2]string{ids[1]}, [2]string{ids[2]})
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer))
	if err := p.writer.MutateWorkspace(ctx, p.workspace, "test.issue_subscribers", "", nil, func(data *domain.Bootstrap) error {
		for i, id := range ids {
			issue, err := issueByID(data, id)
			if err != nil {
				return err
			}
			issue.SubscriberIDs = slices.Clone(subscribers)
			if i == 2 {
				slices.Reverse(issue.SubscriberIDs)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	checkStoredInboxChannels(t, p, subscribers, false)
	want := slices.Clone(subscribers[1:])
	slices.Sort(want)
	p.statement = func(q string, args []any) {
		if !strings.HasPrefix(q, "INSERT INTO workspace_content_records(") || len(args) < 10 || args[1] != "notification" && args[1] != "delivery" {
			return
		}
		var recipients []string
		for i := 0; i < len(args); i += 10 {
			recipients = append(recipients, args[i+6].(string))
		}
		if !slices.Equal(recipients, want) {
			t.Errorf("%s recipients=%v want %v", args[1], recipients, want)
		}
	}
	const body = `{"stateId":"edit-private-doing"}`
	var admitted, removed atomic.Bool
	w := p.patch(t, p.peer, p.admin, ids[0], body, func(q string) {
		if strings.Contains(q, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(q, "LEFT JOIN auth_sessions s") {
			admitted.Store(true)
		} else if admitted.Load() && removed.CompareAndSwap(false, true) {
			if err := p.writer.SetTeamMembership(t.Context(), p.data.Workspace.ID, "edit-private", subscribers[0], "", false); err != nil {
				t.Error(err)
			}
		}
	})
	if w.Code != http.StatusOK || !removed.Load() {
		t.Fatalf("removal=%t status=%d", removed.Load(), w.Code)
	}
	var wg sync.WaitGroup
	for _, id := range ids[1:] {
		wg.Go(func() {
			edit := body
			if id == ids[2] {
				edit = fmt.Sprintf(`{"assigneeId":%q}`, want[0])
			}
			if w := p.patch(t, p.peer, p.admin, id, edit, nil); w.Code != http.StatusOK {
				t.Errorf("%s status=%d", id, w.Code)
			}
		})
	}
	wg.Wait()
	checkDesktopInbox(t, p, ids, want)
}

func TestIssueFreshInboxPreferenceChange(t *testing.T) {
	p := newIssueUpdatePeers(t)
	client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Assignee", idgen.New("assignee-")+"@example.test", "member", "edit-private")
	const id = "notice-preference"
	p.seed(t, "edit-private", [2]string{id})

	// Install the member and an explicit email preference before changing only email on the writer.
	url := p.host.URL + "/api/notification-preferences"
	prefs := authRequest[domain.NotificationPreferences](t, client, http.MethodGet, url, nil, p.workspace, http.StatusOK)
	prefs.EmailFormat = "immediate"
	prefs.Inbox.Enabled, prefs.Desktop.Enabled, prefs.Email.Enabled = true, true, true
	authRequest[domain.NotificationPreferences](t, client, http.MethodPatch, url, prefs, p.workspace, http.StatusOK)
	want := []string{user.ID}
	checkStoredInboxChannels(t, p, want, true)
	if err := p.installed.ReloadWorkspace(t.Context(), p.workspace); err != nil {
		t.Fatal(err)
	}
	prefs.Email.Enabled = false
	authRequest[domain.NotificationPreferences](t, client, http.MethodPatch, url, prefs, p.workspace, http.StatusOK)
	checkStoredInboxChannels(t, p, want, false)
	scope := store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "notificationPreferences", ID: user.ID}}}
	peer, ok, err := p.installed.WorkspaceMetadataScoped(t.Context(), p.workspace, scope)
	installed := peer.NotificationPreferences[user.ID]
	if err != nil || !ok || !installed.Email.Enabled || installed.EmailFormat != "immediate" {
		t.Fatalf("expected peer to still have immediate email enabled, workspace=%t email=%t format=%q err=%v", ok, installed.Email.Enabled, installed.EmailFormat, err)
	}
	if w := p.patch(t, p.peer, p.admin, id, fmt.Sprintf(`{"assigneeId":%q}`, user.ID), nil); w.Code != http.StatusOK {
		t.Fatalf("assignment status=%d", w.Code)
	}
	checkDesktopInbox(t, p, []string{id}, want)
}

func checkStoredInboxChannels(t *testing.T, p *issueUpdatePeers, users []string, email bool) {
	t.Helper()
	db := scaleDB{openOutageVerificationDB(t, p.config), p.config.Driver}
	for _, user := range users {
		var raw []byte
		if err := db.QueryRow(`SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='notificationPreferences' AND record_key=?`, p.workspace, user).Scan(&raw); err != nil {
			t.Fatalf("stored preferences for %s: %v", user, err)
		}
		var prefs domain.NotificationPreferences
		if err := json.Unmarshal(raw, &prefs); err != nil {
			t.Fatal(err)
		}
		if prefs.UserID != user || !prefs.Inbox.Enabled || !prefs.Desktop.Enabled || prefs.Email.Enabled != email {
			t.Fatalf("stored preferences for %s: user=%s inbox=%t desktop=%t email=%t, want email=%t", user, prefs.UserID, prefs.Inbox.Enabled, prefs.Desktop.Enabled, prefs.Email.Enabled, email)
		}
	}
}

func checkDesktopInbox(t *testing.T, p *issueUpdatePeers, ids, want []string) {
	t.Helper()
	type notice struct{ issue, recipient string }
	parents := map[string]notice{}
	for _, kind := range []string{"notification", "delivery"} {
		got := map[string][]string{}
		err := p.writer.WalkContentRecords(t.Context(), p.workspace, kind, func(resource string, raw json.RawMessage) error {
			var row struct{ ID, NotificationID, RecipientID, Channel string }
			if err := json.Unmarshal(raw, &row); err != nil {
				return err
			}
			if kind == "delivery" {
				parent, ok := parents[row.NotificationID]
				if !ok || parent.recipient != row.RecipientID || row.Channel != "desktop" {
					t.Errorf("delivery %s recipient=%s channel=%s, want notice %s recipient=%s channel=desktop", row.ID, row.RecipientID, row.Channel, row.NotificationID, parent.recipient)
				}
				resource = parent.issue
			} else {
				parents[row.ID] = notice{resource, row.RecipientID}
			}
			got[resource] = append(got[resource], row.RecipientID)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			slices.Sort(got[id])
			if !slices.Equal(got[id], want) {
				t.Errorf("%s %s recipients=%v want %v", id, kind, got[id], want)
			}
		}
	}
	if p.refreshes.Load() != 0 {
		t.Error("issue edit waited for refresh")
	}
}
