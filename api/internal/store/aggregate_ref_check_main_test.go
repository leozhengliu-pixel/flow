//go:build !loadtest

package store

import (
	"os"
	"testing"
)

// Correctness tests compare typed aggregate resolutions with legacy results.
func TestMain(m *testing.M) {
	finish := CollectAggregateRefDiffsForTesting()
	code := m.Run()
	os.Exit(max(code, finish(os.Stderr)))
}

func TestAggregateRefMeasurementScope(t *testing.T) {
	before := aggregateRefCheck.Load()
	if before == nil {
		t.Fatal("aggregate comparison is disabled for correctness tests")
	}
	t.Run("measurement", func(t *testing.T) {
		useProductionAggregateLookups(t)
		if aggregateRefCheck.Load() != nil {
			t.Error("aggregate comparison is active during measurement")
		}
		t.Run("child", func(t *testing.T) {
			t.Parallel()
			if aggregateRefCheck.Load() != nil {
				t.Error("aggregate comparison restored before child completed")
			}
		})
	})
	if aggregateRefCheck.Load() != before {
		t.Error("measurement did not restore the aggregate comparison")
	}
}
