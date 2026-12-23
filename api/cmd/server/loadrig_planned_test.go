//go:build loadtest

package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The same requests at the same times on every side, instead of users that
// send their next request when the last answer is in. The order, the targets,
// the inputs and the replica depend only on a request's place in the plan.
var loadRigPlannedRate = flag.String("loadrig.planned", "", "requests per minute of each operation, as name=count,... (empty: closed loop)")

// A user who still waits for an answer starts the next request late, at once
// after that answer. No request is left out.
const loadRigPlannedLate = 50 * time.Millisecond

type loadRigPlannedSlot struct {
	at time.Duration
	op loadRigOp
}

type loadRigPlannedStart struct {
	op  string
	due time.Time
	at  time.Time // zero: never started
}

type loadRigPlan struct {
	begin  time.Time
	users  [][]loadRigPlannedSlot
	mu     sync.Mutex
	starts []loadRigPlannedStart
}

func newLoadRigPlan(rate string, ops []loadRigOp, members []bool, length time.Duration) (*loadRigPlan, error) {
	type part struct {
		at float64
		op loadRigOp
	}
	p := &loadRigPlan{users: make([][]loadRigPlannedSlot, len(members))}
	// The rig keeps every operation it knows; those outside the mix weigh nothing.
	ops = slices.DeleteFunc(slices.Clone(ops), func(op loadRigOp) bool { return op.weight <= 0 })
	counts, total := map[string]int{}, 0
	for text := range strings.SplitSeq(rate, ",") {
		name, value, _ := strings.Cut(text, "=")
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 || counts[name] != 0 || !slices.ContainsFunc(ops, func(op loadRigOp) bool { return op.name == name }) {
			return nil, fmt.Errorf("planned rate %q: every operation of the mix once, with a positive count", text)
		}
		counts[name], total = n, total+n
	}
	if len(counts) != len(ops) || !slices.Contains(members, true) {
		return nil, fmt.Errorf("planned rate %q does not name the whole mix, or nobody may write", rate)
	}
	reader, writer := 0, 0
	for minute := 0; time.Duration(minute)*time.Minute < length; minute++ {
		random, parts := rand.New(rand.NewPCG(1, uint64(minute))), []part{}
		for _, op := range ops {
			for i := range counts[op.name] { // Spread evenly, not in bursts.
				parts = append(parts, part{(float64(i) + random.Float64()) / float64(counts[op.name]), op})
			}
		}
		slices.SortStableFunc(parts, func(a, b part) int { return cmp.Compare(a.at, b.at) })
		for i, part := range parts {
			next := &reader
			if part.op.write {
				for next = &writer; !members[*next%len(members)]; *next++ {
				}
			}
			at := time.Duration(minute)*time.Minute + time.Duration(i)*time.Minute/time.Duration(total)
			user := *next % len(members)
			*next++
			p.users[user] = append(p.users[user], loadRigPlannedSlot{at, part.op})
		}
	}
	return p, nil
}

func (p *loadRigPlan) run(ctx, runCtx context.Context, d *loadRigDriver, vu *loadRigVU) {
	slots := p.users[vu.index]
	for i, slot := range slots {
		due := p.begin.Add(slot.at)
		if !scalePause(runCtx, max(0, time.Until(due))) || runCtx.Err() != nil {
			p.mu.Lock()
			for _, left := range slots[i:] {
				p.starts = append(p.starts, loadRigPlannedStart{op: left.op.name, due: p.begin.Add(left.at)})
			}
			p.mu.Unlock()
			return
		}
		vu.random = rand.New(rand.NewPCG(uint64(vu.index)+2, uint64(slot.at)))
		p.mu.Lock()
		p.starts = append(p.starts, loadRigPlannedStart{slot.op.name, due, time.Now()})
		p.mu.Unlock()
		slot.op.run(ctx, d, vu)
	}
}

// report covers the requests that were due in the measured window. It is an
// entry without requests, so that the benchmark prints it like the others.
func (p *loadRigPlan) report(report map[string]any, from, to time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	codes, late := map[string]int64{}, []int64{}
	for _, start := range p.starts {
		if start.due.Before(from) || !start.due.Before(to) {
			continue
		}
		codes["planned."+start.op]++
		if start.at.IsZero() {
			codes["unsent."+start.op]++
			continue
		}
		by := start.at.Sub(start.due)
		late = append(late, by.Milliseconds())
		if by > loadRigPlannedLate {
			codes["late."+start.op]++
		}
	}
	slices.Sort(late)
	if n := len(late); n > 0 {
		codes["lateMs.p50"], codes["lateMs.p95"], codes["lateMs.max"] = late[n/2], late[n*95/100], late[n-1]
	}
	if ops, _ := report["ops"].(map[string]loadRigSummary); ops != nil {
		ops["planned"] = loadRigSummary{Codes: codes}
	}
}

func TestLoadRigPlan(t *testing.T) {
	var ran []string
	run := func(name string) func(context.Context, *loadRigDriver, *loadRigVU) {
		return func(ctx context.Context, _ *loadRigDriver, vu *loadRigVU) {
			ran = append(ran, fmt.Sprintf("%s %d %d", name, vu.index, vu.random.IntN(1e6)))
		}
	}
	ops := []loadRigOp{{name: "read", weight: 3, run: run("read")}, {name: "idle", run: run("idle")}, {name: "write", weight: 1, write: true, run: run("write")}}
	members := []bool{true, true, true, false}
	build := func() *loadRigPlan {
		p, err := newLoadRigPlan("read=90,write=30", ops, members, 2*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first, second := build(), build()
	counts := map[string]int{}
	for user, slots := range first.users {
		for i, slot := range slots {
			if other := second.users[user][i]; other.at != slot.at || other.op.name != slot.op.name {
				t.Fatal("two sides got different plans")
			}
			if slot.op.write && !members[user] {
				t.Error("a guest writes")
			}
			if slot.at < time.Minute {
				counts[slot.op.name]++
			}
		}
	}
	if counts["read"] != 90 || counts["write"] != 30 {
		t.Errorf("first minute %v", counts)
	}
	for _, rate := range []string{"read=90", "read=0,write=1", "read=1,write=1,other=1", "read=1,write=1,idle=1", "read=1,read=1"} {
		if _, err := newLoadRigPlan(rate, ops, members, time.Minute); err == nil {
			t.Errorf("accepted %q", rate)
		}
	}
	// Everything is overdue, so all requests start late and in order.
	for _, p := range []*loadRigPlan{first, second} {
		p.begin = time.Now().Add(-time.Hour)
		for user := range members {
			p.run(t.Context(), t.Context(), nil, &loadRigVU{index: user})
		}
	}
	if half := len(ran) / 2; half != 240 || !slices.Equal(ran[:half], ran[half:]) {
		t.Errorf("ran %d requests, or two sides sent different ones", len(ran))
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	left := build()
	left.begin = first.begin
	left.run(ended, ended, nil, &loadRigVU{index: 0})
	report := map[string]any{"ops": map[string]loadRigSummary{}}
	first.starts = append(first.starts, left.starts...)
	first.report(report, first.begin, first.begin.Add(time.Minute))
	got := report["ops"].(map[string]loadRigSummary)["planned"].Codes
	var unsent int64
	for _, slot := range left.users[0] {
		if slot.at < time.Minute {
			unsent++
		}
	}
	if got["late.read"] != 90 || got["late.write"] != 30 || got["unsent.read"]+got["unsent.write"] != unsent || got["planned.read"]+got["planned.write"] != 120+unsent {
		t.Errorf("report %v, unsent %d", got, unsent)
	}
}
