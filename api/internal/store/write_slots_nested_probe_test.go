package store

import "testing"

func TestAANestedSlotProbe(t *testing.T) {
	before := NestedSlotsForTesting()
	plantNestedLock()
	if NestedSlotsForTesting() != before+1 {
		t.Fatal("the detector missed a planted case")
	}
}
