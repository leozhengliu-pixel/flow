package store

import "testing"

// The comparison is process-wide. Call once on the sequential parent.
// Cleanup restores it after all subtests, including parallel children.
func useProductionAggregateLookups(t testing.TB) {
	t.Cleanup(CheckAggregateRefsForTesting(nil))
}
