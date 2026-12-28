package store

import "testing"

func TestCycleRolloverWork(t *testing.T) {
	index := &rolloverWorkIndex{
		prepare:  (*sqlTx).prepareRolloverActivities,
		retained: func(tx *sqlTx) bool { return tx.rolloverActivities != nil || tx.rolloverStored != nil },
	}
	for _, scenario := range []string{"merge-only", "mixed", "single-packet"} {
		t.Run(scenario, func(t *testing.T) { checkCycleRolloverWork(t, scenario, index) })
	}
}
