//go:build loadtest

package main

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"hash"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Fixed-rate diagnostic only. An HTTP success can still be a no-op.
var (
	loadRigMixedInterval = flag.Duration("loadrig.mixed-interval", 0, "time between fixed 3:1 issue.update and document.update attempts across all users (0 disables replay)")
	loadRigMixedSeed     = flag.Uint64("loadrig.mixed-seed", 1, "seed for mixed replay on identical restored fixtures")
)

type loadRigMixedDetails struct {
	paired         bool
	MemberSessions int                `json:"memberSessions"`
	Warmup         loadRigMixedHashes `json:"warmup"`
	Measured       loadRigMixedHashes `json:"measured"`
}

type loadRigMixedHashes struct {
	Planned       string                     `json:"plannedSHA256"`
	Sent          string                     `json:"sentSHA256"`
	DocumentPairs *loadRigDocumentPairCounts `json:"documentPairs,omitempty"`
}

func newLoadRigMixedReplay(t *testing.T, d *loadRigDriver, ops []loadRigOp, members []loadRigIdentity, newVU func(int, loadRigIdentity, bool) *loadRigVU, vus, sessions int, warmup, duration, interval time.Duration, seed uint64) *loadRigR4Replay {
	t.Helper()
	r := &loadRigR4Replay{Seed: seed, Interval: interval, Mixed: &loadRigMixedDetails{}}
	if interval <= 0 || duration <= 0 || warmup < 0 || r.slots(duration)%4 != 0 || r.slots(warmup)%4 != 0 {
		t.Fatal("mixed replay requires a positive interval and complete four-slot groups in each window")
	}
	if vus < 2 || len(members) == 0 || d.admin == nil || !loadRigProbeEndpoints(d.bases) || sessions < 0 || sessions > 16 {
		t.Fatal("mixed replay requires two local replicas, at least two users, an admin and up to 16 member sessions")
	}
	for _, op := range ops {
		if op.weight == 0 {
			continue
		}
		switch op.name {
		case "issue.update":
			r.ops[0] = op
		case "document.update":
			r.ops[1] = op
		default:
			t.Fatal("mixed replay requires MIX=issue.update=3,document.update=1")
		}
	}
	if r.ops[1].weight <= 0 || r.ops[0].weight != 3*r.ops[1].weight || math.IsInf(r.ops[0].weight, 0) {
		t.Fatal("mixed replay requires MIX=issue.update=3,document.update=1")
	}
	if sessions == 0 {
		sessions = 16
	}
	r.Mixed.MemberSessions = min(sessions, len(members), vus)
	r.Mixed.paired = *loadRigMixedPairs
	if r.Mixed.paired {
		if vus <= 8 {
			t.Fatal("paired mixed replay requires at least nine users")
		}
		d.admin.Transport = loadRigPairTransport{d.admin.Transport}
	}
	d.admin.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for i := range vus {
		vu := newVU(i, members[i%r.Mixed.MemberSessions], true)
		if len(vu.issues) == 0 || len(vu.documents) == 0 {
			t.Fatal("mixed replay needs both issue and document targets")
		}
		vu.client.CheckRedirect = d.admin.CheckRedirect
		if r.Mixed.paired {
			vu.client.Transport = loadRigPairTransport{vu.client.Transport}
		}
		r.users = append(r.users, vu)
	}
	r.Mixed.Warmup.Planned = r.mixedPlan(d, warmup, true)
	r.Mixed.Measured.Planned = r.mixedPlan(d, duration, false)
	return r
}

// The first document goes to replica 1. Each operation alternates by its
// own ordinal, so every complete group also has two requests per replica.
func loadRigMixedRoute(tick int64) (op, replica int64) {
	group := tick / 4
	if tick%4 == 3 {
		return 1, (group + 1) % 2
	}
	return 0, (tick - group) % 2
}

// Hash per worker, then combine in index order after drain. The tick binds
// each request to the global schedule even if responses finish out of order.
// Only fixture IDs are used for actor matching. Never include cookies or headers.
type loadRigMixedTrace struct{ hash.Hash }

func (r *loadRigR4Replay) newTraces(duration time.Duration, warming bool) []loadRigMixedTrace {
	traces := make([]loadRigMixedTrace, len(r.users))
	for i := range traces {
		traces[i].Hash = sha256.New()
		fmt.Fprintf(traces[i], "%d %d %d %t %d\n", r.Seed, r.Interval, duration, warming, i)
	}
	return traces
}

func (trace loadRigMixedTrace) record(tick int64, replica int, actor, method, path string, payload []byte) {
	fmt.Fprintf(trace, "%d %d %q %q %q %q\n", tick, replica, actor, method, path, payload)
}

func loadRigMixedDigest(traces []loadRigMixedTrace) string {
	all := sha256.New()
	for _, trace := range traces {
		all.Write(trace.Sum(nil))
	}
	return fmt.Sprintf("%x", all.Sum(nil))
}

// Build the expected digest outside both timed windows with private RNGs.
func (r *loadRigR4Replay) mixedPlan(d *loadRigDriver, duration time.Duration, warming bool) string {
	traces := r.newTraces(duration, warming)
	for tick := range r.slots(duration) {
		i := tick % int64(len(r.users))
		user := r.users[i]
		vu := loadRigVU{issues: user.issues, documents: user.documents, random: r.random(tick, warming)}
		op, replica := loadRigMixedRoute(tick)
		actor := user.identity.ID
		var path string
		var input map[string]any
		if op == 0 {
			id, patch := loadRigIssuePatch(&vu)
			path, input = "/api/issue-records/"+id, patch
		} else {
			id, patch := loadRigDocumentPatch(&vu)
			path, input = "/api/documents/"+id, patch
			if !workspaceAdminRole(user.identity.Role) {
				actor = d.fixture.Admin.ID
			}
		}
		payload, _ := json.Marshal(input)
		traces[i].record(tick, int(replica), actor, http.MethodPatch, path, payload)
	}
	return loadRigMixedDigest(traces)
}

func (r *loadRigR4Replay) mixedMarkdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n## Mixed diagnostic replay\n\nSeed %d, interval %s, member sessions %d. Sent counts include failed requests and do not establish committed writes. Compare only matching schedules without misses.\n", r.Seed, r.Interval, r.Mixed.MemberSessions)
	window := func(name string, counts loadRigR4Window, hashes loadRigMixedHashes) {
		fmt.Fprintf(&b, "\n### %s\n\nPlanned SHA-256 %s, sent SHA-256 %s.\n", name, hashes.Planned, hashes.Sent)
		if c := hashes.DocumentPairs; c != nil {
			fmt.Fprintf(&b, "\n- Document pairs planned/sent/missed %d/%d/%d, client overlap/late (disjoint)/unobserved %d/%d/%d, same document/same document overlapping %d/%d. Fingerprints use original tick IDs. Compare paired timing separately.", c.Planned, c.Sent, c.Missed, c.Overlap, c.Late, c.Unobserved, c.SameDocument, c.SameDocumentOverlap)
		}
		for _, op := range r.ops {
			c := counts[op.name]
			fmt.Fprintf(&b, "\n- %s planned/sent/missed %d/%d/%d", op.name, c.Planned, c.Sent, c.Missed)
			for i, replica := range c.ByReplica {
				fmt.Fprintf(&b, ", replica %d %d/%d/%d", i, replica.Planned, replica.Sent, replica.Missed)
			}
		}
		b.WriteString("\n")
	}
	window("Warmup", r.Warmup, r.Mixed.Warmup)
	window("Measured", r.Measured, r.Mixed.Measured)
	return b.String()
}

func TestLoadRigMixedReplay(t *testing.T) {
	original := *loadRigMixedPairs
	defer func() { *loadRigMixedPairs = original }()
	*loadRigMixedPairs = false
	t.Setenv("FLOW_LOADRIG_MIX", "issue.update=3,document.update=1")
	ops := loadRigMix(t, loadRigOps())
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		const duration = 8 * interval
		bases := []string{"http://127.0.0.1:8111", "http://127.0.0.1:8112"}
		admin := loadRigIdentity{ID: "a", Role: "admin", Token: "admin-secret"}
		ids := make([]loadRigIdentity, 20)
		for i := range ids {
			ids[i] = loadRigIdentity{ID: fmt.Sprint(i), Role: "member", Token: fmt.Sprintf("member-secret-%d", i)}
		}
		type trace [8]string
		run := func(slow bool) (trace, loadRigMixedHashes) {
			var seen trace
			var start time.Time
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if start.IsZero() {
					return
				}
				tick := int(time.Since(start) / interval)
				if tick >= len(seen) || seen[tick] != "" {
					t.Errorf("duplicate or late tick %d", tick)
					return
				}
				raw, _ := io.ReadAll(req.Body)
				seen[tick] = req.URL.String() + " " + string(raw)
				path, token := "/api/issue-records/i", ids[tick%2].Token
				if tick%4 == 3 {
					path, token = "/api/documents/d", admin.Token
				}
				cookie, err := req.Cookie(sessionCookieName)
				replica := [8]int{0, 1, 0, 1, 1, 0, 1, 0}[tick]
				if err != nil || cookie.Value != token || req.Method != http.MethodPatch || !strings.HasPrefix(req.URL.Path, path) || req.URL.Host != strings.TrimPrefix(bases[replica], "http://") {
					t.Errorf("wrong actor, operation or replica at tick %d", tick)
				}
				if tick == 0 {
					if slow {
						time.Sleep(2*interval + interval/2)
					}
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			})
			transport := loadRigSnapshotTransport{"127.0.0.1:8111": handler, "127.0.0.1:8112": handler}
			d := &loadRigDriver{bases: bases, fixture: loadRigFixture{Workspace: "example", Admin: admin}, admin: loadRigClient(admin, bases, transport, 0), stats: map[string]*loadRigOpStats{}}
			// Deliberately offset the ordinary admin round robin.
			d.nextBase.Store(1)
			create := func(i int, id loadRigIdentity, member bool) *loadRigVU {
				return &loadRigVU{index: i, identity: id, member: member, client: loadRigClient(id, bases, transport, 0), issues: []loadRigIssueRef{{ID: "i1"}, {ID: "i2"}}, documents: []loadRigRef{{ID: "d1"}, {ID: "d2"}}}
			}
			capped := newLoadRigMixedReplay(t, d, ops, ids, create, 20, 0, 0, duration, interval, 17)
			if capped.Mixed.MemberSessions != 16 || capped.users[16].identity.ID != ids[0].ID {
				t.Fatal("session limit not enforced")
			}
			var wait sync.WaitGroup
			capped.start(t.Context(), t.Context(), &wait, d, time.Now(), 0, true)
			wait.Wait()
			capped.start(t.Context(), t.Context(), &wait, d, time.Now(), duration, false)
			wait.Wait()
			if capped.Mixed.Warmup.Planned != capped.Mixed.Warmup.Sent || !strings.Contains(capped.markdown(), "replica 0 0/0/0, replica 1 0/0/0") {
				t.Fatal("empty warm-up did not report zero counts for both replicas")
			}
			r := newLoadRigMixedReplay(t, d, ops, ids, create, 2, 2, 4*interval, duration, interval, 17)
			r.start(t.Context(), t.Context(), &wait, d, time.Now(), 4*interval, true)
			wait.Wait()
			if len(d.stats) != 0 || r.Warmup["issue.update"].Sent != 3 || r.Warmup["document.update"].Sent != 1 || r.Mixed.Warmup.Planned != r.Mixed.Warmup.Sent {
				t.Fatal("warm-up counts or schedule mismatch")
			}
			start = time.Now()
			d.startAt.Store(start.UnixNano())
			r.start(t.Context(), t.Context(), &wait, d, start, duration, false)
			wait.Wait()
			missed := int64(0)
			if slow {
				missed++
			}
			issues, docs := r.Measured["issue.update"], r.Measured["document.update"]
			if issues.Planned != 6 || issues.Missed != missed || issues.Sent != 6-missed || docs.Planned != 2 || docs.Sent != 2 || docs.Missed != 0 || d.opStats("issue.update").codes[503] != 1 || d.nextBase.Load() != 1 {
				t.Fatal(r.markdown())
			}
			for replica := range 2 {
				want := loadRigR4Counts{Planned: 3, Sent: 3}
				if replica == 0 {
					want.Sent -= missed
					want.Missed += missed
				}
				if issues.ByReplica[replica] != want || docs.ByReplica[replica] != (loadRigR4Counts{Planned: 1, Sent: 1}) {
					t.Fatal(r.markdown())
				}
			}
			hashes := r.Mixed.Measured
			if hashes.Planned == "" || hashes.Planned == r.Mixed.Warmup.Planned || (hashes.Planned != hashes.Sent) != slow {
				t.Fatal("unexpected schedule fingerprints")
			}
			raw, err := json.Marshal(r)
			if err != nil || strings.Contains(string(raw)+r.markdown(), "secret") || strings.Contains(string(raw), "documentPairs") {
				t.Fatal("invalid or sensitive replay report")
			}
			return seen, hashes
		}
		full, a := run(false)
		stalled, b := run(true)
		full[2] = ""
		if full != stalled || a.Planned != b.Planned {
			t.Fatal("missed slot changed the schedule or subsequent requests")
		}
	})
}
