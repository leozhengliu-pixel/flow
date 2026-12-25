//go:build loadtest

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// An independent, fixed-rate diagnostic. Keep probe failures and programme
// gate results in their own runs. The mix uses the normal request builders,
// including issue.update's priority selection (an HTTP success can be a no-op).
var (
	loadRigR4Interval = flag.Duration("loadrig.r4-interval", 0, "time between alternating issue.update and project.progress attempts across all users (0 disables replay)")
	loadRigR4Seed     = flag.Uint64("loadrig.r4-seed", 1, "seed for R4 replay on identical restored fixtures")
)

type loadRigR4Replay struct {
	Seed     uint64               `json:"seed"`
	Interval time.Duration        `json:"intervalNs"`
	Warmup   loadRigR4Window      `json:"warmup"`
	Measured loadRigR4Window      `json:"measured"`
	Mixed    *loadRigMixedDetails `json:"mixed,omitempty"`

	ops   [2]loadRigOp
	users []*loadRigVU
}

type loadRigR4Window map[string]*loadRigR4Counts

type loadRigR4Counts struct {
	Planned   int64               `json:"planned"`
	Sent      int64               `json:"sent"`
	Missed    int64               `json:"missed"`
	ByReplica *[2]loadRigR4Counts `json:"byReplica,omitempty"`
}

func (c *loadRigR4Counts) add(other loadRigR4Counts) {
	c.Planned += other.Planned
	c.Sent += other.Sent
	c.Missed += other.Missed
	if other.ByReplica != nil {
		if c.ByReplica == nil {
			c.ByReplica = new([2]loadRigR4Counts)
		}
		for i, replica := range other.ByReplica {
			c.ByReplica[i].add(replica)
		}
	}
}

func (r *loadRigR4Replay) slots(duration time.Duration) int64 {
	if duration <= 0 {
		return 0
	}
	return int64((duration-1)/r.Interval) + 1
}

func (r *loadRigR4Replay) random(tick int64, warming bool) *rand.Rand {
	stream := uint64(tick) << 1
	if warming {
		stream++
	}
	return rand.New(rand.NewPCG(r.Seed, stream))
}

func newLoadRigR4Replay(t *testing.T, d *loadRigDriver, ops []loadRigOp, members []loadRigIdentity, newVU func(int, loadRigIdentity, bool) *loadRigVU, vus int, duration, interval time.Duration, seed uint64) *loadRigR4Replay {
	t.Helper()
	r := &loadRigR4Replay{Seed: seed, Interval: interval}
	if r.Interval <= 0 || r.Interval >= duration || vus < 2 || len(members) == 0 || len(d.fixture.Projects) == 0 || !loadRigProbeEndpoints(d.bases) {
		t.Fatal("R4 replay requires two local replicas, members, projects, at least two users and a positive interval shorter than the run")
	}
	for _, op := range ops {
		if op.weight == 0 {
			continue
		}
		switch op.name {
		case "issue.update":
			r.ops[0] = op
		case "project.progress":
			r.ops[1] = op
		default:
			t.Fatal("R4 replay requires MIX=issue.update=1,project.progress=1")
		}
	}
	if r.ops[0].weight != 1 || r.ops[1].weight != 1 {
		t.Fatal("R4 replay requires MIX=issue.update=1,project.progress=1")
	}
	for i := range vus {
		vu := newVU(i, members[i%len(members)], true)
		vu.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		r.users = append(r.users, vu)
	}
	return r
}

// Each VU has a single worker and owns its counters until drain. A slow
// response forfeits every slot whose scheduled start it crossed. The next
// operation's target and input depend on its absolute tick, never on which
// previous calls finished or how many random numbers they consumed.
func (r *loadRigR4Replay) start(ctx, window context.Context, wait *sync.WaitGroup, d *loadRigDriver, start time.Time, duration time.Duration, warming bool) {
	counts := make([][2]loadRigR4Counts, len(r.users))
	end := start.Add(duration)
	slots := r.slots(duration)
	var traces []loadRigMixedTrace
	var pairs loadRigDocumentPairs
	if r.Mixed != nil {
		traces = r.newTraces(duration, warming)
		if r.Mixed.paired {
			pairs = newLoadRigDocumentPairs(slots)
		}
	}
	var workers sync.WaitGroup
	for i, vu := range r.users {
		workers.Go(func() {
			var finished time.Time
			for tick := int64(i); tick < slots; tick += int64(len(r.users)) {
				due, attempt := pairs.slot(tick)
				at := start.Add(time.Duration(due) * r.Interval)
				// Alternate the writing and reading replicas after each pair.
				op, replica := tick%2, (tick/2+tick%2)%2
				if r.Mixed != nil {
					op, replica = loadRigMixedRoute(tick)
				}
				c := &counts[i][op]
				c.Planned++
				c.Missed++
				if r.Mixed != nil {
					if c.ByReplica == nil {
						c.ByReplica = new([2]loadRigR4Counts)
					}
					c.ByReplica[replica].Planned++
					c.ByReplica[replica].Missed++
				}
				if finished.After(at) || window.Err() != nil {
					continue
				}
				if delay := time.Until(at); delay > 0 && !scalePause(window, delay) {
					continue
				}
				until := at.Add(r.Interval)
				if end.Before(until) {
					until = end
				}
				if !time.Now().Before(until) || window.Err() != nil {
					continue
				}
				vu.base = d.bases[replica]
				vu.random = r.random(tick, warming)
				vu.replaySlot = &loadRigR4Slot{until: until, counts: c}
				if r.Mixed != nil {
					vu.replaySlot.tick, vu.replaySlot.trace = tick, &traces[i]
					vu.replaySlot.replica = &c.ByReplica[replica]
				}
				requestCtx := ctx
				if attempt != nil {
					vu.replaySlot.attempt = attempt
					requestCtx = context.WithValue(ctx, loadRigDocumentAttemptKey{}, attempt)
				}
				r.ops[op].run(requestCtx, d, vu)
				finished = time.Now()
			}
		})
	}
	wait.Go(func() {
		workers.Wait()
		result := loadRigR4Window{}
		for index, op := range r.ops {
			c := &loadRigR4Counts{}
			if r.Mixed != nil {
				c.ByReplica = new([2]loadRigR4Counts)
			}
			for _, user := range counts {
				c.add(user[index])
			}
			result[op.name] = c
		}
		if r.Mixed != nil {
			hashes := &r.Mixed.Measured
			if warming {
				hashes = &r.Mixed.Warmup
			}
			hashes.Sent = loadRigMixedDigest(traces)
			if r.Mixed.paired {
				hashes.DocumentPairs = pairs.counts()
			}
		}
		if warming {
			r.Warmup = result
			if delay := time.Until(end); delay > 0 {
				scalePause(window, delay)
			}
		} else {
			r.Measured = result
		}
	})
}

type loadRigR4Slot struct {
	until   time.Time
	counts  *loadRigR4Counts
	replica *loadRigR4Counts
	tick    int64
	trace   *loadRigMixedTrace
	attempt *loadRigDocumentAttempt
}

// Count starts at client.Do, even on HTTP or transport failure. A late
// worker or request construction error leaves the attempt marked missed.
func (s *loadRigR4Slot) start(began time.Time) bool {
	if !began.Before(s.until) {
		return false
	}
	if s.attempt != nil {
		s.attempt.sent = true
	}
	s.counts.Sent++
	s.counts.Missed--
	if s.replica != nil {
		s.replica.Sent++
		s.replica.Missed--
	}
	return true
}

func (r *loadRigR4Replay) markdown() string {
	if r.Mixed != nil {
		return r.mixedMarkdown()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n## R4 diagnostic replay\n\nSeed %d, interval %s. Sent counts include failed requests. Compare only matching schedules without missed slots.\n", r.Seed, r.Interval)
	for _, op := range r.ops {
		a, m := r.Warmup[op.name], r.Measured[op.name]
		fmt.Fprintf(&b, "\n- %s planned/sent/missed, warmup %d/%d/%d, measured %d/%d/%d", op.name, a.Planned, a.Sent, a.Missed, m.Planned, m.Sent, m.Missed)
	}
	return b.String() + "\n"
}

func TestLoadRigProjectProgress(t *testing.T) {
	ops := loadRigOps()
	found := false
	for _, op := range ops {
		if op.name == "project.progress" {
			found = true
			if op.weight != 0 || op.write || op.admin {
				t.Fatalf("progress read must be opt-in for ordinary sessions")
			}
		}
	}
	if !found || loadRigRequests["project.progress"] != loadRigRequests["probe.progress"] {
		t.Fatal("missing project progress operation or route")
	}
	t.Setenv("FLOW_LOADRIG_MIX", "project.progress=1")
	for _, op := range loadRigMix(t, ops) {
		if (op.weight > 0) != (op.name == "project.progress") {
			t.Fatalf("unexpected weight for %s", op.name)
		}
	}
}

func TestLoadRigR4Replay(t *testing.T) {
	t.Setenv("FLOW_LOADRIG_MIX", "issue.update=1,project.progress=1")
	ops := loadRigMix(t, loadRigOps())
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		const duration = 8 * interval
		bases := []string{"http://127.0.0.1:8111", "http://127.0.0.1:8112"}
		ids := []loadRigIdentity{{Token: "writer"}, {Token: "reader"}}
		type trace [8]string
		run := func(slow bool) trace {
			var seen trace
			var start time.Time
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if start.IsZero() { // Warm-up uses the same driver, outside the window.
					w.WriteHeader(http.StatusOK)
					return
				}
				slot := int(time.Since(start) / interval)
				if slot >= len(seen) || seen[slot] != "" {
					t.Errorf("duplicate or late request at tick %d", slot)
					return
				}
				var input string
				if req.Body != nil {
					raw, _ := io.ReadAll(req.Body)
					input = string(raw)
				}
				cookie, err := req.Cookie(sessionCookieName)
				if err != nil || cookie.Value != ids[slot%2].Token || req.Header.Get("X-Workspace-Key") != "example" {
					t.Error("wrong user or workspace")
				}
				seen[slot] = req.Method + " " + req.URL.String() + " " + input
				if slot == 0 {
					if slow {
						time.Sleep(2*interval + interval/2)
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusOK)
			})
			transport := loadRigSnapshotTransport{"127.0.0.1:8111": handler, "127.0.0.1:8112": handler}
			f := loadRigFixture{Workspace: "example", Issues: []loadRigIssueRef{{ID: "i1"}, {ID: "i2"}}, Projects: []loadRigRef{{ID: "p1"}, {ID: "p2"}}}
			d := &loadRigDriver{fixture: f, bases: bases, stats: map[string]*loadRigOpStats{}}
			create := func(index int, id loadRigIdentity, member bool) *loadRigVU {
				return &loadRigVU{index: index, client: loadRigClient(id, bases, transport, 0), issues: f.Issues, projects: f.Projects}
			}
			r := newLoadRigR4Replay(t, d, ops, ids, create, 2, duration, interval, 17)
			var wait sync.WaitGroup
			r.start(t.Context(), t.Context(), &wait, d, time.Now(), 2*interval, true)
			wait.Wait()
			if len(d.stats) > 0 || r.Warmup["issue.update"].Sent != 1 || r.Warmup["project.progress"].Sent != 1 {
				t.Fatal("warm-up counts leaked into measurement")
			}
			start = time.Now()
			d.startAt.Store(start.UnixNano())
			r.start(t.Context(), t.Context(), &wait, d, start, duration, false)
			wait.Wait()
			writes := loadRigR4Counts{Planned: 4, Sent: 4}
			if slow {
				writes.Sent--
				writes.Missed++
			}
			if *r.Measured["issue.update"] != writes || *r.Measured["project.progress"] != (loadRigR4Counts{Planned: 4, Sent: 4}) {
				t.Fatal(r.markdown())
			}
			if d.opStats("issue.update").codes[503] != 1 || d.opStats("issue.update").count != writes.Sent || d.opStats("project.progress").count != 4 {
				t.Fatal("failed request or attempt count lost")
			}
			return seen
		}
		full, stalled := run(false), run(true)
		for i, request := range full {
			if i == 2 {
				if stalled[i] != "" {
					t.Fatal("busy user caught up a missed tick")
				}
			} else if request != stalled[i] {
				t.Fatalf("missed tick changed later input or routing at tick %d", i)
			}
			base := bases[(i/2+i%2)%2]
			if i%2 == 0 {
				if !strings.HasPrefix(request, "PATCH "+base+"/api/issue-records/i") || !strings.Contains(request, `{"priority":`) {
					t.Fatalf("wrong issue request at tick %d", i)
				}
			} else if !strings.HasPrefix(request, "GET "+base+"/api/projects/p") || !strings.HasSuffix(request, "/progress-history?limit=1 ") {
				t.Fatalf("wrong progress request at tick %d", i)
			}
		}
	})
}
