//go:build loadtest

package main

import (
	"net/http"
	"sync/atomic"
	"time"
)

// The ready time belongs to one attempt. A retry has its own snapshot.
// All subsequent timestamps stay local to the detail handler.
type issueDetailStart struct{ ready time.Time }

type issueDetailCost struct {
	start   time.Time
	offsets [3]time.Duration
	next    int
}

var issueDetailTotals struct {
	count  atomic.Int64
	total  atomic.Int64
	stages [4]atomic.Int64
}

func startIssueDetail() issueDetailStart { return issueDetailStart{ready: time.Now()} }

func measureIssueDetail(r *http.Request) issueDetailCost {
	var cost issueDetailCost
	if read, ok := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); ok && read != nil {
		cost.start = read.detail.ready
		cost.mark()
	}
	return cost
}

func (c *issueDetailCost) mark() {
	if !c.start.IsZero() {
		c.offsets[c.next] = time.Since(c.start)
		c.next++
	}
}

// Only attempts reaching the end of projection are comparable. Delivery
// checks (including reauthorization) happen after releasing the snapshot.
func (c *issueDetailCost) finish() {
	if c.next != len(c.offsets) {
		return
	}
	elapsed := time.Since(c.start)
	var prev time.Duration
	for i, offset := range c.offsets {
		issueDetailTotals.stages[i].Add(int64(offset - prev))
		prev = offset
	}
	issueDetailTotals.stages[len(c.offsets)].Add(int64(elapsed - prev))
	issueDetailTotals.total.Add(int64(elapsed))
	issueDetailTotals.count.Add(1)
}

func loadRigIssueDetailCounters(counters map[string]int64) {
	for i, stage := range [...]string{"beforeHandler", "query", "record", "projection"} {
		counters["issueDetail."+stage+"Nanos"] = issueDetailTotals.stages[i].Load()
	}
	counters["issueDetail.totalNanos"] = issueDetailTotals.total.Load()
	counters["issueDetail.count"] = issueDetailTotals.count.Load()
}
