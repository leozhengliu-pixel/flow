//go:build loadtest

package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/store"
)

func TestLoadRigBuildReport(t *testing.T) {
	const ms = 1_000_000
	traces := []store.LoadRigBuildTrace{{PID: 20, From: 1, Until: 30 * ms, Spans: []store.LoadRigBuildSpan{
		{Slot: 1, ID: 1, Role: "discussion", Phase: "scan", Kind: "hold", Start: 5 * ms, End: 12 * ms},
		{Slot: 1, ID: 1, Role: "discussion", Phase: "normalize", Kind: "hold", Start: 12 * ms, End: 17 * ms},
		{Slot: 1, ID: 2, Role: "document", Kind: "wait", Start: 8 * ms, End: 18 * ms},
		{Slot: 1, ID: 3, Role: "document", Kind: "canceled", Start: 12 * ms, End: 16 * ms},
		{Slot: 1, ID: 4, Role: "peer", Kind: "waiting", Start: 17 * ms, End: 30 * ms},
		{Slot: 1, ID: 2, Role: "document", Phase: "delta", Kind: "active", Start: 18 * ms, End: 30 * ms},
		{Slot: 1, ID: 5, Role: "checkpoint", Kind: "busy", Start: 10 * ms, End: 10 * ms},
		{Slot: 1, ID: 6, Role: "checkpoint", Kind: "busy", Start: 20 * ms, End: 20 * ms},
		{Slot: 2, ID: 7, Role: "writer", Phase: "policy", Kind: "hold", Start: 11 * ms, End: 17 * ms},
	}}, {PID: 21, From: 1, Until: 30 * ms, Spans: []store.LoadRigBuildSpan{
		{Slot: 1, ID: 1, Role: "peer", Phase: "install", Kind: "hold", Start: 10 * ms, End: 20 * ms},
	}}}
	samples := []loadRigProcessMetrics{{PID: 20}, {PID: 21}}
	raw, md := loadRigBuildReport(traces, samples, samples, 10*ms, 20*ms)
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var report loadRigBuildContention
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	r := report.Replicas[0]
	if r.Status != "complete" || r.SlotNs != 15*ms || r.WaitNs != 15*ms || r.UnattributedNs != 2*ms ||
		r.Canceled != 1 || r.Busy != 1 || r.Active != 1 || r.Waiting != 1 || r.Clipped != 4 {
		t.Fatalf("unexpected totals %+v", r)
	}
	if r.LongestHold != 7*ms || r.HoldPeak.Phase != "normalize" || r.Longest.Phase != "policy" ||
		len(r.Ranking) != 3 || r.Ranking[0].WaitNs != 9*ms || r.Ranking[0].WorstNs != 5*ms ||
		r.Ranking[0].Offset != 2*ms || r.Ranking[0].OwnerID != 1 || r.Ranking[0].WaitID != 2 {
		t.Fatalf("missing attribution %+v", r)
	}
	if !strings.Contains(md, "| discussion | normalize | document | 9.000 | 5.000 | 2.000 | 1 | 1 | 2 |") ||
		!strings.Contains(md, "Longest hold 10.000 ms by peer #1") || len(report.Replicas[1].Ranking) != 0 {
		t.Fatal(md)
	}
	if r.Trace.Spans[0].Start != 5*ms || r.Trace.Spans[5].End != 30*ms {
		t.Fatal("clipping changed the raw history")
	}
}

func TestLoadRigBuildReportCoverage(t *testing.T) {
	samples := []loadRigProcessMetrics{{PID: 2}}
	trace := store.LoadRigBuildTrace{PID: 2, From: 1, Until: 21, Spans: []store.LoadRigBuildSpan{
		{Slot: 1, ID: 1, Role: "writer", Phase: "delta", Kind: "hold", Start: 2, End: 14},
		{Slot: 1, ID: 2, Role: "peer", Kind: "wait", Start: 5, End: 17},
	}}
	check := func(status string, last []loadRigProcessMetrics, traces ...store.LoadRigBuildTrace) loadRigBuildReplica {
		t.Helper()
		raw, _ := loadRigBuildReport(traces, samples, last, 2, 20)
		r := raw.(loadRigBuildContention).Replicas[0]
		if r.Status != status {
			t.Fatalf("wanted %q, got %+v", status, r)
		}
		return r
	}
	check("missing sample", samples)
	check("missing sample", nil, trace)
	check("missing sample", samples, store.LoadRigBuildTrace{})
	if r := check("PID mismatch", []loadRigProcessMetrics{{PID: 9}}, trace); r.WaitNs != 0 || len(r.Ranking) != 0 {
		t.Fatal("mixed processes")
	}
	trace.Lost, trace.Overflow = 3, 4
	if r := check("partial", samples, trace); r.UnattributedNs != 3 || r.Trace.Lost != 3 || r.Trace.Overflow != 4 {
		t.Fatal(r)
	}
	trace.Lost, trace.Overflow, trace.Until = 0, 0, 9
	if r := check("partial", samples, trace); r.WaitNs != 4 || r.UnattributedNs != 0 {
		t.Fatal(r)
	}
	trace.Until = 1
	check("missing window", samples, trace)
	trace.Until = 21
	trace.Spans = append(trace.Spans, store.LoadRigBuildSpan{Slot: 1, ID: 3, Role: "peer", Phase: "scan", Kind: "hold", Start: 5, End: 9})
	if r := check("ambiguous holds", samples, trace); r.UnattributedNs != 12 || len(r.Ranking) != 0 {
		t.Fatal("ambiguous owners must not receive credit")
	}
}

// Compare the range sums with an independent pairwise calculation over
// every possible integer interval, including endpoints and gaps.
func TestLoadRigBuildReportIntervals(t *testing.T) {
	trace := store.LoadRigBuildTrace{PID: 3, From: 1, Until: 30}
	for start := int64(3); start < 27; start += 3 {
		trace.Spans = append(trace.Spans, store.LoadRigBuildSpan{
			Slot: 1, ID: uint64(start), Role: "writer", Phase: "delta", Kind: "hold", Start: start, End: start + 2,
		})
	}
	holds := slices.Clone(trace.Spans)
	var total, blocked int64
	for a := int64(1); a <= 30; a++ {
		for b := a; b <= 30; b++ {
			trace.Spans = append(trace.Spans, store.LoadRigBuildSpan{
				Slot: 1, ID: uint64(100*a + b), Role: "peer", Kind: "wait", Start: a, End: b,
			})
			total += b - a
			for _, h := range holds {
				for i := a; i < b; i++ {
					if h.Start <= i && i < h.End {
						blocked++
					}
				}
			}
		}
	}
	slices.Reverse(trace.Spans)
	r := loadRigBuildReplica{Trace: trace}
	r.summarize(1, 30)
	if len(r.Ranking) != 1 || r.Ranking[0].WaitNs != blocked || r.Ranking[0].WorstNs != 2 ||
		r.WaitNs != total || r.UnattributedNs != total-blocked {
		t.Fatalf("expected wait %d blocked %d, got wait %d unattributed %d", total, blocked, r.WaitNs, r.UnattributedNs)
	}
}
