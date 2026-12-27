package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	redisserver "github.com/alicebob/miniredis/v2/server"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestRealtimeReceiptDoesNotWaitForRedisPublish(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	f := newMCPContractFixture(t)
	f.service.authDisabled = true
	handler := newHandler(f.service)
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("receipt-"), ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	f.service.coordinator = coordinator
	f.repository.SetRealtimeSink(f.service.publishRealtime)
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var once sync.Once
	redis.Server().SetPreHook(func(_ *redisserver.Peer, cmd string, _ ...string) bool {
		if cmd == "PUBLISH" {
			once.Do(func() { close(started) })
			<-release
		}
		return false
	})
	workspace := f.data.Workspace.URLKey
	before := len(f.repository.Bootstrap().Documents)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/documents", bytes.NewBufferString(`{"title":"Redis receipt"}`))
	request.Header.Set("X-Workspace-Key", workspace)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(response, request)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("Redis did not receive the event")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("committed event waited for the Redis publish")
	}
	if response.Code != http.StatusCreated || len(f.repository.Bootstrap().Documents) != before+1 {
		t.Fatalf("document write status %d or unexpected document count", response.Code)
	}
	if version := f.service.workspaceVersions.current(workspace); version != 1 {
		t.Fatalf("legacy freshness barrier = %d", version)
	}
}

func TestScaleCompactHeadAndMixedReaderEnvelope(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	f := scaleNewFixture(t, 1)
	event := scaleRename(t, f, "compact hint")
	event.ClientID = "p11-browser"
	config := coordination.Config{Mode: "standalone", Addrs: []string{f.redis.Addr()}, Prefix: idgen.New("p11-envelope-"), ConnectTimeout: time.Second}
	sender, err := coordination.Open(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sender.Close() })
	listener, err := coordination.Open(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	done, ready := make(chan struct{}), make(chan struct{})
	envelopes := make(chan coordination.EventEnvelope, 2)
	var subscribed sync.Once
	go func() {
		defer close(done)
		_ = listener.Listen(ctx, func(event coordination.EventEnvelope) { envelopes <- event }, func(bool) { subscribed.Do(func() { close(ready) }) })
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("Redis listener did not subscribe")
	}
	service := &server{store: f.writer, coordinator: sender, realtime: newRealtimeHub()}
	for _, mode := range []string{"off", "on"} {
		t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
		service.publishRealtime(f.workspace, event)
		select {
		case envelope := <-envelopes:
			if mode == "off" {
				if envelope.Event.Type != event.Type || !bytes.Equal(envelope.Event.Payload, event.Payload) || envelope.Event.Seq != event.Seq {
					t.Fatal("classic peer mode changed the Redis envelope")
				}
			} else {
				journal, err := f.writer.RecordJournalEventSeq(t.Context(), event.ID)
				if err != nil {
					t.Fatal(err)
				}
				head, _ := strconv.ParseInt(journal, 10, 64)
				raw, _ := json.Marshal(envelope.Event)
				if envelope.Event.Type != peerHeadEventType || envelope.Event.Seq != head || envelope.Event.ClientID != event.ClientID || len(envelope.Event.Payload) != 0 || len(raw) > 512 {
					t.Fatal("on did not publish a compact journal head")
				}
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Redis did not deliver the peer envelope")
		}
	}
}

func notificationPeerPublisher(t *testing.T, f peerScaleFixture, receive func(coordination.EventEnvelope)) (*server, context.Context) {
	t.Helper()
	cfg := coordination.Config{Mode: "standalone", Addrs: []string{f.redis.Addr()}, Prefix: idgen.New("notify-"), ConnectTimeout: time.Second}
	sender, err := coordination.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sender.Close() })
	listener, err := coordination.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	writer := &server{store: f.writer, coordinator: sender, realtime: newRealtimeHub()}
	cleanupTestServer(t, writer)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	ready, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = listener.Listen(ctx, receive, func(again bool) {
			if !again {
				close(ready)
			}
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-ready:
	case <-done:
		t.Fatal("peer subscription ended")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return writer, ctx
}

func TestRealtimeNotificationPeerQueues(t *testing.T) {
	for _, mode := range []string{"off", "on"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
			f := scaleNewFixture(t, 1)
			cleanupTestServer(t, f.service)
			writer, ctx := notificationPeerPublisher(t, f, f.service.receiveRemoteEvent)
			local := notificationQueue(t, writer.realtime, f.workspace, f.owner.ID, "")
			peer := notificationQueue(t, f.service.realtime, f.workspace, f.owner.ID, "")
			other := notificationQueue(t, f.service.realtime, f.workspace, "another", "")
			// Acknowledge each signal on both servers before sending the next.
			for n := range 100 {
				id := strconv.Itoa(n)
				signal := domain.RealtimeEvent{ID: "signal-" + id, Type: "notification.created", AggregateID: id, Payload: mustJSON(t, map[string]string{"id": id, "recipientId": f.owner.ID})}
				writer.publishRealtime(f.workspace, signal)
				for _, ch := range []<-chan domain.RealtimeEvent{local, peer} {
					select {
					case e := <-ch:
						if e.ID != signal.ID || e.Type != signal.Type || !bytes.Equal(e.Payload, signal.Payload) {
							t.Fatalf("signal %d: %+v", n, e)
						}
					case <-ctx.Done():
						t.Fatalf("signal %d: %v", n, ctx.Err())
					}
				}
			}
			if len(other) != 0 {
				t.Fatal("unexpected peer notification or reload")
			}
		})
	}
}

func TestRealtimeNotificationPeerBurst(t *testing.T) {
	for _, mode := range []string{"on", "off"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
			f := scaleNewFixture(t, 0)
			peer := f.service
			peer.realtime.ordered = true
			cleanupTestServer(t, peer)
			app := resourceAccessScaleFixture(t, f.writer)
			key, team := app.data.Workspace.URLKey, app.data.Teams[0]
			_, owner := resourceAccessScaleJoin(t, app, "Assignee", idgen.New("assignee-")+"@example.test", "member", team.ID)
			issues := make([]domain.Issue, 100)
			ids := make([]string, len(issues))
			at := time.Now().UTC().Add(-time.Hour)
			for i := range issues {
				ids[i] = fmt.Sprintf("%s-%d", key, i+1)
				issues[i] = domain.Issue{ID: ids[i], Identifier: fmt.Sprintf("%s-%d", team.Key, i+1), Number: i + 1, Title: "Bulk assignment", Team: team, State: app.data.States[0], Creator: app.data.Viewer, Version: 1, CreatedAt: at, UpdatedAt: at}
			}
			if err := f.writer.ImportIssues(t.Context(), key, issues); err != nil {
				t.Fatal(err)
			}
			if err := peer.syncPeerWorkspace(t.Context(), key); err != nil {
				t.Fatal(err)
			}
			if peer.recordPeerSyncMode() != mode {
				t.Fatalf("peer sync mode=%s", peer.recordPeerSyncMode())
			}
			recipient := notificationQueue(t, peer.realtime, key, owner.ID, "")
			others := make([]<-chan domain.RealtimeEvent, 49)
			for i := range others {
				others[i] = notificationQueue(t, peer.realtime, key, fmt.Sprintf("other-%d", i), "")
			}

			// Accept every envelope but defer the scheduled worker until the burst ends.
			incoming := make(chan domain.RealtimeEvent, len(ids)+1)
			writer, ctx := notificationPeerPublisher(t, f, func(env coordination.EventEnvelope) {
				if env.Workspace == key {
					select {
					case incoming <- env.Event:
					case <-t.Context().Done():
					}
				}
			})
			local := notificationQueue(t, writer.realtime, key, owner.ID, "")
			f.writer.SetRealtimeSink(writer.publishRealtime)
			defer f.writer.SetRealtimeSink(nil)
			authRequest[[]domain.Issue](t, app.admin, http.MethodPost, app.host.URL+"/api/issues/batch", map[string]any{"issueIds": ids, "update": map[string]string{"assigneeId": owner.ID}}, key, http.StatusOK)
			q := &peer.remoteEvents
			starts := 0
			var batch domain.RealtimeEvent
			for i := range len(ids) + 1 {
				var event domain.RealtimeEvent
				select {
				case event = <-incoming:
				case <-ctx.Done():
					t.Fatalf("received %d envelopes: %v", i, ctx.Err())
				}
				if i < len(ids) {
					var hint struct{ RecipientID string }
					if event.Type != "notification.created" || event.Seq != 0 || json.Unmarshal(event.Payload, &hint) != nil || hint.RecipientID != owner.ID {
						t.Fatalf("unexpected signal %d: %+v", i, event)
					}
				} else {
					batch = event
					if event.Seq <= 0 || (mode == "on" && event.Type != peerHeadEventType) || (mode == "off" && event.Type != "issue.batch_updated") {
						t.Fatalf("unexpected batch envelope: %+v", event)
					}
				}
				q.push(key, event, mode == "on", func(string) { starts++ })
				if q.overflow[key] != (mode == "on" && i >= remoteEventQueueMaxEvents) {
					t.Fatalf("overflow after %d envelopes = %v", i+1, q.overflow[key])
				}
			}
			if starts != 1 {
				t.Fatalf("workers=%d", starts)
			}
			if mode == "on" {
				pending := q.pending[key]
				if len(pending) != 1 || pending[0].Type != "workspace.resync_required" || q.bytes[key] != realtimeEventBytes(pending[0]) || q.bytes[key] > remoteEventQueueMaxBytes {
					t.Fatal("expected one bounded recovery marker")
				}
				if bytes.Contains(mustJSON(t, pending[0]), []byte(owner.ID)) {
					t.Fatal("recipient appeared in recovery frame")
				}
			}
			seq := f.writer.DomainEventSeq(t.Context(), batch.ID)
			peer.applyRemoteEvents(key)
			isBatch := func(e domain.RealtimeEvent) bool {
				return e.Type == "issue.batch_updated" && e.ID == batch.ID && e.Seq == seq && seq > 0
			}
			for _, ch := range []<-chan domain.RealtimeEvent{local, recipient} {
				reloads, batches := 0, 0
				for _, e := range drainRealtime(ch) {
					if e.Type == "workspace.resync_required" {
						reloads++
					}
					if isBatch(e) {
						batches++
					}
				}
				if reloads != 1 || batches != 1 {
					t.Fatalf("idle recipient reloads=%d batches=%d", reloads, batches)
				}
			}
			batches, reloads, extra := 0, 0, 0
			for _, ch := range others {
				seen := false
				for _, e := range drainRealtime(ch) {
					switch {
					case isBatch(e) && !seen:
						batches++
						seen = true
					case e.Type == "workspace.resync_required":
						reloads++
					default:
						extra++
					}
				}
			}
			if batches != len(others) || reloads != 0 || extra != 0 {
				t.Errorf("other pages: batches=%d/%d reloads=%d unexpected=%d", batches, len(others), reloads, extra)
			}
			if mode == "on" {
				for _, user := range []string{owner.ID, "", "other-0"} {
					got := drainRealtime(notificationQueue(t, peer.realtime, key, user, batch.ID))
					if user == "other-0" {
						if len(got) != 0 {
							t.Errorf("unrelated replay: %v", got)
						}
					} else if len(got) != 1 || got[0].Type != "workspace.resync_required" {
						t.Errorf("missing recovery on replay for %q: %v", user, got)
					}
				}
			}
		})
	}
}

// A different event can be in the backlog, fill the queue, or arrive while
// the worker has yet to take the recovery marker.
func TestRealtimeNotificationPeerOverflow(t *testing.T) {
	signal := domain.RealtimeEvent{Type: "notification.created", Payload: mustJSON(t, map[string]string{"recipientId": "assignee"})}
	for _, other := range []domain.RealtimeEvent{
		{Type: "notification.created", Payload: mustJSON(t, map[string]string{"recipientId": "second"})},
		{Type: "notification.created", Payload: []byte("{")},
		{Type: "notification.created", AggregateID: "a", Payload: mustJSON(t, map[string]string{"id": "b", "recipientId": "assignee"})},
		{Type: "presence.updated"},
	} {
		for _, at := range []int{0, remoteEventQueueMaxEvents, 99} {
			var q remoteEventQueue
			for i := range 100 {
				event := signal
				if i == at {
					event = other
				}
				q.push("w", event, true, func(string) {})
			}
			size := q.bytes["w"]
			batch := q.take("w")
			if len(batch) != 1 || batch[0].Type != "workspace.resync_required" || size != realtimeEventBytes(batch[0]) || size > remoteEventQueueMaxBytes {
				t.Fatalf("expected one bounded recovery marker, got %v (%d bytes)", batch, size)
			}
			if foreignNotification(batch[0])("unrelated") {
				t.Fatalf("missing workspace recovery for %s at %d", other.Type, at)
			}
		}
	}
}
