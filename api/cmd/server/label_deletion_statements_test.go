package main

import (
	"fmt"
	"testing"
)

func TestLabelDeletionStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	rec := labelDeletionRecorder(t)
	for _, size := range labelDeletionSizes {
		t.Run(fmt.Sprint(size.projects), func(t *testing.T) {
			size.samples = 1
			f, db, ids := labelDeletionSeed(t, size)
			s := measureLabelDeletion(t, f, db, rec, ids[0], nil, size.projects)
			pages := (size.projects + 99) / 100
			for shape, want := range map[string]int{"length": pages, "body": pages, "update": size.projects} {
				if s.statements[shape] != want || s.rows[shape] != size.projects {
					t.Errorf("%s statements=%d rows=%d, want %d for %d projects", shape, s.statements[shape], s.rows[shape], want, size.projects)
				}
			}
		})
	}
}
