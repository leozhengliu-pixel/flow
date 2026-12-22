//go:build loadtest

package store

import (
	"sync/atomic"
	"time"
)

// Elapsed offsets share the start of the existing route timer. Begin
// includes both obtaining a connection and starting a transaction.
type issueOpenCost struct {
	offsets [4]time.Duration
	n       int
}

func (c *issueOpenCost) mark(start time.Time) {
	c.offsets[c.n] = time.Since(start)
	c.n++
}

type loadRigIssueTotals struct {
	count  atomic.Int64
	stages [5]atomic.Int64
	ended  atomic.Int64
	openNS atomic.Int64
	useNS  atomic.Int64
}

var loadRigIssueSources = map[string]*loadRigIssueTotals{
	"resident": {}, "logical": {}, "sql": {}, "error": {},
}

func (c *issueOpenCost) finish(elapsed time.Duration, source string) {
	totals := loadRigIssueSources[source]
	var previous time.Duration
	for i, offset := range c.offsets[:c.n] {
		totals.stages[i].Add(int64(offset - previous))
		previous = offset
	}
	// For errors the last attempted stage includes releasing the read.
	totals.stages[c.n].Add(int64(elapsed - previous))
	totals.count.Add(1)
}

func loadRigIssueOpenCounters(result map[string]int64) {
	for source, totals := range loadRigIssueSources {
		hold := "issueHold." + source + "."
		result[hold+"count"] = totals.ended.Load()
		result[hold+"openNanos"] = totals.openNS.Load()
		result[hold+"useNanos"] = totals.useNS.Load()
		prefix := "issueOpen." + source + "."
		result[prefix+"count"] = totals.count.Load()
		for i, stage := range [...]string{"admit", "begin", "stamp", "installed", "policy"} {
			n := totals.stages[i].Load()
			result[prefix+stage+"Nanos"] = n
		}
	}
}

// Measure the snapshot lifetime after BeginTx returns, excluding pool wait.
// On cancellation the driver may have released its connection before End.
type issueHoldCost struct {
	start            time.Time
	beginAt, readyAt time.Duration
	source           string
}

func (h *issueHoldCost) begin(start time.Time, cost *issueOpenCost) {
	h.start, h.beginAt = start, cost.offsets[1]
}

func (h *issueHoldCost) opened(elapsed time.Duration, source string) {
	h.readyAt, h.source = elapsed, source
}

// Called exactly once by the owner that clears the transaction. Failed
// opens never expose a usable snapshot, so all their time is opening time.
func (h *issueHoldCost) end() {
	elapsed := time.Since(h.start)
	if h.source == "" {
		h.source, h.readyAt = "error", elapsed
	}
	totals := loadRigIssueSources[h.source]
	totals.openNS.Add(int64(h.readyAt - h.beginAt))
	totals.useNS.Add(int64(elapsed - h.readyAt))
	totals.ended.Add(1)
}
