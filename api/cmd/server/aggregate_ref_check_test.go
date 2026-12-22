package main

import (
	"os"

	"flow/api/internal/store"
)

// checkAggregateRefsDuringTests compares every typed aggregate resolution
// the API tests make with the legacy resolution of the same ID. A typed
// event whose aggregate is not the record its kind names fails the run.
func checkAggregateRefsDuringTests() (finish func() int) {
	collect := store.CollectAggregateRefDiffsForTesting()
	return func() int { return collect(os.Stderr) }
}
