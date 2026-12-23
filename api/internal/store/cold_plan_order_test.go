package store

import (
	"slices"
	"testing"
)

func TestColdPlanArrayOrder(t *testing.T) {
	state := &coldPublishState{records: map[string]map[string]coldPublishRecord{
		"projects": {"a": {order: 4}, "b": {order: -1}, "c": {order: 4}},
		"users":    {"a": {order: 1}, "b": {order: 1}, "c": {order: 1}},
	}}
	plan := &coldPublishPlan{before: make(map[string][]string)}
	before := state.records["projects"]
	order := plan.arrayOrder(state, "projects")
	if !slices.Equal(order, []string{"b", "a", "c"}) || !slices.Equal(plan.arrayOrder(state, "users"), []string{"a", "b", "c"}) {
		t.Fatal("project and user recovery order mixed")
	}
	if &plan.arrayOrder(state, "projects")[0] != &order[0] {
		t.Fatal("sorted an immutable snapshot twice")
	}
	for _, tc := range []struct {
		after map[string]coldPublishRecord
		reuse bool
	}{
		{map[string]coldPublishRecord{"a": {order: 4, version: 9}, "b": {order: -1}, "c": {order: 4}}, true},
		{map[string]coldPublishRecord{"a": {order: 4}, "b": {order: 5}, "c": {order: 4}}, false},
		{map[string]coldPublishRecord{"a": {order: 4}, "d": {order: -1}, "c": {order: 4}}, false},
		{nil, false},
	} {
		old, next := coldPublishOrdersFrom(order, before, tc.after, false)
		if &old[0] != &order[0] || (len(next) > 0 && &next[0] == &old[0]) != tc.reuse {
			t.Fatalf("incorrect reuse for %v", tc.after)
		}
		if !slices.Equal(old, coldPublishRecoveryOrder(before, false)) || !slices.Equal(next, coldPublishRecoveryOrder(tc.after, false)) {
			t.Fatal("patch order diverged from recovery")
		}
	}
	for _, name := range []string{"projects", "users"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			other := &coldPublishPlan{before: make(map[string][]string)}
			snapshot := &coldPublishState{records: map[string]map[string]coldPublishRecord{"projects": state.records[name]}}
			got := other.arrayOrder(snapshot, "projects")
			if &got[0] == &order[0] || !slices.Equal(got, coldPublishRecoveryOrder(state.records[name], false)) {
				t.Fatal("order leaked between concurrent plans")
			}
		})
	}
}
