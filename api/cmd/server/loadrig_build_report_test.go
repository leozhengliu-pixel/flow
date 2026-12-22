//go:build loadtest

package main

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strings"

	"flow/api/internal/store"
)

type loadRigBuildContention struct {
	Start    int64                 `json:"start"`
	End      int64                 `json:"end"`
	Replicas []loadRigBuildReplica `json:"replicas"`
}

type loadRigBuildReplica struct {
	PID            int                     `json:"pid"`
	Status         string                  `json:"status"`
	Trace          store.LoadRigBuildTrace `json:"trace"`
	SlotNs         int64                   `json:"slotNs"`
	WaitNs         int64                   `json:"waitNs"`
	UnattributedNs int64                   `json:"unattributedNs"`
	Canceled       int                     `json:"canceled"`
	Busy           int                     `json:"busy"`
	Waiting        int                     `json:"waiting"`
	Active         int                     `json:"active"`
	Clipped        int                     `json:"clipped"`
	LongestHold    int64                   `json:"longestHoldNs"`
	Longest        store.LoadRigBuildSpan  `json:"longestPhase"`
	HoldPeak       store.LoadRigBuildSpan  `json:"longestHoldPeakPhase"`
	Ranking        []*loadRigBuildRank     `json:"ranking"`
}

type loadRigBuildRank struct {
	Owner   string `json:"owner"`
	Phase   string `json:"phase"`
	Waiter  string `json:"waiter"`
	WaitNs  int64  `json:"waitNs"`
	WorstNs int64  `json:"worstNs"`
	Slot    uint64 `json:"slot"`
	OwnerID uint64 `json:"ownerId"`
	WaitID  uint64 `json:"waitId"`
	Offset  int64  `json:"offsetNs"`
}

func loadRigBuildReport(traces []store.LoadRigBuildTrace, first, last []loadRigProcessMetrics, start, end int64) (any, string) {
	report := loadRigBuildContention{Start: start, End: end}
	var b strings.Builder
	b.WriteString("\n## Workspace build slots\n\nTimes cover the measured window. Occupancy sums slot time. Wait sums concurrent callers. Attribution measures overlap on the same slot. Loss counters cover the process lifetime.\n")
	for i := range max(len(traces), len(first), len(last)) {
		var t store.LoadRigBuildTrace
		if i < len(traces) {
			t = traces[i]
		}
		r := loadRigBuildReplica{PID: t.PID, Trace: t}
		switch {
		case t.PID <= 0 || i >= len(first) || i >= len(last) || first[i].PID <= 0 || last[i].PID <= 0:
			r.Status = "missing sample"
		case t.PID != first[i].PID || t.PID != last[i].PID:
			r.Status = "PID mismatch"
		case end <= start || t.Until <= t.From || t.Until <= start || t.From >= end:
			r.Status = "missing window"
		default:
			r.Status = "complete"
			if t.From > start || t.Until < end || t.Lost != 0 || t.Overflow != 0 {
				r.Status = "partial"
			}
			r.summarize(start, end)
		}
		r.markdown(&b, i, start)
		report.Replicas = append(report.Replicas, r)
	}
	return report, b.String()
}

type loadRigBuildSlot struct {
	holds []store.LoadRigBuildSpan
	waits map[string][]store.LoadRigBuildSpan
}

func (r *loadRigBuildReplica) summarize(start, end int64) {
	slots := make(map[uint64]*loadRigBuildSlot)
	for _, s := range r.Trace.Spans {
		if s.End < s.Start || s.ID == 0 || s.Slot == 0 {
			r.Status = "partial"
			continue
		}
		if s.Kind == "busy" {
			if start <= s.Start && s.Start < end {
				r.Busy++
			}
			continue
		}
		left, right := max(start, r.Trace.From, s.Start), min(end, r.Trace.Until, s.End)
		if left >= right {
			continue
		}
		if left != s.Start || right != s.End {
			r.Clipped++
		}
		slot := slots[s.Slot]
		if slot == nil {
			slot = &loadRigBuildSlot{waits: make(map[string][]store.LoadRigBuildSpan)}
			slots[s.Slot] = slot
		}
		switch s.Kind {
		case "hold", "active":
			if s.Kind == "active" || s.End > end {
				r.Active++
			}
			s.Start, s.End = left, right
			slot.holds = append(slot.holds, s)
		case "wait", "canceled", "waiting":
			if s.Kind == "waiting" || s.End > end {
				r.Waiting++
			} else if s.Kind == "canceled" {
				r.Canceled++
			}
			s.Start, s.End = left, right
			r.WaitNs += right - left
			slot.waits[s.Role] = append(slot.waits[s.Role], s)
		default:
			r.Status = "partial"
		}
	}
	r.UnattributedNs = r.WaitNs
	ranks := make(map[[3]string]*loadRigBuildRank)
	for _, slot := range slots {
		holds := slot.holds
		slices.SortFunc(holds, func(a, b store.LoadRigBuildSpan) int { return cmp.Compare(a.Start, b.Start) })
		// A slot cannot have simultaneous owners. Reject ambiguous histories
		// rather than charging a waiter twice for the same interval.
		overlap := false
		for i := 1; i < len(holds); i++ {
			if holds[i].Start < holds[i-1].End {
				overlap = true
				break
			}
		}
		if overlap {
			r.Status = "ambiguous holds"
			continue
		}
		var total int64
		var peak store.LoadRigBuildSpan
		for i, h := range holds {
			if i == 0 || h.ID != holds[i-1].ID {
				total, peak = 0, h
			}
			n := h.End - h.Start
			total += n
			r.SlotNs += n
			if n > peak.End-peak.Start {
				peak = h
			}
			if n > r.Longest.End-r.Longest.Start || n == r.Longest.End-r.Longest.Start && h.Start < r.Longest.Start {
				r.Longest = h
			}
			if total > r.LongestHold || total == r.LongestHold && peak.Start < r.HoldPeak.Start {
				r.LongestHold, r.HoldPeak = total, peak
			}
		}
		for _, waits := range slot.waits {
			attributeBuildWaits(holds, waits, func(h, w store.LoadRigBuildSpan, n, count int64) {
				key := [3]string{h.Role, h.Phase, w.Role}
				row := ranks[key]
				if row == nil {
					row = &loadRigBuildRank{Owner: h.Role, Phase: h.Phase, Waiter: w.Role}
					ranks[key] = row
					r.Ranking = append(r.Ranking, row)
				}
				row.WaitNs += n * count
				r.UnattributedNs -= n * count
				offset := max(h.Start, w.Start) - start
				if n > row.WorstNs || n == row.WorstNs && (offset < row.Offset || offset == row.Offset && w.ID < row.WaitID) {
					row.WorstNs, row.Slot, row.OwnerID, row.WaitID, row.Offset = n, h.Slot, h.ID, w.ID, offset
				}
			})
		}
	}
	slices.SortFunc(r.Ranking, func(a, b *loadRigBuildRank) int {
		return cmp.Or(cmp.Compare(b.WaitNs, a.WaitNs), cmp.Compare(a.Owner, b.Owner), cmp.Compare(a.Phase, b.Phase), cmp.Compare(a.Waiter, b.Waiter))
	})
}

// For each wait, only the first and last matching phases can be partial.
// Count whole interior phases with range additions. The farthest ending
// range seen so far supplies a real example for each nonempty phase.
// O(waits log holds + holds * fixed waiter roles) per slot after sorting.
func attributeBuildWaits(holds, waits []store.LoadRigBuildSpan, add func(store.LoadRigBuildSpan, store.LoadRigBuildSpan, int64, int64)) {
	type change struct {
		count int64
		until int
		wait  store.LoadRigBuildSpan
	}
	changes := make([]change, len(holds))
	for _, w := range waits {
		a := sort.Search(len(holds), func(i int) bool { return holds[i].End > w.Start })
		b := sort.Search(len(holds), func(i int) bool { return holds[i].Start >= w.End }) - 1
		if a > b {
			continue
		}
		h := holds[a]
		add(h, w, min(w.End, h.End)-max(w.Start, h.Start), 1)
		if a == b {
			continue
		}
		h = holds[b]
		add(h, w, min(w.End, h.End)-h.Start, 1)
		if a+1 < b {
			c := &changes[a+1]
			c.count++
			changes[b].count--
			if b > c.until || b == c.until && w.ID < c.wait.ID {
				c.until, c.wait = b, w
			}
		}
	}
	var active change
	for i, c := range changes {
		active.count += c.count
		if c.until > active.until {
			active.until, active.wait = c.until, c.wait
		}
		if active.count > 0 {
			add(holds[i], active.wait, holds[i].End-holds[i].Start, active.count)
		}
	}
}

func (r *loadRigBuildReplica) markdown(b *strings.Builder, index int, start int64) {
	fmt.Fprintf(b, "\n### Replica %d (PID %d, %s)\n\n", index, r.PID, r.Status)
	if r.Status != "complete" && r.Status != "partial" && r.Status != "ambiguous holds" {
		b.WriteString("No usable attribution.\n")
		return
	}
	fmt.Fprintf(b, "Occupancy %.3f ms, cumulative wait %.3f ms, unattributed %.3f ms. Canceled %d, busy %d, still waiting %d, still holding %d, clipped spans %d. Lost %d, overflow %d.\n",
		float64(r.SlotNs)/1e6, float64(r.WaitNs)/1e6, float64(r.UnattributedNs)/1e6, r.Canceled, r.Busy, r.Waiting, r.Active, r.Clipped, r.Trace.Lost, r.Trace.Overflow)
	if r.LongestHold > 0 {
		h, p := r.HoldPeak, r.Longest
		fmt.Fprintf(b, "\nLongest hold %.3f ms by %s #%d on slot %d. Its longest phase %s took %.3f ms at +%.3f ms. Longest phase overall %s #%d / %s took %.3f ms at +%.3f ms.\n",
			float64(r.LongestHold)/1e6, h.Role, h.ID, h.Slot, h.Phase, float64(h.End-h.Start)/1e6, float64(h.Start-start)/1e6,
			p.Role, p.ID, p.Phase, float64(p.End-p.Start)/1e6, float64(p.Start-start)/1e6)
	}
	if len(r.Ranking) > 0 {
		b.WriteString("\n| Holder | Phase | Waiter | Total wait ms | Worst ms | At +ms | Slot | Holder ID | Waiter ID |\n|---|---|---|---:|---:|---:|---:|---:|---:|\n")
		for _, row := range r.Ranking[:min(5, len(r.Ranking))] {
			fmt.Fprintf(b, "| %s | %s | %s | %.3f | %.3f | %.3f | %d | %d | %d |\n", row.Owner, row.Phase, row.Waiter,
				float64(row.WaitNs)/1e6, float64(row.WorstNs)/1e6, float64(row.Offset)/1e6, row.Slot, row.OwnerID, row.WaitID)
		}
	}
}
