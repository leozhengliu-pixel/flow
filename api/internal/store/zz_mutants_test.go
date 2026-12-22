package store

import (
	"fmt"
	"testing"
)

// Each test runs once with every fix (0) and once per mutant that must break it.
func TestZZMutants(t *testing.T) {
	for _, item := range []struct {
		mutant int32
		name   string
		run    func(*testing.T)
	}{
		{0, "TestDeleteProjectWithOverlongID", TestDeleteProjectWithOverlongID},
		{0, "TestLockRecordRowsKeyValidity", TestLockRecordRowsKeyValidity},
		{0, "TestScopedCommitOutcomeMarksWorkspace", TestScopedCommitOutcomeMarksWorkspace},
		{15, "TestDeleteProjectWithOverlongID", TestDeleteProjectWithOverlongID},
		{15, "TestLockRecordRowsKeyValidity", TestLockRecordRowsKeyValidity},
		{16, "TestScopedCommitOutcomeMarksWorkspace", TestScopedCommitOutcomeMarksWorkspace},
	} {
		t.Run(fmt.Sprintf("m%d-%s", item.mutant, item.name), func(t *testing.T) {
			ZZMutant.Store(item.mutant)
			defer ZZMutant.Store(0)
			item.run(t)
		})
	}
}
