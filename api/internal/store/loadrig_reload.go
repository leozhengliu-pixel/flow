//go:build loadtest

package store

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
)

// Per-process totals only. A metric name must never contain an error string,
// record key or workspace. Distinguish the builder from its queued followers.
var loadRigDeltaRefusals sync.Map // finite lane and reason pairs -> *atomic.Int64

func init() {
	observeDeltaRefusal = func(err error, peer, writer bool) {
		if !errors.Is(err, errColdPublishInexact) {
			return
		}
		lane := "ordinary"
		if peer {
			lane = "peer"
		} else if writer {
			lane = "writer"
		}
		reason := "other"
		switch strings.TrimPrefix(err.Error(), errColdPublishInexact.Error()+": ") {
		case "unsettled project journal":
			reason = "unsettled"
		case "project journal boundary changed":
			reason = "boundary"
		case "project journal outside window":
			reason = "window"
		case "project baseline changed":
			reason = "base"
		case "project journal gap":
			reason = "gap"
		case "incomplete project change":
			reason = "entry"
		case "unreported project children", "missing project child version", "ambiguous project child version":
			reason = "child"
		case "unverified compact source", "unverified peer boundary":
			reason = "source"
		case "project change at unchanged revision", "unproven permission epoch":
			reason = "epoch"
		case "manifest presence changed", "noncanonical project layout", "invalid project directory":
			reason = "layout"
		case "journal generation changed":
			reason = "generation"
		case "installed items", "installed item key", "duplicate installed key", "missing normalized row":
			reason = "shape"
		}
		value, _ := loadRigDeltaRefusals.LoadOrStore("delta."+lane+"."+reason, new(atomic.Int64))
		value.(*atomic.Int64).Add(1)
	}
}

// Only fixed stage names, never request data. Counts attempts, including
// warmup and drain, independently of the driver's measured HTTP responses.
func countCommentRefusal(stage string) {
	value, _ := loadRigDeltaRefusals.LoadOrStore("commentRefusal."+stage, new(atomic.Int64))
	value.(*atomic.Int64).Add(1)
}

func loadRigDeltaCounters(counters map[string]int64) {
	loadRigIssueOpenCounters(counters)
	loadRigDeltaRefusals.Range(func(k, v any) bool {
		counters[k.(string)] = v.(*atomic.Int64).Load()
		return true
	})
}
