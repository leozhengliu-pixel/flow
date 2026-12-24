package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestStreamReplayAnswers(t *testing.T) {
	const edit = "id: e~node\ndata: " + `{"id":"e","type":"issue.updated","seq":42,"aggregateId":"i","payload":{"entity":{"title":"edit"}}}` + "\n\n"
	const greeting = "id: connected_1\ndata: " + `{"id":"connected_1","type":"connected","payload":{"cursor":42}}` + "\n\n"
	const reset = "id: e\ndata: " + `{"id":"e","type":"workspace.resync_required"}` + "\n\n"
	for _, tc := range []struct {
		name                 string
		status               int
		header, body, answer string
		delay                time.Duration
	}{
		{"opening", 503, "1", `{"error":"busy"}`, "retry", time.Second},
		{"missing header", 503, "", "retry: 2000\n\n", "invalid retry", 0},
		{"zero header", 503, "0", "", "invalid retry", 0},
		{"invalid header", 503, "soon", "", "invalid retry", 0},
		{"open stream", 200, "", "retry: 2000\n\n", "retry", 2 * time.Second},
		{"invalid stream delay", 200, "", "retry: -1\n\n", "invalid retry", 0},
		{"silent", 200, "", "", "status 200 and nothing else", 0},
		{"edit", 200, "", greeting + edit, "change", 0},
		{"wrong cursor", 200, "", strings.Replace(edit, "42", "41", 1), "wrong change", 0},
		{"reset", 200, "", greeting + reset, "resync", 0},
		{"earlier reset", 200, "", strings.Replace(greeting, "42", "41", 1) + reset, "wrong reset", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			w.Header().Set("Retry-After", tc.header)
			w.WriteHeader(tc.status)
			w.WriteString(tc.body)
			response := w.Result()
			defer response.Body.Close()
			answer, _, delay := readReplayAnswer(response, "i", "edit", 42)
			if answer != tc.answer || delay != tc.delay {
				t.Fatalf("got %s and %v, want %s and %v", answer, delay, tc.answer, tc.delay)
			}
		})
	}
}

// An opening refusal has an HTTP delay in seconds. Once the greeting has
// gone out only the stream can ask for a retry, in milliseconds.
func readReplayAnswer(response *http.Response, issue, title string, want int64) (answer, id string, delay time.Duration) {
	retry := func(value string, unit time.Duration) (string, string, time.Duration) {
		n, err := strconv.ParseUint(value, 10, 32)
		if err != nil || n == 0 {
			return "invalid retry", "", 0
		}
		return "retry", "", time.Duration(n) * unit
	}
	if response.StatusCode == http.StatusServiceUnavailable {
		return retry(response.Header.Get("Retry-After"), time.Second)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Sprintf("status %d", response.StatusCode), "", 0
	}
	lines := bufio.NewScanner(response.Body)
	lines.Buffer(make([]byte, 1<<20), 32<<20)
	var greeting json.Number
	answer = "status 200 and nothing else"
	for lines.Scan() {
		line := lines.Bytes()
		if value, ok := bytes.CutPrefix(line, []byte("retry:")); ok {
			answer, id, delay = retry(strings.TrimSpace(string(value)), time.Millisecond)
			if delay == 0 {
				return answer, id, delay
			}
			continue
		}
		if value, ok := bytes.CutPrefix(line, []byte("id: ")); ok {
			id = string(value)
		}
		raw, ok := bytes.CutPrefix(line, []byte("data: "))
		if !ok {
			continue
		}
		var event struct {
			ID, Type, AggregateID string
			Seq                   int64
			Payload               struct {
				Cursor json.Number
				Entity struct{ Title string }
			}
		}
		if json.Unmarshal(raw, &event) != nil {
			return "invalid event", id, 0
		}
		eventID, _, _ := strings.Cut(id, "~")
		switch event.Type {
		case "connected":
			greeting = event.Payload.Cursor
		case "issue.updated":
			if eventID == "" || eventID != event.ID || event.Seq != want || event.AggregateID != issue || event.Payload.Entity.Title != title {
				return "wrong change", id, 0
			}
			return "change", id, 0
		case "workspace.resync_required":
			// A large frame uses the greeting head. A replay reset can
			// supply its own position. Only one edit was committed here.
			cursor := event.Payload.Cursor
			if cursor == "" {
				cursor = greeting
			}
			if head, err := cursor.Int64(); err != nil || head != want || eventID == "" || eventID != event.ID {
				return "wrong reset", id, 0
			}
			return "resync", id, 0
		}
	}
	if err := lines.Err(); err != nil {
		return "stream read failed", id, 0
	}
	return answer, id, delay
}

// Fifty streams return together, each behind by one edit. Retry only on
// explicit instructions, always from the same cursor. Every reset must
// allow the next edit to arrive on the resumed stream.
func TestMissedChangesReachEveryStream(t *testing.T) {
	const viewers, streamsEach = 10, 5
	f := newStreamCredentialFixture(t)
	budget := f.peers.servers[0].realtime.budget
	before := budget.used.Load()
	patch := func(title string, description int) {
		input := map[string]any{"title": title}
		if description > 0 {
			input["description"] = strings.Repeat("word ", description/5)
		}
		authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.peers.first.URL+"/api/issues/"+f.issue.ID, input, f.workspace, http.StatusOK)
	}
	type stream struct {
		client *http.Client
		since  string
	}
	read := func(ctx context.Context, sub stream, title string, want int64) (answer, id string, delay time.Duration) {
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.peers.first.URL+"/api/realtime/events", nil)
		r.Header.Set("X-Workspace-Key", f.workspace)
		r.Header.Set("Last-Event-ID", sub.since)
		response, err := sub.client.Do(r)
		if err != nil {
			return "no answer", "", 0
		}
		defer response.Body.Close()
		return readReplayAnswer(response, f.issue.ID, title, want)
	}
	deliver := func(name string, clients []stream, title string, description int, everyoneGetsIt bool) []stream {
		head, err := f.peers.stores[0].WorkspaceChangeHead(t.Context(), f.workspace)
		if err != nil {
			t.Fatal(err)
		}
		patch(title, description)
		const speedLimit = 30 * time.Second
		bound := speedLimit
		if raceDetector {
			// Stop a stuck round and release every client before the enclosing test times out.
			bound = 3 * time.Minute
		}
		started := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), bound)
		defer cancel()
		var mu sync.Mutex
		answers, most, last := map[string]int{}, 0, time.Duration(0)
		var resume []stream
		var waiting sync.WaitGroup
		for _, sub := range clients {
			if sub.since == "" {
				sub.since = fmt.Sprint(head)
			}
			waiting.Go(func() {
				connections := 1
				answer, id, delay := read(ctx, sub, title, head+1)
			reconnect:
				for delay > 0 {
					select {
					case <-ctx.Done():
						break reconnect
					case <-time.After(delay):
					}
					connections++
					answer, id, delay = read(ctx, sub, title, head+1)
				}
				mu.Lock()
				defer mu.Unlock()
				answers[answer]++
				most, last = max(most, connections), max(last, time.Since(started))
				if answer == "resync" {
					resume = append(resume, stream{sub.client, id})
				}
			})
		}
		waiting.Wait()
		expired := ctx.Err() != nil
		cancel()
		streamWait(t, "the budget to be free again", func() bool { return budget.used.Load() == before })
		t.Logf("%s: %v, last after %v, at most %d connections, peak %d MiB", name, answers, last.Round(time.Millisecond), most, budget.peak.Load()>>20)
		complete := answers["change"]
		if !everyoneGetsIt {
			complete += answers["resync"]
		}
		if complete != len(clients) {
			t.Errorf("%s: %d of %d complete: %v", name, complete, len(clients), answers)
		}
		if !raceDetector && (last > speedLimit || everyoneGetsIt && most > 1) {
			t.Errorf("%s: last after %v, at most %d connections", name, last, most)
		}
		if budget.peak.Load() > budget.limit {
			t.Errorf("the budget was exceeded: %d of %d bytes", budget.peak.Load(), budget.limit)
		}
		if expired && complete != len(clients) {
			t.Fatalf("%s: stopped unfinished streams after %v", name, bound)
		}
		return resume
	}
	round := func(name string, description int, everyoneGetsIt bool) {
		var clients []stream
		for _, client := range f.viewers(t, f.peers.first, viewers) {
			for range streamsEach {
				clients = append(clients, stream{client: client})
			}
		}
		f.edits++
		title := fmt.Sprintf("Missed-%d-", f.edits)
		if resume := deliver(name, clients, title, description, everyoneGetsIt); len(resume) > 0 {
			// Without the long text: a live change over 256 KB is always a resync.
			deliver(name+" after a resync", resume, title+"after", 5, true)
		}
	}
	for i := range 5 {
		round(fmt.Sprintf("small change %d", i), 0, true)
	}
	round("change of 100 KB", 100<<10, true)
	round("change of 240 KB", 240<<10, true)
	round("change of 1 MB", 1<<20, true)
	round("change of 3 MB", 3<<20, false)
	round("change of 7 MB", 7<<20, false)
}

// Openings can hold the whole budget between them. What a stream missed is
// then queued from its own share instead of ending the stream.
func TestOpeningQueuesMissedEventsFromItsShare(t *testing.T) {
	for _, since := range []string{"first", "unknown"} {
		t.Run(since, func(t *testing.T) {
			hub := newRealtimeHub()
			hub.publish("w", domain.RealtimeEvent{ID: "first", Type: "issue.updated", Payload: json.RawMessage(`{}`)})
			hub.publish("w", domain.RealtimeEvent{ID: "missed", Type: "issue.updated", Payload: json.RawMessage(`{}`)})
			before := hub.budget.used.Load()
			const share = 4 << 20
			others := hub.budget.limit - before - share
			if !hub.budget.acquire(share) || !hub.budget.acquire(others) {
				t.Fatal("could not fill the budget")
			}
			w := &realtimeBudgetWriter{budget: hub.budget, share: share}
			subscriber, stop := hub.subscribeTransport("w", "", since, false, w.acquire)
			want := "issue.updated"
			if since == "unknown" {
				want = "workspace.resync_required"
			}
			select {
			case event, open := <-subscriber.channel:
				if !open || event.Type != want || want == "issue.updated" && event.ID != "missed" {
					t.Errorf("got %s %s, open %v, want %s", event.Type, event.ID, open, want)
				}
			default:
				t.Error("nothing is queued")
			}
			if used := hub.budget.used.Load(); used != hub.budget.limit {
				t.Errorf("opening changed the use to %d of %d bytes", used, hub.budget.limit)
			}
			stop()
			w.releaseShare()
			hub.budget.release(others)
			if used := hub.budget.used.Load(); used != before {
				t.Errorf("%d bytes are still held, want %d", used, before)
			}
		})
	}
}
