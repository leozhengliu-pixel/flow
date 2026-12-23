package main

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Fifty streams whose people were not seen before come back at the same
// moment, all behind by one change. Each gets the change on that connection.
// One that is too large for all of them at once ends in a resync for some, and
// a stream resumed after that goes on with the next change instead of asking
// for a resync again. No stream ends as if nothing was missed, and a client
// told to retry comes back with the same cursor until it is up to date.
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
	// read follows a stream until it names title or ends, and gives the id of
	// the frame that asked for a resync.
	read := func(ctx context.Context, client *http.Client, since, title string) (answer, id string) {
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.peers.first.URL+"/api/realtime/events", nil)
		r.Header.Set("X-Workspace-Key", f.workspace)
		r.Header.Set("Last-Event-ID", since)
		response, err := client.Do(r)
		if err != nil {
			return "no answer", ""
		}
		defer response.Body.Close()
		answer = fmt.Sprintf("status %d and nothing else", response.StatusCode)
		lines := bufio.NewScanner(response.Body)
		lines.Buffer(make([]byte, 1<<20), 32<<20)
		for lines.Scan() {
			switch line := lines.Text(); {
			case strings.HasPrefix(line, "id: "):
				id = strings.TrimPrefix(line, "id: ")
			case strings.Contains(line, title):
				return "change", id
			case strings.Contains(line, "workspace.resync_required"):
				return "resync", id
			case strings.HasPrefix(line, "retry:"):
				answer = "retry"
			}
		}
		return answer, id
	}
	round := func(name string, description int, everyoneGetsIt bool) {
		clients := []*http.Client{}
		for _, client := range f.viewers(t, f.peers.first, viewers) {
			for range streamsEach {
				clients = append(clients, client)
			}
		}
		head, err := f.peers.stores[0].WorkspaceChangeHead(t.Context(), f.workspace)
		if err != nil {
			t.Fatal(err)
		}
		f.edits++
		title := fmt.Sprintf("Missed-%d-", f.edits)
		patch(title, description)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var mu sync.Mutex
		answers, silent, most, last := map[string]int{}, map[string]int{}, 0, time.Duration(0)
		var sentAway *http.Client
		var resumeAt string
		started := time.Now()
		var waiting sync.WaitGroup
		for _, client := range clients {
			waiting.Go(func() {
				answer, id := read(ctx, client, fmt.Sprint(head), title)
				connections := 1
				for ; answer != "change" && answer != "resync" && ctx.Err() == nil; connections++ {
					if answer != "retry" {
						mu.Lock()
						silent[answer]++
						mu.Unlock()
					}
					time.Sleep(busyDeadlineRetryAfter)
					answer, id = read(ctx, client, fmt.Sprint(head), title)
				}
				mu.Lock()
				defer mu.Unlock()
				answers[answer]++
				most, last = max(most, connections), max(last, time.Since(started))
				if answer == "resync" {
					sentAway, resumeAt = client, id
				}
			})
		}
		waiting.Wait()
		t.Logf("%s: %v, ended without a word %v, the last after %v, at most %d connections, highest use of the budget %d MB", name, answers, silent, last.Round(time.Millisecond), most, budget.peak.Load()>>20)
		complete := answers["change"]
		if !everyoneGetsIt {
			complete += answers["resync"]
		}
		if complete != len(clients) || len(silent) > 0 || everyoneGetsIt && most > 1 {
			t.Errorf("%s: of %d streams %v, ended without a word %v, at most %d connections", name, len(clients), answers, silent, most)
		}
		if sentAway != nil {
			// Without the long text: a live change over 256 KB is always a resync.
			patch(title+"after", 5)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			answer, id := read(ctx, sentAway, resumeAt, title+"after")
			t.Logf("%s: the next change after a resync: %s", name, answer)
			if answer != "change" {
				t.Errorf("%s: resumed at %s, got %s at %s", name, resumeAt, answer, id)
			}
		}
		cancel()
		streamWait(t, "the budget to be free again", func() bool { return budget.used.Load() == before })
	}
	for i := range 5 {
		round(fmt.Sprintf("small change %d", i), 0, true)
	}
	round("change of 100 KB", 100<<10, true)
	round("change of 240 KB", 240<<10, true)
	round("change of 1 MB", 1<<20, true)
	round("change of 3 MB", 3<<20, false)
	round("change of 7 MB", 7<<20, false)
	if budget.peak.Load() > budget.limit {
		t.Errorf("the budget was exceeded: %d of %d bytes", budget.peak.Load(), budget.limit)
	}
}
