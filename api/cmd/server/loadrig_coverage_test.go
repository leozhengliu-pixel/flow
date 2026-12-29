//go:build loadtest

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A stream contributes one from the observed HTTP 200 until its scanner
// exits. Each stream goroutine scans at most one response at a time.
// Serializing those transitions with the measurement start gives an exact
// count of open responses at that boundary. A scanner exit observed while
// recording and before run cancellation counts once, even on reconnect.
// This measures open responses at the client.
type loadRigStreamCoverage struct {
	mu                           sync.Mutex
	online, atStart, disconnects int
	opened, openedAtStart        int
	firstFailures, retryFailures int
	endedEOF, endedError         int
}

func (d *loadRigDriver) startMeasurement() time.Time {
	d.streams.mu.Lock()
	defer d.streams.mu.Unlock()
	start := time.Now()
	d.streams.atStart = d.streams.online
	d.streams.openedAtStart = d.streams.opened
	d.startAt.Store(start.UnixNano())
	d.recording.Store(true)
	return start
}

// Each stream owns one loop, so only its first successful handshake
// contributes to opened. A reconnect cannot hide a missing first response.
func (d *loadRigDriver) streamOpened(first bool) {
	d.streams.mu.Lock()
	d.streams.online++
	if first {
		d.streams.opened++
	}
	d.streams.mu.Unlock()
}

func (d *loadRigDriver) streamHandshakeFailed(ctx context.Context, first bool) {
	d.streams.mu.Lock()
	defer d.streams.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if first {
		d.streams.firstFailures++
	} else {
		d.streams.retryFailures++
	}
}

func (d *loadRigDriver) streamClosed(ctx context.Context, scanErr error) {
	d.streams.mu.Lock()
	defer d.streams.mu.Unlock()
	d.streams.online--
	if d.recording.Load() && ctx.Err() == nil {
		d.streams.disconnects++
		if scanErr == nil {
			d.streams.endedEOF++
		} else {
			d.streams.endedError++
		}
	}
}

// Ordinary VUs are counted once at assignment. Distinct nonempty user IDs
// count once regardless of session sharing. Guest counts use the assigned
// role, since a read-only VU can be assigned a member. Probe lanes count
// separately. These counts establish allocation only.
// The scratch deduplication map stays local to setup. Only counts leave it.
type loadRigVUCounts struct {
	OrdinaryVUs        int `json:"ordinaryVUs"`
	OrdinaryIdentities int `json:"ordinaryIdentities"`
	GuestVUs           int `json:"guestVUs"`
	GuestIdentities    int `json:"guestIdentities"`
	ProbeVUs           int `json:"probeVUs"`
}

func (c *loadRigVUCounts) ordinary(seenGuest map[string]bool, id, role string) {
	c.OrdinaryVUs++
	guest := role == "guest"
	if guest {
		c.GuestVUs++
	}
	if id == "" {
		return
	}
	wasGuest, seen := seenGuest[id]
	if !seen {
		c.OrdinaryIdentities++
	}
	if guest && !wasGuest {
		c.GuestIdentities++
	}
	seenGuest[id] = guest || wasGuest
}

func TestLoadRigStreamCoverage(t *testing.T) {
	d := &loadRigDriver{}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	d.streamOpened(true)
	d.streamClosed(ctx, nil) // warmup
	d.streamOpened(false)
	d.streamOpened(true)
	start := d.startMeasurement()
	if d.startAt.Load() != start.UnixNano() || !d.recording.Load() {
		t.Fatal("stream and request measurement starts diverged")
	}
	d.streamOpened(true) // late connection
	d.streamClosed(ctx, nil)
	d.streamOpened(false) // reconnect
	d.streamClosed(ctx, io.ErrUnexpectedEOF)
	stop()
	d.streamClosed(ctx, nil) // run cancellation precedes the recording flag change
	d.recording.Store(false)
	d.streamClosed(t.Context(), nil)
	end := start.Add(1234 * time.Millisecond)
	d.endAt.Store(end.UnixNano())
	report := d.report("test", time.Second, 1, 3, nil, nil, nil, nil)
	if report["measurementStartUnixNano"] != start.UnixNano() || report["measurementEndUnixNano"] != end.UnixNano() {
		t.Fatal("report lost the observed request boundaries")
	}
	rt := report["realtime"].(map[string]any)
	if rt["everOnlineAtStart"] != 2 || rt["measurementEOF"] != 1 || rt["measurementScanErrors"] != 1 {
		t.Fatalf("unexpected stream transitions %v", rt)
	}
	if rt["onlineAtStart"] != 2 || rt["disconnectsDuringMeasurement"] != 2 || d.streams.online != 0 {
		t.Fatalf("unexpected stream counts %v, %d still open", rt, d.streams.online)
	}
}

// Trigger the measurement boundary on the first body read. Cancellation on
// Close stops retries immediately after the driver observes the EOF.
type loadRigStreamResponse struct {
	status int
	read   func()
	close  func()
}

func (r loadRigStreamResponse) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: r.status, Body: r}, nil
}

func (r loadRigStreamResponse) Read([]byte) (int, error) {
	r.read()
	return 0, io.EOF
}

func (r loadRigStreamResponse) Close() error {
	r.close()
	return nil
}

func TestLoadRigStreamResponseCoverage(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		status, online, disconnects int
		cancelDuringRead            bool
	}{
		{"EOF", http.StatusOK, 1, 1, false},
		{"shutdown", http.StatusOK, 1, 0, true},
		{"handshake failure", http.StatusServiceUnavailable, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &loadRigDriver{}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if tc.status != http.StatusOK {
				d.startMeasurement()
			}
			client := &http.Client{Transport: loadRigStreamResponse{tc.status, func() {
				d.startMeasurement()
				if tc.cancelDuringRead {
					stop()
				}
			}, stop}}
			d.stream(ctx, client, "http://replica", 0)
			rt := d.report("test", time.Second, 1, 1, nil, nil, nil, nil)["realtime"].(map[string]any)
			wantFailures := 0
			if tc.status != http.StatusOK {
				wantFailures = 1
			}
			if rt["firstHandshakeFailures"] != wantFailures || rt["reconnectFailures"] != 0 ||
				rt["everOnlineAtStart"] != tc.online || rt["measurementEOF"] != tc.disconnects {
				t.Fatalf("unexpected handshake report %v", rt)
			}
			if rt["connects"] != int64(1) || rt["onlineAtStart"] != tc.online || rt["disconnectsDuringMeasurement"] != tc.disconnects {
				t.Fatalf("unexpected stream coverage %v", rt)
			}
		})
	}
}

func TestLoadRigVUAssignments(t *testing.T) {
	d := &loadRigDriver{}
	d.assignments.ProbeVUs = loadRigProbeVUs
	seen := make(map[string]bool)
	for _, identity := range []loadRigIdentity{
		{ID: "fixture-one", Role: "member", Token: "session-one"},
		{ID: "fixture-one", Role: "member", Token: "session-two"},
		{ID: "fixture-two", Role: "guest"},
		{ID: "fixture-two", Role: "guest"},
		{Role: "member"},
	} {
		d.assignments.ordinary(seen, identity.ID, identity.Role)
	}
	report := d.report("test", time.Second, 5+loadRigProbeVUs, 0, nil, nil, nil, nil)
	raw, err := json.Marshal(report["vuAssignments"])
	if err != nil {
		t.Fatal(err)
	}
	var counts map[string]int
	if err := json.Unmarshal(raw, &counts); err != nil || len(counts) != 5 ||
		counts["ordinaryVUs"] != 5 || counts["ordinaryIdentities"] != 2 ||
		counts["guestVUs"] != 2 || counts["guestIdentities"] != 1 || counts["probeVUs"] != loadRigProbeVUs {
		t.Fatal("expected only aggregate VU and user counts")
	}
	markdown := loadRigMarkdown(report)
	if !strings.Contains(markdown, "5 ordinary VUs to 2 distinct users") || strings.Contains(markdown, "fixture-") || strings.Contains(markdown, "session-") {
		t.Fatal("expected aggregate assignments in Markdown")
	}
}

func TestLoadRigStreamReconnectBoundary(t *testing.T) {
	d := &loadRigDriver{}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	d.streamOpened(true)
	d.streamClosed(ctx, nil)
	d.streamOpened(false)
	d.streamClosed(ctx, io.ErrUnexpectedEOF)
	d.streamHandshakeFailed(ctx, false)
	d.streamHandshakeFailed(ctx, true)
	d.streamOpened(true)
	d.startMeasurement()
	d.streamOpened(false)
	d.streamOpened(true)
	stop()
	d.streamHandshakeFailed(ctx, false)
	d.streamClosed(ctx, io.ErrUnexpectedEOF)
	d.streamClosed(ctx, nil)
	d.streamClosed(ctx, nil)
	rt := d.report("test", time.Second, 1, 3, nil, nil, nil, nil)["realtime"].(map[string]any)
	if rt["everOnlineAtStart"] != 2 || rt["onlineAtStart"] != 1 || rt["reconnectFailures"] != 1 ||
		rt["firstHandshakeFailures"] != 1 || rt["measurementScanErrors"] != 0 || rt["measurementEOF"] != 0 {
		t.Fatalf("unexpected stream counts %v", rt)
	}
}

func TestLoadRigProjectViewerWindow(t *testing.T) {
	var calls atomic.Int64
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/api/projects?first=5" {
			t.Error("wrong connection request")
		}
		n := calls.Add(1)
		if n != 2 {
			w.Header().Set("X-Flow-Project-Viewer", "1")
		}
		if n == 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer host.Close()
	d := &loadRigDriver{stats: map[string]*loadRigOpStats{}}
	vu := &loadRigVU{base: host.URL, client: host.Client()}
	for _, op := range loadRigOps() {
		if op.name != "project.first" {
			continue
		}
		op.run(t.Context(), d, vu) // Warmup
		d.startMeasurement()
		for range 3 {
			op.run(t.Context(), d, vu)
		}
		report := d.report("projects", time.Second, 1, 0, nil, nil, nil, nil)
		if report["projectViewerPages"] != int64(1) || d.opStats(op.name).count != 3 {
			t.Fatal("expected only the successful measured viewer response")
		}
		return
	}
	t.Fatal("missing project.first")
}
