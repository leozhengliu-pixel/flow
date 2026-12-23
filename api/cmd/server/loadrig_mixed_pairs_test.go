//go:build loadtest

package main

import (
	"flag"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

var loadRigMixedPairs = flag.Bool("loadrig.mixed-pairs", false, "pair document starts in mixed replay (requires at least nine VUs)")

// Only the due time changes. Ticks 11 and 15 within each 16-slot block move
// to 3 and 7 respectively, keeping each pair on one replica. All ticks keep
// their original worker, inputs and route. With V > 8 the next tick on the
// same worker is due at least V-8 slots later. Busy workers still miss slots.
// Allocate per window, counting only pairs with both members present. A tail
// of 4 or 8 slots has no pairs, 12 has just 3+11. Never borrow from the next
// window or synthesize an extra request.
type loadRigDocumentPairs [][2]loadRigDocumentAttempt

func newLoadRigDocumentPairs(slots int64) loadRigDocumentPairs {
	return make(loadRigDocumentPairs, 2*(slots/16)+max(0, slots%16/4-2))
}

func (pairs loadRigDocumentPairs) slot(tick int64) (int64, *loadRigDocumentAttempt) {
	if tick%4 != 3 {
		return tick, nil
	}
	index := 2*(tick/16) + (tick%8)/4
	if index >= int64(len(pairs)) {
		return tick, nil
	}
	side := (tick % 16) / 8
	return tick - 8*side, &pairs[index][side]
}

// Each worker writes only its own side. Read both sides after drain. Keep
// request paths private and count only positive overlap in client RoundTrip
// intervals (through response headers or error). This cannot establish that
// both writes reached the server or held any resources concurrently.
type loadRigDocumentAttempt struct {
	sent       bool
	start, end time.Time
	path       string
}

type loadRigDocumentAttemptKey struct{}

type loadRigPairTransport struct{ http.RoundTripper }

func (tr loadRigPairTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	attempt, _ := req.Context().Value(loadRigDocumentAttemptKey{}).(*loadRigDocumentAttempt)
	if attempt == nil {
		return tr.RoundTripper.RoundTrip(req)
	}
	attempt.path = req.URL.Path
	attempt.start = time.Now()
	resp, err := tr.RoundTripper.RoundTrip(req)
	attempt.end = time.Now()
	return resp, err
}

type loadRigDocumentPairCounts struct {
	Planned             int `json:"planned"`
	Sent                int `json:"sent"`
	Missed              int `json:"missed"`
	Late                int `json:"late"`
	Unobserved          int `json:"unobserved"`
	Overlap             int `json:"overlap"`
	SameDocument        int `json:"sameDocument"`
	SameDocumentOverlap int `json:"sameDocumentOverlap"`
}

func (pairs loadRigDocumentPairs) counts() *loadRigDocumentPairCounts {
	c := &loadRigDocumentPairCounts{Planned: len(pairs)}
	for _, pair := range pairs {
		a, b := pair[0], pair[1]
		if !a.sent || !b.sent {
			c.Missed++
			continue
		}
		c.Sent++
		if a.start.IsZero() || b.start.IsZero() || a.end.IsZero() || b.end.IsZero() {
			c.Unobserved++
			continue
		}
		same := a.path == b.path
		if same {
			c.SameDocument++
		}
		if !b.start.Before(a.end) || !a.start.Before(b.end) {
			c.Late++
		} else if !a.start.Before(a.end) || !b.start.Before(b.end) {
			c.Unobserved++
		} else {
			c.Overlap++
			if same {
				c.SameDocumentOverlap++
			}
		}
	}
	return c
}

func TestLoadRigMixedPairCounts(t *testing.T) {
	at := time.Now()
	a := loadRigDocumentAttempt{true, at, at.Add(time.Second), "a"}
	b := loadRigDocumentAttempt{true, a.end, a.end.Add(time.Second), "b"}
	c := loadRigDocumentAttempt{true, a.start, a.end, "b"}
	pairs := loadRigDocumentPairs{{a, b}, {b, a}, {a, {}}, {a, c}, {a, a}, {a, {sent: true}}}
	want := loadRigDocumentPairCounts{Planned: 6, Sent: 5, Missed: 1, Late: 2, Unobserved: 1, Overlap: 2, SameDocument: 1, SameDocumentOverlap: 1}
	if got := pairs.counts(); *got != want {
		t.Fatalf("pair counts %+v, want %+v", got, want)
	}
	for slots, count := range map[int64]int{0: 0, 4: 0, 8: 0, 12: 1, 16: 2, 20: 2, 180: 22} {
		if got := len(newLoadRigDocumentPairs(slots)); got != count {
			t.Fatalf("%d slots made %d pairs, want %d", slots, got, count)
		}
	}
}

func TestLoadRigMixedPairs(t *testing.T) {
	original := *loadRigMixedPairs
	defer func() { *loadRigMixedPairs = original }()
	*loadRigMixedPairs = true
	t.Setenv("FLOW_LOADRIG_MIX", "issue.update=3,document.update=1")
	ops := loadRigMix(t, loadRigOps())
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		const warmup, measured = 12 * interval, 20 * interval
		bases := []string{"http://127.0.0.1:8111", "http://127.0.0.1:8112"}
		admin := loadRigIdentity{ID: "a", Role: "admin"}
		ids := []loadRigIdentity{{ID: "m", Role: "member"}}
		var start time.Time
		var stall bool
		handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			slot := int(time.Since(start) / interval)
			if slot%4 == 3 {
				if (slot != 3 && slot != 7 && slot != 19) || req.URL.Path != "/api/documents/d" || req.URL.Host != [2]string{"127.0.0.1:8111", "127.0.0.1:8112"}[1-slot%8/4] {
					t.Errorf("unexpected document time or replica at slot %d", slot)
				}
				time.Sleep(interval / 2)
			} else if req.URL.Path != fmt.Sprintf("/api/issue-records/i%d", slot%9) {
				t.Errorf("issue moved to slot %d", slot)
			}
			// VU 2 must forfeit tick 11 if it is still busy at slot 3.
			if stall && slot == 2 {
				time.Sleep(2 * interval)
			}
		})
		tr := loadRigSnapshotTransport{"127.0.0.1:8111": handler, "127.0.0.1:8112": handler}
		d := &loadRigDriver{bases: bases, fixture: loadRigFixture{Workspace: "example", Admin: admin}, admin: loadRigClient(admin, bases, tr, 0), stats: map[string]*loadRigOpStats{}}
		create := func(i int, id loadRigIdentity, member bool) *loadRigVU {
			return &loadRigVU{index: i, identity: id, member: member, client: loadRigClient(id, bases, tr, 0), issues: []loadRigIssueRef{{ID: fmt.Sprintf("i%d", i)}}, documents: []loadRigRef{{ID: "d"}}}
		}
		r := newLoadRigMixedReplay(t, d, ops, ids, create, 9, 1, warmup, measured, interval, 17)
		run := func(duration time.Duration, warming bool) {
			start = time.Now()
			var wait sync.WaitGroup
			r.start(t.Context(), t.Context(), &wait, d, start, duration, warming)
			wait.Wait()
		}
		run(warmup, true)
		run(measured, false)
		for n, hashes := range []loadRigMixedHashes{r.Mixed.Warmup, r.Mixed.Measured} {
			pairs := n + 1
			want := loadRigDocumentPairCounts{Planned: pairs, Sent: pairs, Overlap: pairs, SameDocument: pairs, SameDocumentOverlap: pairs}
			if hashes.Planned != hashes.Sent || hashes.DocumentPairs == nil || *hashes.DocumentPairs != want {
				t.Fatal(r.markdown())
			}
		}
		stall = true
		run(measured, false)
		c := r.Mixed.Measured.DocumentPairs
		if c.Planned != 2 || c.Sent != 1 || c.Missed != 1 || c.Overlap != 1 || r.Measured["document.update"].Missed != 1 || r.Measured["issue.update"].Sent != 15 {
			t.Fatal(r.markdown())
		}
	})
}
