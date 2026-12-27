package main

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestRealtimeNotificationPeerQueues(t *testing.T) {
	for _, mode := range []string{"off", "on"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
			f := scaleNewFixture(t, 1)
			cleanupTestServer(t, f.service)
			cfg := coordination.Config{Mode: "standalone", Addrs: []string{f.redis.Addr()}, Prefix: idgen.New("notify-"), ConnectTimeout: time.Second}
			sender, err := coordination.Open(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer sender.Close()
			listener, err := coordination.Open(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			writer := &server{store: f.writer, coordinator: sender, realtime: newRealtimeHub()}
			local := notificationQueue(t, writer.realtime, f.workspace, f.owner.ID, "")
			peer := notificationQueue(t, f.service.realtime, f.workspace, f.owner.ID, "")
			other := notificationQueue(t, f.service.realtime, f.workspace, "another", "")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			ready, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				_ = listener.Listen(ctx, f.service.receiveRemoteEvent, func(again bool) {
					if !again {
						close(ready)
					}
				})
			}()
			defer func() { cancel(); <-done }()
			select {
			case <-ready:
			case <-done:
				t.Fatal("peer subscription ended")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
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
