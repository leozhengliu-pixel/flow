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
	for i := range 3 {
		_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, fmt.Sprintf("Subscriber %d", i), idgen.New("subscriber-")+"@example.test", "member", "edit-private")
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
		if data.NotificationPreferences == nil {
			data.NotificationPreferences = map[string]domain.NotificationPreferences{}
		}
		for _, user := range subscribers {
			channel := domain.NotificationChannelPreferences{Enabled: true}
			data.NotificationPreferences[user] = domain.NotificationPreferences{UserID: user, Inbox: channel, Desktop: channel}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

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
	parents := map[string]string{}
	for _, kind := range []string{"notification", "delivery"} {
		got := map[string][]string{}
		err := p.writer.WalkContentRecords(t.Context(), p.workspace, kind, func(resource string, raw json.RawMessage) error {
			var row struct{ ID, NotificationID, RecipientID string }
			if err := json.Unmarshal(raw, &row); err != nil {
				return err
			}
			if kind == "delivery" {
				resource = parents[row.NotificationID]
			} else {
				parents[row.ID] = resource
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
