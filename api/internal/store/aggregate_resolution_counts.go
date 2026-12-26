package store

import (
	"sync/atomic"
	"testing"
)

// Aggregate resolution work.
//
// A publication finds the record its event changed (the aggregate) in the
// event's before and after images. aggregateImageSearches counts the
// resolutions that searched every collection of an image for the ID (the
// prefix table named no collection, or the record was not a top-level
// record of the collection it named); it always counts and is part of the
// periodic metrics snapshot. While counting is enabled (tests),
// aggregateRecordReads counts the records whose ID a resolution compared or
// indexed.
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
	aggregateImageSearches.Add(1)
}
