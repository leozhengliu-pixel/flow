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
	t.Setenv("FLOW_RECORD_PEER_SYNC", "shadow")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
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
	for _, mode := range []string{"shadow", "on"} {
		t.Setenv("FLOW_RECORD_PEER_SYNC", mode)
		service.publishRealtime(f.workspace, event)
		select {
		case envelope := <-envelopes:
			if mode == "shadow" {
				if envelope.Event.Type != event.Type || !bytes.Equal(envelope.Event.Payload, event.Payload) || envelope.Event.Seq != event.Seq {
					t.Fatal("shadow changed the legacy Redis envelope")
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
