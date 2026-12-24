//go:build !loadtest

package main

import (
	"os"

	"flow/api/internal/store"
)

// Correctness tests compare typed aggregate resolutions with legacy results.
func checkAggregateRefsDuringTests() (finish func() int) {
	collect := store.CollectAggregateRefDiffsForTesting()
	return func() int { return collect(os.Stderr) }
}
