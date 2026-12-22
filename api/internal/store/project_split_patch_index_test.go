package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Exercise the copy loop separately from normalization and index creation.
// A lookup obtained for a different ordinal must never validate a copied row.
func TestProjectSplitPatchIndex(t *testing.T) {
	ctx := t.Context()
	previous := metadataLogicalSpoolCounting.Swap(true)
	defer metadataLogicalSpoolCounting.Store(previous)
	projects := documentPointProjects(100, 1, time.Unix(123456, 0).UTC())
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: projects}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("projects")
	frame := source.fields[field]
	keys := make([]string, len(projects))
	for i := range projects {
		keys[i] = projects[i].ID
	}
	updated := projects[1]
	updated.Summary = "edited"
	patch := func(ctx context.Context, before []string) (int64, error) {
		t.Helper()
		b, err := newMetadataLogicalBuilder(ctx)
		if err != nil {
			return 0, err
		}
		defer b.Close()
		b.storage.types, b.storage.times = slices.Clone(frame.source.types), slices.Clone(frame.source.times)
		plan := &coldPublishPlan{
			before: map[string][]string{"projects": before},
			order:  map[string][]string{"projects": keys},
			keys:   map[string][]string{"projects": {updated.ID}},
		}
		start := metadataLogicalSpoolReadCalls.Load()
		err = (&SQLiteStore{}).patchColdPublicationField(ctx, b, "projects", frame, plan, map[string]reflect.Value{updated.ID: reflect.ValueOf(updated)})
		return metadataLogicalSpoolReadCalls.Load() - start, err
	}
	run := func() int64 {
		t.Helper()
		reads, err := patch(ctx, keys)
		if err != nil {
			t.Fatal(err)
		}
		return reads
	}
	plain := run()
	index, err := buildDocumentProjectIndex(ctx, source, nil, nil, true)
	if err != nil || index == nil || !index.recordIDs || index.display.Load() == nil || !index.display.Load().current {
		t.Fatalf("fixture has no current project index: %v", err)
	}
	copied := run()
	wrong := slices.Clone(keys)
	wrong[5], wrong[7] = wrong[7], wrong[5]
	for _, before := range [][]string{wrong, keys[1:]} {
		if _, err := patch(ctx, before); !errors.Is(err, errColdPublishInexact) {
			t.Fatalf("invalid order accepted: %v", err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := patch(canceled, keys); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled copy: %v", err)
	}
	index.display.Store(nil)
	unproven := run()
	t.Logf("project patch spool reads plain=%d indexed=%d unproven=%d", plain, copied, unproven)
	if copied*4 >= plain || unproven <= copied {
		t.Fatal("copied projects did not use a proven key or skipped fallback")
	}
}

// Compare both orderings to separate recovery across key, order and version
// changes, including ties and replacement without a length change.
func TestColdPublishOrders(t *testing.T) {
	before := map[string]coldPublishRecord{
		"z": {order: -3},
		"a": {order: 5},
		"b": {order: 5},
	}
	for _, isMap := range []bool{false, true} {
		for _, after := range []map[string]coldPublishRecord{
			nil,
			{"z": {order: -3}, "a": {order: 5}, "b": {order: 5, version: 9}},
			{"z": {order: -3}, "a": {order: 5}, "c": {order: 5}},
			{"z": {order: 6}, "a": {order: 5}, "b": {order: 5}},
			{"z": {order: -3}, "a": {order: 5}, "b": {order: 5}, "d": {order: 4}},
		} {
			old, next := coldPublishOrders(before, after, isMap)
			if !slices.Equal(old, coldPublishRecoveryOrder(before, isMap)) || !slices.Equal(next, coldPublishRecoveryOrder(after, isMap)) {
				t.Fatalf("map=%v after=%v orders=%v %v", isMap, after, old, next)
			}
			if slices.Equal(old, next) && &old[0] != &next[0] {
				t.Fatalf("map=%v after=%v sorted identical keys twice", isMap, after)
			}
		}
	}
}
