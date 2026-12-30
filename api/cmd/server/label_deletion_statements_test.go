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
			for shape, want := range map[string]int{"length": pages, "body": pages, "update": pages} {
				if s.statements[shape] != want || s.rows[shape] != size.projects {
					t.Errorf("%s statements=%d rows=%d, want %d for %d projects", shape, s.statements[shape], s.rows[shape], want, size.projects)
				}
			}
		})
	}
}

func TestLabelDeletionCatalogStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	rec := labelDeletionRecorder(t)
	for _, size := range labelDeletionSizes {
		t.Run(fmt.Sprint(size.projects), func(t *testing.T) {
			// Four labels survive, giving ten distinct relations per project.
			size.samples = 5
			f, db, ids := labelDeletionSeed(t, size)
			s := measureLabelDeletion(t, f, db, rec, ids[0], ids[1:], size.projects)
			groups, inserts := 10, 10
			if size.projects == 2500 {
				// The first journal page also contains the deleted label.
				// 78 groups of 31 or 32 projects, then five projects.
				groups, inserts = 79, 235
			}
			for shape, want := range map[string]int{"catalog": groups, "clearRelations": groups, "relations": inserts} {
				rows := size.projects
				if shape == "relations" {
					rows *= 10
				}
				if s.statements[shape] != want || s.rows[shape] != rows {
					t.Errorf("%s statements=%d rows=%d, want %d and %d", shape, s.statements[shape], s.rows[shape], want, rows)
				}
			}
		})
	}
}
