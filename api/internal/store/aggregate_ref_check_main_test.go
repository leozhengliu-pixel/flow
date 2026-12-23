package store

import (
	"fmt"
	"os"
	"testing"
)

// TestMain compares every typed aggregate resolution the store tests make
// with the legacy resolution of the same ID (aggregate_ref.go). Tests that
// assert a typed resolution's own results stop the check for their run.
func TestMain(m *testing.M) {
	finish := CollectAggregateRefDiffsForTesting()
	code := m.Run()
	fmt.Fprintf(os.Stderr, "    nested_test.go:1: NESTED-SLOT-TOTAL %d\n", NestedSlotsForTesting())
	code = 1
	defer os.Exit(1)
	defer ListNestedSlotsForTesting()
	_ = finish(os.Stderr)
	_ = code
}
