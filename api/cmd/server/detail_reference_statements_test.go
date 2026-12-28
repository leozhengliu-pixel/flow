package main

import "testing"

func TestDetailReferenceStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	f := seedDetailReferences(t, 10, 203, 4)
	for path, ids := range f.links {
		stats := f.observeDetail(t, path)
		for _, group := range []string{"preflight", "links"} {
			pages := (len(ids) + 99) / 100
			if stats.count[group] != pages || stats.keys[group] > 100 || stats.keyBytes[group] > 16<<10 {
				t.Errorf("%s %s: %d statements, want %d pages, largest %d keys / %d bytes", path, group, stats.count[group], pages, stats.keys[group], stats.keyBytes[group])
			}
		}
	}
}
