package main

import "testing"

func TestDetailReferenceStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	f := seedDetailReferences(t, 10, 202, 4)
	rec := detailRecorder(t)
	for path, ids := range f.links {
		stats, _, _, _ := f.measureDetail(t, rec, scaleSmallReadRequest(f.scalePlatformFixture, path), true)
		for _, group := range []string{"preflight", "links"} {
			pages := (len(ids) + 99) / 100
			if stats.count[group] != pages || stats.keys[group] > 100 || stats.keyBytes[group] > 16<<10 {
				t.Errorf("%s %s: %d statements, want %d pages, largest %d keys / %d bytes", path, group, stats.count[group], pages, stats.keys[group], stats.keyBytes[group])
			}
		}
	}
	for _, n := range []int{5, 50} {
		f.measureDetail(t, rec, f.batch(t, n), true)
	}
}
