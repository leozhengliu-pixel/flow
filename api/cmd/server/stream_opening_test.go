package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// fillRealtimeBudget leaves room for the share of one opening and no more.
func fillRealtimeBudget(t *testing.T, budget *realtimeBudget, left int64) {
	t.Helper()
	held := budget.limit - budget.used.Load() - left
	if !budget.acquire(held) {
		t.Fatal("the budget is in use")
	}
	t.Cleanup(func() { budget.release(held) })
}

// A stream that is let in gets its first frame and stays open, even when the
// openings hold the whole budget between them.
func TestStreamOpensOnItsOwnShare(t *testing.T) {
	f := newStreamCredentialFixture(t)
	client := f.signIn(t, f.member(t))
	budget := f.peers.servers[0].realtime.budget
	fillRealtimeBudget(t, budget, 4<<20)
	for _, mode := range []string{"", "?sync=2"} {
		t.Run("mode"+mode, func(t *testing.T) {
			before := budget.used.Load()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.peers.first.URL+"/api/realtime/events"+mode, nil)
			r.Header.Set("X-Workspace-Key", f.workspace)
			response, err := client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("answered %d", response.StatusCode)
			}
			ended := make(chan string, 1)
			first := make(chan struct{})
			go func() {
				received, seen := "", false
				lines := bufio.NewScanner(response.Body)
				lines.Buffer(make([]byte, 1<<20), 1<<22)
				for lines.Scan() {
					received += lines.Text() + "\n"
					if !seen && strings.Contains(lines.Text(), `"connected"`) {
						seen = true
						close(first)
					}
				}
				ended <- received
			}()
			select {
			case <-first:
			case received := <-ended:
				t.Fatalf("ended without a first frame, received %q", received)
			case <-time.After(10 * time.Second):
				t.Fatal("no first frame")
			}
			select {
			case received := <-ended:
				t.Fatalf("ended after the first frame, received %q", received)
			case <-time.After(200 * time.Millisecond):
			}
			// Only the queue of the open stream is still held.
			if held := budget.used.Load() - before; held <= 0 || held >= 4<<20 {
				t.Errorf("the open stream holds %d bytes", held)
			}
			cancel()
			streamWait(t, "the stream's bytes to come back", func() bool { return budget.used.Load() == before })
		})
	}
}

// A first frame larger than the share, with no room beside it, is refused
// before the answer starts. An empty stream would look like one that ended.
func TestStreamRefusesAFirstFrameWithoutRoom(t *testing.T) {
	f := newStreamCredentialFixture(t)
	service := f.peers.servers[0]
	client := f.signIn(t, f.member(t))
	if _, err := service.coordinator.UpdatePresence(t.Context(), f.workspace, "large", domain.Presence{ClientID: "large", User: f.data.Viewer, Route: strings.Repeat("r", 5<<20), LastSeenAt: time.Now().UTC()}, time.Minute); err != nil {
		t.Fatal(err)
	}
	fillRealtimeBudget(t, service.realtime.budget, 4<<20)
	r, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.peers.first.URL+"/api/realtime/events", nil)
	r.Header.Set("X-Workspace-Key", f.workspace)
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") == "" {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 200))
		t.Fatalf("answered %d, Retry-After %q, %q", response.StatusCode, response.Header.Get("Retry-After"), body)
	}
}

// Fifty streams that open at the same moment all get their first frame on
// their first connection, within the budget.
func TestStreamsOpenTogether(t *testing.T) {
	const rounds, viewers, streamsEach = 20, 10, 5
	f := newStreamCredentialFixture(t)
	budget := f.peers.servers[0].realtime.budget
	clients := []*http.Client{}
	for _, client := range f.viewers(t, f.peers.first, viewers) {
		for range streamsEach {
			clients = append(clients, client)
		}
	}
	failed := 0
	for range rounds {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		start := make(chan struct{})
		var mu sync.Mutex
		wrong := map[string]int{}
		var waiting sync.WaitGroup
		for _, client := range clients {
			waiting.Go(func() {
				r, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.peers.first.URL+"/api/realtime/events", nil)
				r.Header.Set("X-Workspace-Key", f.workspace)
				<-start
				answer := "no answer"
				if response, err := client.Do(r); err == nil {
					defer response.Body.Close()
					answer = fmt.Sprintf("status %d without a first frame", response.StatusCode)
					lines := bufio.NewScanner(response.Body)
					lines.Buffer(make([]byte, 1<<20), 1<<22)
					for lines.Scan() {
						if strings.Contains(lines.Text(), `"connected"`) {
							return
						}
					}
				}
				mu.Lock()
				defer mu.Unlock()
				wrong[answer]++
			})
		}
		close(start)
		waiting.Wait()
		cancel()
		if len(wrong) > 0 {
			failed++
			t.Errorf("of %d streams: %v", len(clients), wrong)
		}
	}
	t.Logf("%d of %d rounds failed; highest use of the budget %d MB of %d MB", failed, rounds, budget.peak.Load()>>20, budget.limit>>20)
	if budget.peak.Load() > budget.limit {
		t.Errorf("the budget was exceeded: %d of %d bytes", budget.peak.Load(), budget.limit)
	}
}
