package store

import (
	"sync/atomic"
	"testing"
)

// Tests count ID comparisons and whole-image searches during publication.
// The server tests use the same observer as the store tests.
var (
	aggregateImageSearches atomic.Int64
	aggregateCounting      atomic.Bool
	aggregateRecordReads   atomic.Int64
)

// AggregateResolutionCounts is the aggregate resolution work since counting
// began (tests).
type AggregateResolutionCounts struct {
	RecordReads, ImageSearches int64
}

// CountAggregateResolutionForTesting turns the record counter on and
// returns a function that reads both counters relative to this call.
func CountAggregateResolutionForTesting() func() AggregateResolutionCounts {
	if !testing.Testing() {
		return func() AggregateResolutionCounts { return AggregateResolutionCounts{} }
	}
	aggregateCounting.Store(true)
	reads, searches := aggregateRecordReads.Load(), aggregateImageSearches.Load()
	return func() AggregateResolutionCounts {
		return AggregateResolutionCounts{RecordReads: aggregateRecordReads.Load() - reads, ImageSearches: aggregateImageSearches.Load() - searches}
	}
}

func countAggregateRecords(n int) {
	if testing.Testing() && aggregateCounting.Load() {
		aggregateRecordReads.Add(int64(n))
	}
}

func countAggregateImageSearch() {
	if testing.Testing() && aggregateCounting.Load() {
		aggregateImageSearches.Add(1)
	}
}
