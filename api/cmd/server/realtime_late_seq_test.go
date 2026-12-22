package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type sseWireFrame struct {
	hasIDLine   bool
	rawID       string
	lastEventID string // exact WHATWG EventSource lastEventId buffer value after this frame
	event       domain.RealtimeEvent
}

// startWireSSEReader parses SSE streams using the WHATWG EventSource lastEventId
// rules: an explicit "id:" line updates lastEventId (including an empty "id:"
// line clearing it to ""), whereas omitting "id:" leaves lastEventId unchanged.
func startWireSSEReader(t *testing.T, handler http.Handler, req *http.Request) (<-chan sseWireFrame, <-chan struct{}, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	pr, pw := io.Pipe()
	frames := make(chan sseWireFrame, 64)
	done := make(chan struct{})
	rec := &pipeSSEWriter{header: make(http.Header), pw: pw}
	go func() {
		defer close(done)
		defer pw.Close()
		handler.ServeHTTP(rec, req)
	}()
	go func() {
		defer close(frames)
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
		var lastEventID string
		var frameHasID bool
		var frameRawID string
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				frameHasID = false
				frameRawID = ""
				continue
			}
			if strings.HasPrefix(line, "id:") {
				val := strings.TrimPrefix(line, "id:")
				val = strings.TrimPrefix(val, " ")
				frameHasID = true
				frameRawID = val
				lastEventID = val
				continue
			}
			if raw, ok := strings.CutPrefix(line, "data: "); ok {
				var ev domain.RealtimeEvent
				if err := json.Unmarshal([]byte(raw), &ev); err == nil && ev.Type != "" {
					frames <- sseWireFrame{
						hasIDLine:   frameHasID,
						rawID:       frameRawID,
						lastEventID: lastEventID,
						event:       ev,
					}
				}
			}
		}
	}()
	stop := func() {
		cancel()
		_ = pr.Close()
		<-done
	}
	return frames, done, stop
}

func waitWireFrame(t *testing.T, ch <-chan sseWireFrame, label string, match func(sseWireFrame) bool) sseWireFrame {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatalf("%s: stream closed before matching frame", label)
			}
			if match(f) {
				return f
			}
		case <-deadline:
			t.Fatalf("%s: timed out waiting for matching frame", label)
		}
	}
}

// simulatedBrowserClient models web/src/lib/shared-realtime.ts appliedMessagePosition
// + monotonic numeric cursor + drop-if-cursor<=held + resync fetch behavior.
type simulatedBrowserClient struct {
	cursor   string
	issues   map[string]string
	resynced int
	fetch    func() map[string]string
}

func newSimulatedBrowserClient(fetch func() map[string]string) *simulatedBrowserClient {
	return &simulatedBrowserClient{issues: fetch(), fetch: fetch}
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (c *simulatedBrowserClient) apply(frame sseWireFrame) (applied bool) {
	ev := frame.event
	if ev.Type == "connected" || ev.Type == "presence.updated" {
		return false
	}
	if ev.Type == "workspace.resync_required" {
		c.resynced++
		c.issues = c.fetch()
		return true
	}
	// Mirrors shared-realtime.ts appliedMessagePosition:
	fallback := ""
	if frame.lastEventID != "" && !strings.HasPrefix(frame.lastEventID, "connected_") {
		fallback = frame.lastEventID
	}
	posCursor := fallback
	if ev.Seq > 0 {
		posCursor = strconv.FormatInt(ev.Seq, 10)
	}
	// Mirrors shared-realtime.ts accept(): drop if numeric posCursor <= held cursor.
	if posCursor != "" && c.cursor != "" && isDigitsOnly(posCursor) && isDigitsOnly(c.cursor) {
		a, _ := new(big.Int).SetString(posCursor, 10)
		b, _ := new(big.Int).SetString(c.cursor, 10)
		if a.Cmp(b) <= 0 {
			return false
		}
	}
	switch ev.Type {
	case "issue.updated", "issue.created":
		var payload struct {
			Entity domain.Issue `json:"entity"`
		}
		if json.Unmarshal(ev.Payload, &payload) == nil && payload.Entity.ID != "" {
			c.issues[payload.Entity.ID] = payload.Entity.Title
		}
	case "sync.delta":
		var payload struct {
			Transaction struct {
				Seq     string `json:"seq"`
				Upserts []struct {
					Key struct {
						Kind string `json:"kind"`
						ID   string `json:"id"`
					} `json:"key"`
					Data json.RawMessage `json:"data"`
				} `json:"upserts"`
				Invalidations []string `json:"invalidations"`
			} `json:"transaction"`
		}
		if json.Unmarshal(ev.Payload, &payload) == nil {
			for _, u := range payload.Transaction.Upserts {
				if u.Key.Kind == "issues" {
					var issue domain.Issue
					if json.Unmarshal(u.Data, &issue) == nil && issue.ID != "" {
						c.issues[issue.ID] = issue.Title
					}
				}
			}
			for _, inv := range payload.Transaction.Invalidations {
				if inv == "issues" || inv == "*" {
					c.issues = c.fetch()
					break
				}
			}
			if payload.Transaction.Seq != "" {
				posCursor = payload.Transaction.Seq
			}
		}
	}
	// Mirrors shared-realtime.ts acknowledge(): advance cursor.
	if posCursor != "" {
		if c.cursor == "" || !isDigitsOnly(c.cursor) || !isDigitsOnly(posCursor) {
			c.cursor = posCursor
		} else {
			a, _ := new(big.Int).SetString(posCursor, 10)
			b, _ := new(big.Int).SetString(c.cursor, 10)
			if a.Cmp(b) > 0 {
				c.cursor = posCursor
			}
		}
	}
	return true
}

func TestRealtimeLateSeqAllStreamKindsAndReconnect(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	s := f.service
	ws := f.data.Workspace.URLKey
	pubTeam := f.data.Teams[0].ID
	now := time.Now().UTC().Truncate(time.Second)

	memberClient, memberUser := resourceAccessScaleJoin(t, f, "Late Stream Member", idgen.New("late-mem-")+"@example.test", "member", pubTeam)
	memberToken := testSessionCookieToken(t, memberClient, f.host.URL)
	if err := repo.SetSessionAuthentication(t.Context(), memberToken, "password", "", false); err != nil {
		t.Fatal(err)
	}

	apiSecret := "flow_late_" + idgen.New("key_")
	apiKey := domain.APIKey{
		ID: idgen.New("late_key_"), Name: "Late Stream API Key", SecretHash: secretHash(apiSecret),
		CreatorID: memberUser.ID, SubjectUserID: memberUser.ID, Actor: "user",
		Scopes: []string{"read"}, CreatedAt: now,
	}
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "api_key.created", apiKey.ID, nil, func(data *domain.Bootstrap) error {
		data.APIKeys = append(data.APIKeys, apiKey)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	issueA := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Initial A", "teamId": pubTeam}, ws, http.StatusCreated)
	issueB := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Initial B", "teamId": pubTeam}, ws, http.StatusCreated)
	if err := repo.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}

	// Put the hub in ordered live SQL-snapshot mode with a node tag (matching multi-replica production).
	s.realtime.ordered = true
	s.realtime.sqlSnapshotDelivery = true
	s.realtime.node = "nodeA"

	baseSeq, err := repo.WorkspaceChangeHead(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}

	fetchIssues := func() map[string]string {
		page := authRequest[store.IssueRecordPage](t, memberClient, http.MethodGet, f.host.URL+"/api/issue-records", nil, ws, http.StatusOK)
		out := map[string]string{}
		for _, item := range page.Items {
			out[item.ID] = item.Title
		}
		return out
	}

	openStream := func(kind, since string, summary, useAPIKey bool) (<-chan sseWireFrame, func()) {
		path := "/api/realtime/events"
		if kind == "cursor-query" && since != "" {
			path += "?since=" + since
		}
		req := httptest.NewRequest(http.MethodGet, f.host.URL+path, nil)
		req.Header.Set("X-Workspace-Key", ws)
		if summary {
			req.Header.Set("X-Flow-Sync", "summary")
		}
		if useAPIKey {
			req.Header.Set("Authorization", "Bearer "+apiSecret)
		} else {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: memberToken})
		}
		if kind != "cursor-query" && since != "" {
			req.Header.Set("Last-Event-ID", since)
		}
		frames, _, stop := startWireSSEReader(t, f.host.Config.Handler, req)
		waitWireFrame(t, frames, kind+" connected", func(wf sseWireFrame) bool { return wf.event.Type == "connected" })
		return frames, stop
	}

	// Open all 4 stream kinds simultaneously on the SAME hub BEFORE committing 9 and 10.
	browserFrames, stopBrowser := openStream("browser", "", false, false)
	defer stopBrowser()
	summaryFrames, stopSummary := openStream("summary", "", true, false)
	defer stopSummary()
	cursorFrames, stopCursor := openStream("cursor-query", strconv.FormatInt(baseSeq, 10), false, false)
	defer stopCursor()
	apiKeyFrames, stopAPIKey := openStream("api-key", "", false, true)
	defer stopAPIKey()

	browserClient := newSimulatedBrowserClient(fetchIssues)
	summaryClient := newSimulatedBrowserClient(fetchIssues)
	cursorClient := newSimulatedBrowserClient(fetchIssues)
	apiKeyClient := newSimulatedBrowserClient(fetchIssues)

	// Intercept committed events so we can publish 10 first and 9 late deterministically.
	captured := make(chan domain.RealtimeEvent, 16)
	repo.SetRealtimeSink(func(_ string, ev domain.RealtimeEvent) {
		s.stampChangeCursor(&ev)
		if ev.Type == "issue.updated" && (ev.AggregateID == issueA.ID || ev.AggregateID == issueB.ID) {
			captured <- ev
		}
	})
	defer repo.SetRealtimeSink(s.publishRealtime)

	authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/"+issueA.ID, map[string]any{"title": "Title From Seq 9"}, ws, http.StatusOK)
	ev9 := <-captured
	authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/"+issueB.ID, map[string]any{"title": "Title From Seq 10"}, ws, http.StatusOK)
	ev10 := <-captured
	if ev9.Seq <= baseSeq || ev10.Seq != ev9.Seq+1 {
		t.Fatalf("expected consecutive seqs after %d, got ev9=%d ev10=%d", baseSeq, ev9.Seq, ev10.Seq)
	}
	seq10Str := strconv.FormatInt(ev10.Seq, 10)

	// Step 1: Deliver 10 FIRST on the hub.
	s.realtime.publish(ws, ev10)

	// Browser stream receives 10 -> applies change 10, cursor becomes seq10Str.
	bf10 := waitWireFrame(t, browserFrames, "browser-10", func(wf sseWireFrame) bool { return wf.event.ID == ev10.ID })
	if !browserClient.apply(bf10) || browserClient.cursor != seq10Str || browserClient.issues[issueB.ID] != "Title From Seq 10" {
		t.Fatalf("browser after 10: cursor=%q issues=%v frame=%+v", browserClient.cursor, browserClient.issues, bf10)
	}
	// Summary stream receives sync.delta frame(s) through change 10 with numeric journal cursor.
	for summaryClient.issues[issueB.ID] != "Title From Seq 10" {
		sf10 := waitWireFrame(t, summaryFrames, "summary-10", func(wf sseWireFrame) bool { return wf.event.Type == "sync.delta" })
		summaryClient.apply(sf10)
	}
	summaryCursor10 := summaryClient.cursor
	if !isDigitsOnly(summaryCursor10) {
		t.Fatalf("summary after 10: expected numeric journal cursor, got %q", summaryCursor10)
	}
	// Numeric cursor stream receives 10 -> applies change 10, cursor becomes seq10Str.
	cf10 := waitWireFrame(t, cursorFrames, "cursor-10", func(wf sseWireFrame) bool { return wf.event.ID == ev10.ID })
	if !cursorClient.apply(cf10) || cursorClient.cursor != seq10Str || cursorClient.issues[issueB.ID] != "Title From Seq 10" {
		t.Fatalf("cursor stream after 10: cursor=%q issues=%v", cursorClient.cursor, cursorClient.issues)
	}
	// API key stream receives 10 -> applies change 10, cursor becomes seq10Str.
	af10 := waitWireFrame(t, apiKeyFrames, "apikey-10", func(wf sseWireFrame) bool { return wf.event.ID == ev10.ID })
	if !apiKeyClient.apply(af10) || apiKeyClient.cursor != seq10Str || apiKeyClient.issues[issueB.ID] != "Title From Seq 10" {
		t.Fatalf("api-key stream after 10: cursor=%q issues=%v", apiKeyClient.cursor, apiKeyClient.issues)
	}

	// Step 2: Deliver 9 LATE on the same hub (ev9.Seq < ev10.Seq).
	s.realtime.publish(ws, ev9)

	// 2a. Live browser stream: gets ev9 with Seq=0 and explicit empty "id:" so
	// EventSource lastEventId resets to "", the client applies change 9, and its
	// numeric cursor stays seq10Str (never regresses or turns into evt_9~nodeA).
	bf9 := waitWireFrame(t, browserFrames, "browser-late-9", func(wf sseWireFrame) bool { return wf.event.ID == ev9.ID })
	if bf9.event.Seq != 0 || !bf9.hasIDLine || bf9.rawID != "" || bf9.lastEventID != "" {
		t.Fatalf("browser late 9 wire format wrong: seq=%d hasID=%v rawID=%q lastEventID=%q",
			bf9.event.Seq, bf9.hasIDLine, bf9.rawID, bf9.lastEventID)
	}
	if !browserClient.apply(bf9) {
		t.Fatal("browser client dropped late 9 event")
	}
	if browserClient.cursor != seq10Str {
		t.Fatalf("browser cursor corrupted by late 9: got %q want %q", browserClient.cursor, seq10Str)
	}
	if browserClient.issues[issueA.ID] != "Title From Seq 9" || browserClient.issues[issueB.ID] != "Title From Seq 10" {
		t.Fatalf("browser missing changes after late 9: A=%q B=%q", browserClient.issues[issueA.ID], browserClient.issues[issueB.ID])
	}

	// 2b. Summary stream: MUST keep workspace.resync_required (never raw sidechannel issue.updated).
	sf9 := waitWireFrame(t, summaryFrames, "summary-late-9", func(wf sseWireFrame) bool {
		return wf.event.Type == "workspace.resync_required" || wf.event.Type == "issue.updated"
	})
	if sf9.event.Type != "workspace.resync_required" {
		t.Fatalf("summary stream received %q on late 9; must keep workspace.resync_required", sf9.event.Type)
	}
	summaryClient.apply(sf9)
	if summaryClient.issues[issueA.ID] != "Title From Seq 9" || summaryClient.issues[issueB.ID] != "Title From Seq 10" {
		t.Fatalf("summary client missing changes after resync: A=%q B=%q", summaryClient.issues[issueA.ID], summaryClient.issues[issueB.ID])
	}

	// 2c. Numeric cursor stream: MUST keep workspace.resync_required.
	cf9 := waitWireFrame(t, cursorFrames, "cursor-late-9", func(wf sseWireFrame) bool {
		return wf.event.Type == "workspace.resync_required" || wf.event.ID == ev9.ID
	})
	if cf9.event.Type != "workspace.resync_required" {
		t.Fatalf("numeric cursor stream received %q on late 9; must keep workspace.resync_required", cf9.event.Type)
	}
	cursorClient.apply(cf9)
	if cursorClient.issues[issueA.ID] != "Title From Seq 9" || cursorClient.issues[issueB.ID] != "Title From Seq 10" {
		t.Fatalf("cursor client missing changes after resync: A=%q B=%q", cursorClient.issues[issueA.ID], cursorClient.issues[issueB.ID])
	}

	// 2d. Live API key stream: gets ev9 with Seq=0 and explicit empty "id:",
	// applies change 9, and keeps numeric cursor seq10Str.
	af9 := waitWireFrame(t, apiKeyFrames, "apikey-late-9", func(wf sseWireFrame) bool { return wf.event.ID == ev9.ID })
	if af9.event.Seq != 0 || !af9.hasIDLine || af9.rawID != "" || af9.lastEventID != "" {
		t.Fatalf("api-key late 9 wire format wrong: seq=%d hasID=%v rawID=%q lastEventID=%q",
			af9.event.Seq, af9.hasIDLine, af9.rawID, af9.lastEventID)
	}
	if !apiKeyClient.apply(af9) || apiKeyClient.cursor != seq10Str {
		t.Fatalf("api-key client failed late 9: cursor=%q want=%q", apiKeyClient.cursor, seq10Str)
	}
	if apiKeyClient.issues[issueA.ID] != "Title From Seq 9" || apiKeyClient.issues[issueB.ID] != "Title From Seq 10" {
		t.Fatalf("api-key missing changes after late 9: A=%q B=%q", apiKeyClient.issues[issueA.ID], apiKeyClient.issues[issueB.ID])
	}

	// Step 3: Reconnect with cursor 10 (simulating a client that received 10,
	// disconnected before 9 arrived, and reconnects with 10). Every stream kind
	// MUST receive workspace.resync_required so cursor 10 can never skip 9, and
	// after applying the stream the client has BOTH change 9 and change 10.
	for _, tc := range []struct {
		name      string
		kind      string
		since     string
		summary   bool
		useAPIKey bool
	}{
		{"reconnect-browser-10", "browser", seq10Str, false, false},
		{"reconnect-summary-10", "summary", summaryCursor10, true, false},
		{"reconnect-cursor-10", "cursor-query", seq10Str, false, false},
		{"reconnect-apikey-10", "api-key", seq10Str, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &simulatedBrowserClient{
				cursor: tc.since,
				issues: map[string]string{
					issueA.ID: "Initial A",         // missed 9!
					issueB.ID: "Title From Seq 10", // had 10
				},
				fetch: fetchIssues,
			}
			rFrames, stopReconnect := openStream(tc.kind, tc.since, tc.summary, tc.useAPIKey)
			defer stopReconnect()
			marker := waitWireFrame(t, rFrames, tc.name, func(wf sseWireFrame) bool {
				return wf.event.Type == "workspace.resync_required"
			})
			client.apply(marker)
			if client.issues[issueA.ID] != "Title From Seq 9" || client.issues[issueB.ID] != "Title From Seq 10" {
				t.Fatalf("%s did not recover both changes: A=%q B=%q", tc.name, client.issues[issueA.ID], client.issues[issueB.ID])
			}
		})
	}

	// Step 4: Positive check — reconnecting from baseSeq (< 9) replays BOTH 9 and 10
	// directly in sequence order without any spurious resync.
	t.Run("reconnect-before-9-replays-both-in-order", func(t *testing.T) {
		rFrames, stopReplay := openStream("cursor-query", strconv.FormatInt(baseSeq, 10), false, false)
		defer stopReplay()
		first := waitWireFrame(t, rFrames, "replay-9", func(wf sseWireFrame) bool { return wf.event.Type != "connected" })
		second := waitWireFrame(t, rFrames, "replay-10", func(wf sseWireFrame) bool { return wf.event.Type != "connected" })
		if first.event.Seq != ev9.Seq || second.event.Seq != ev10.Seq {
			t.Fatalf("expected ordered replay %d then %d, got (%s seq=%d) then (%s seq=%d)",
				ev9.Seq, ev10.Seq, first.event.Type, first.event.Seq, second.event.Type, second.event.Seq)
		}
	})
}
