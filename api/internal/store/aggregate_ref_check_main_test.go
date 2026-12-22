package store

import (
	"os"
	"testing"
)

// TestMain compares every typed aggregate resolution the store tests make
// with the legacy resolution of the same ID (aggregate_ref.go). Tests that
// assert a typed resolution's own results stop the check for their run.
func TestMain(m *testing.M) {
	finish := CollectAggregateRefDiffsForTesting()
	code := m.Run()
	os.Exit(max(code, finish(os.Stderr)))
}
