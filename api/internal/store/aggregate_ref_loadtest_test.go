//go:build loadtest

package store

import "testing"

func TestLoadTestAggregateRefScope(t *testing.T) {
	if aggregateRefCheck.Load() != nil {
		t.Fatal("aggregate comparison is active in a load test")
	}
}
