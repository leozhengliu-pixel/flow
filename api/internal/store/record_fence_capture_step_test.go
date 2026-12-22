package store

import "testing"

func TestLockedRecordAdvanced(t *testing.T) {
	for _, tc := range []struct {
		driver              string
		app, triggers, dual bool
	}{
		{"mysql", false, false, false},
		{"mysql", false, true, false},
		{"mysql", true, false, false},
		{"mysql", true, true, true},
		{"sqlite", true, true, false},
		{"postgres", true, true, false},
	} {
		tx := &sqlTx{dialect: tc.driver, database: &sqlDatabase{}}
		tx.database.appCapture.Store(tc.app)
		tx.database.captureTriggers.Store(tc.triggers)
		for _, step := range []int64{-1, 0, 1, 2, 3} {
			if got, want := tx.lockedRecordAdvanced(7, 7+step), step == 1 || step == 2 && tc.dual; got != want {
				t.Errorf("%+v step %d got %v", tc, step, got)
			}
		}
		if tx.lockedRecordAdvanced(0, 1) || tx.lockedRecordAdvanced(1<<63-1, -1<<63) {
			t.Errorf("%+v accepted absent or wrapped version", tc)
		}
	}
}
